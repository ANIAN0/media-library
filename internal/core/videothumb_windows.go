//go:build windows

package core

import (
	"errors"
	"image"
	"runtime"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	coinitApartmentThreaded = 0x2
	siigbfBiggerSizeOK      = 0x1
	siigbfThumbnailOnly     = 0x8
	biRGB                   = 0
	dibRGBColors            = 0
)

var (
	modShell32                      = windows.NewLazySystemDLL("shell32.dll")
	modOle32                        = windows.NewLazySystemDLL("ole32.dll")
	modGdi32                        = windows.NewLazySystemDLL("gdi32.dll")
	procSHCreateItemFromParsingName = modShell32.NewProc("SHCreateItemFromParsingName")
	procCoInitializeEx              = modOle32.NewProc("CoInitializeEx")
	procCoUninitialize              = modOle32.NewProc("CoUninitialize")
	procGetObjectW                  = modGdi32.NewProc("GetObjectW")
	procGetDIBits                   = modGdi32.NewProc("GetDIBits")
	procCreateCompatibleDC          = modGdi32.NewProc("CreateCompatibleDC")
	procDeleteDC                    = modGdi32.NewProc("DeleteDC")
	procDeleteObject                = modGdi32.NewProc("DeleteObject")

	// {bcc18b79-ba16-442f-80c4-8a59c30c463b}
	iidIShellItemImageFactory = windows.GUID{
		Data1: 0xbcc18b79,
		Data2: 0xba16,
		Data3: 0x442f,
		Data4: [8]byte{0x80, 0xc4, 0x8a, 0x59, 0xc3, 0x0c, 0x46, 0x3b},
	}
)

type comSize struct {
	CX int32
	CY int32
}

type winBitmap struct {
	Type       int32
	Width      int32
	Height     int32
	WidthBytes int32
	Planes     uint16
	BitsPixel  uint16
	Bits       uintptr
}

type bitmapInfoHeader struct {
	Size          uint32
	Width         int32
	Height        int32
	Planes        uint16
	BitCount      uint16
	Compression   uint32
	SizeImage     uint32
	XPelsPerMeter int32
	YPelsPerMeter int32
	ClrUsed       uint32
	ClrImportant  uint32
}

type iShellItemImageFactory struct {
	vtbl *iShellItemImageFactoryVtbl
}

type iShellItemImageFactoryVtbl struct {
	QueryInterface uintptr
	AddRef         uintptr
	Release        uintptr
	GetImage       uintptr
}

type videoThumbRequest struct {
	absPath string
	maxEdge int
	resp    chan videoThumbResult
}

type videoThumbResult struct {
	img image.Image
	err error
}

var (
	videoWorkerOnce sync.Once
	videoWorkerCh   chan videoThumbRequest
)

func startVideoThumbWorker() {
	videoWorkerCh = make(chan videoThumbRequest, 16)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		hr, _, _ := procCoInitializeEx.Call(0, coinitApartmentThreaded)
		// S_OK (0) or S_FALSE (1) require matching CoUninitialize.
		if hr == 0 || hr == 1 {
			defer procCoUninitialize.Call()
		}
		for req := range videoWorkerCh {
			img, err := extractVideoFrameCOM(req.absPath, req.maxEdge)
			req.resp <- videoThumbResult{img: img, err: err}
		}
	}()
}

// extractVideoThumb extracts a real video frame thumbnail via Windows Shell IShellItemImageFactory.
// Runs on a single dedicated STA COM thread with zero CGO and zero external FFmpeg dependency.
func extractVideoThumb(absPath string, maxEdge int) (image.Image, error) {
	if maxEdge <= 0 {
		maxEdge = DefaultThumbSize
	}
	videoWorkerOnce.Do(startVideoThumbWorker)
	resp := make(chan videoThumbResult, 1)
	timeout := time.NewTimer(8 * time.Second)
	defer timeout.Stop()
	select {
	case videoWorkerCh <- videoThumbRequest{
		absPath: absPath,
		maxEdge: maxEdge,
		resp:    resp,
	}:
	case <-timeout.C:
		return nil, errors.New("视频封面排队超时")
	}
	select {
	case res := <-resp:
		return res.img, res.err
	case <-timeout.C:
		return nil, errors.New("视频取帧超时")
	}
}

