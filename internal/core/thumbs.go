package core

import (
	"crypto/sha256"
	"encoding/hex"
	_ "golang.org/x/image/bmp"
	"image"
	_ "image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
)

const (
	thumbAlgoVersion   = "v3"
	maxDecodePixels    = 80_000_000 // Guard against huge decompression bombs
	DefaultThumbSize   = 320
	DefaultPreviewSize = 1600
)

// ThumbCache stores derived thumbnails in the private application cache directory.
// Never writes into the user's media root.
type ThumbCache struct {
	rootDir string
}

// NewThumbCache creates a ThumbCache rooted at cache/<libID>/thumbs.
func NewThumbCache(dataDir, libraryID string) *ThumbCache {
	return &ThumbCache{rootDir: ThumbsDir(dataDir, libraryID)}
}

// PathFor returns the bucketed cache path for a file version and target max edge size.
func (tc *ThumbCache) PathFor(fileID, version string, maxEdge int) string {
	sum := sha256.Sum256([]byte(fileID + "|" + version + "|" + strconv.Itoa(maxEdge) + "|" + thumbAlgoVersion))
	key := hex.EncodeToString(sum[:16])
	return filepath.Join(tc.rootDir, key[:2], key+".jpg")
}

// GetOrCreate returns the cached thumbnail path for an image, GIF, or video file.
// Uses bounded header inspection, negative caching (.failed), and atomic temp-file publish.
func (tc *ThumbCache) GetOrCreate(absSource, fileID, version, kind string, maxEdge int) (string, error) {
	if maxEdge <= 0 {
		maxEdge = DefaultThumbSize
	}
	dst := tc.PathFor(fileID, version, maxEdge)
	ext := strings.ToLower(filepath.Ext(absSource))
	preserveAlpha := ext == ".png" || ext == ".webp" || ext == ".gif"
	if preserveAlpha {
		dst = strings.TrimSuffix(dst, ".jpg") + ".png"
	}
	if info, err := os.Stat(dst); err == nil && info.Size() > 0 {
		return dst, nil
	}
	failedMarker := dst + ".failed"
	if st, err := os.Stat(failedMarker); err == nil && time.Since(st.ModTime()) < time.Minute {
		return "", NewError(ErrCodePathInvalid, ExitInternal, false, "skip_thumb", "该文件缩略图先前生成失败", nil)
	}

	var (
		img image.Image
		err error
	)
	if kind == KindVideo {
		img, err = extractVideoThumb(absSource, maxEdge)
	} else {
		img, err = decodeImageBounded(absSource, maxEdge)
	}
	if err != nil {
		_ = os.MkdirAll(filepath.Dir(dst), 0o700)
		_ = os.WriteFile(failedMarker, []byte("1"), 0o600)
		return "", err
	}

	out := img
	if kind == KindVideo {
		out = resizeFit(img, maxEdge)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return "", err
	}
	tf, err := os.CreateTemp(filepath.Dir(dst), ".thumb-*.tmp")
	if err != nil {
		return "", err
	}
	tmp := tf.Name()
	if preserveAlpha {
		encoder := png.Encoder{CompressionLevel: png.BestSpeed}
		err = encoder.Encode(tf, out)
	} else {
		err = jpeg.Encode(tf, out, &jpeg.Options{Quality: 84})
	}
	if err != nil {
		_ = tf.Close()
		_ = os.Remove(tmp)
		return "", err
	}
	if err := tf.Close(); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		if info, statErr := os.Stat(dst); statErr == nil && info.Size() > 0 {
			return dst, nil
		}
		return "", err
	}
	_ = os.Remove(failedMarker)
	return dst, nil
}

// ClearFailed removes a negative cache marker so the user can retry a broken item manually.
func (tc *ThumbCache) ClearFailed(fileID, version string, maxEdge int) {
	if maxEdge <= 0 {
		maxEdge = DefaultThumbSize
	}
	p := tc.PathFor(fileID, version, maxEdge)
	_ = os.Remove(p + ".failed")
	_ = os.Remove(strings.TrimSuffix(p, ".jpg") + ".png.failed")
}

// Small images can decode in parallel. A large frame gets the budget to itself.
var decodeLock sync.RWMutex

func decodeImageBounded(absSource string, edge int) (image.Image, error) {
	cfgFile, err := os.Open(absSource)
	if err != nil {
		return nil, err
	}
	cfg, format, cfgErr := image.DecodeConfig(cfgFile)
	defer cfgFile.Close()
	if cfgErr != nil {
		return nil, cfgErr
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > maxDecodePixels {
		return nil, NewError(ErrCodePathInvalid, ExitInternal, false, "skip_preview", "图片尺寸超出安全解码预算", nil)
	}
	pixels := int64(cfg.Width) * int64(cfg.Height)
	bytesPerPixel := int64(8)
	if format == "jpeg" {
		bytesPerPixel = 4
	}
	if pixels*bytesPerPixel > 320<<20 {
		return nil, NewError(ErrCodePathInvalid, ExitInternal, false, "open_external", "图片解码超出内存预算", nil)
	}
	if pixels*bytesPerPixel > 40<<20 {
		decodeLock.Lock()
		defer decodeLock.Unlock()
	} else {
		decodeLock.RLock()
		defer decodeLock.RUnlock()
	}
	if _, err = cfgFile.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	orientation := jpegOrientation(cfgFile)
	if _, err = cfgFile.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	img, _, err := image.Decode(cfgFile)
	if err != nil {
		return nil, err
	}
	return resizeFit(oriented(img, orientation), edge), nil
}

func resizeFit(src image.Image, maxEdge int) image.Image {
	b := src.Bounds()
	sw, sh := b.Dx(), b.Dy()
	if sw <= maxEdge && sh <= maxEdge {
		return src
	}
	var dw, dh int
	if sw >= sh {
		dw = maxEdge
		dh = max(1, sh*maxEdge/sw)
	} else {
		dh = maxEdge
		dw = max(1, sw*maxEdge/sh)
	}
	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
	draw.BiLinear.Scale(dst, dst.Bounds(), src, b, draw.Over, nil)
	return dst
}
