//go:build windows

package main

import (
	"os"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Let DXGI discover adapters while MyGo starts its event loop. Do not create
// a second D3D device or choose an adapter: MyGo owns rendering and fallback.
func warmGraphics() {
	if os.Getenv("MYGO_GPU") == "0" {
		return
	}
	create := windows.NewLazySystemDLL("dxgi.dll").NewProc("CreateDXGIFactory1")
	if create.Find() != nil {
		return
	}
	iid := windows.GUID{Data1: 0x770aae78, Data2: 0xf26f, Data3: 0x4dba,
		Data4: [8]byte{0xa8, 0x29, 0x25, 0x3c, 0x83, 0xd1, 0xb3, 0x87}}
	// The first three methods of IDXGIFactory1 are IUnknown's methods.
	type unknown struct {
		vtable *struct{ queryInterface, addRef, release uintptr }
	}
	var factory *unknown
	hr, _, _ := create.Call(uintptr(unsafe.Pointer(&iid)), uintptr(unsafe.Pointer(&factory)))
	if int32(hr) >= 0 && factory != nil {
		syscall.SyscallN(factory.vtable.release, uintptr(unsafe.Pointer(factory)))
	}
}