func extractVideoFrameCOM(absPath string, maxEdge int) (image.Image, error) {
	utf16Path, err := windows.UTF16PtrFromString(absPath)
	if err != nil {
		return nil, err
	}
	var factory *iShellItemImageFactory
	hr, _, _ := procSHCreateItemFromParsingName.Call(
		uintptr(unsafe.Pointer(utf16Path)),
		0,
		uintptr(unsafe.Pointer(&iidIShellItemImageFactory)),
		uintptr(unsafe.Pointer(&factory)),
	)
	if hr != 0 || factory == nil {
		return nil, syscall.Errno(hr)
	}
	defer syscall.SyscallN(factory.vtbl.Release, uintptr(unsafe.Pointer(factory)))

	// Pack SIZE (two int32) into a single 64-bit register argument per Windows x64 ABI.
	sz := uint64(uint32(maxEdge)) | (uint64(uint32(maxEdge)) << 32)
	var hbmp uintptr
	hr, _, _ = syscall.SyscallN(
		factory.vtbl.GetImage,
		uintptr(unsafe.Pointer(factory)),
		uintptr(sz),
		uintptr(siigbfBiggerSizeOK|siigbfThumbnailOnly),
		uintptr(unsafe.Pointer(&hbmp)),
	)
	if hr != 0 || hbmp == 0 {
		return nil, NewError(ErrCodePathInvalid, ExitInternal, false, "skip_thumb", "系统无法为该视频生成封面帧", syscall.Errno(hr))
	}
	defer procDeleteObject.Call(hbmp)

	var bm winBitmap
	ret, _, _ := procGetObjectW.Call(hbmp, unsafe.Sizeof(bm), uintptr(unsafe.Pointer(&bm)))
	if ret == 0 || bm.Width <= 0 || bm.Height <= 0 {
		return nil, NewError(ErrCodeInternal, ExitInternal, false, "skip_thumb", "无法读取视频封面像素尺寸", nil)
	}
	w, h := int(bm.Width), int(bm.Height)
	if int64(w)*int64(h) > maxDecodePixels {
		return nil, NewError(ErrCodePathInvalid, ExitInternal, false, "skip_thumb", "视频封面尺寸异常", nil)
	}

	hdc, _, _ := procCreateCompatibleDC.Call(0)
	if hdc == 0 {
		return nil, NewError(ErrCodeInternal, ExitInternal, false, "skip_thumb", "创建设备上下文失败", nil)
	}
	defer procDeleteDC.Call(hdc)

	bi := bitmapInfoHeader{
		Size:        uint32(unsafe.Sizeof(bitmapInfoHeader{})),
		Width:       int32(w),
		Height:      -int32(h), // Negative height = top-down DIB
		Planes:      1,
		BitCount:    32,
		Compression: biRGB,
	}
	buf := make([]byte, w*h*4)
	lines, _, _ := procGetDIBits.Call(
		hdc,
		hbmp,
		0,
		uintptr(h),
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(unsafe.Pointer(&bi)),
		dibRGBColors,
	)
	if lines == 0 {
		return nil, NewError(ErrCodeInternal, ExitInternal, false, "skip_thumb", "读取视频封面位图失败", nil)
	}

	// Convert BGRA to RGBA.
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	dst := img.Pix
	for i := 0; i < len(buf); i += 4 {
		dst[i+0] = buf[i+2] // R
		dst[i+1] = buf[i+1] // G
		dst[i+2] = buf[i+0] // B
		dst[i+3] = 255      // opaque thumbnail
	}
	return img, nil
}
