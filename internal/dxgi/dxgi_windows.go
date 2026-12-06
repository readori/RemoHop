package dxgi

import (
	"fmt"
	"image"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	modDXGI                = windows.NewLazySystemDLL("dxgi.dll")
	procCreateDXGIFactory1 = modDXGI.NewProc("CreateDXGIFactory1")

	iidIDXGIFactory1 = windows.GUID{Data1: 0x770aae78, Data2: 0xf26f, Data3: 0x4dba, Data4: [8]byte{0xa8, 0x29, 0x25, 0x3c, 0x83, 0xd1, 0xb3, 0x87}}
)

// Methods, by their place in the vtables.
const (
	release             = 2 // IUnknown
	factoryEnumAdapters = 7 // IDXGIFactory
	adapterEnumOutputs  = 7 // IDXGIAdapter
	outputGetDesc       = 7 // IDXGIOutput
)

const errNotFound = 0x887A0002 // DXGI_ERROR_NOT_FOUND

// outputDesc is DXGI_OUTPUT_DESC.
type outputDesc struct {
	DeviceName         [32]uint16
	DesktopCoordinates struct{ Left, Top, Right, Bottom int32 }
	AttachedToDesktop  int32
	Rotation           uint32
	Monitor            uintptr
}

// Outputs lists the outputs of the default graphics adapter (the one
// ddagrab duplicates from) as their areas of the virtual desktop, in
// ddagrab's output_idx order. An output that is not part of the desktop
// has an empty area. The process should be DPI aware, so that the areas
// are in physical pixels as the monitor list is.
func Outputs() ([]image.Rectangle, error) {
	if err := procCreateDXGIFactory1.Find(); err != nil {
		return nil, err
	}
	var factory unsafe.Pointer
	if hr, _, _ := procCreateDXGIFactory1.Call(uintptr(unsafe.Pointer(&iidIDXGIFactory1)), uintptr(unsafe.Pointer(&factory))); int32(hr) < 0 {
		return nil, fmt.Errorf("CreateDXGIFactory1: 0x%08X", uint32(hr))
	}
	defer call(factory, release)
	var adapter unsafe.Pointer
	if hr := call(factory, factoryEnumAdapters, 0, uintptr(unsafe.Pointer(&adapter))); int32(hr) < 0 {
		if uint32(hr) == errNotFound {
			return nil, nil // no adapter at all
		}
		return nil, fmt.Errorf("IDXGIFactory::EnumAdapters: 0x%08X", uint32(hr))
	}
	defer call(adapter, release)
	var outs []image.Rectangle
	for i := 0; i < 64; i++ {
		var output unsafe.Pointer
		hr := call(adapter, adapterEnumOutputs, uintptr(i), uintptr(unsafe.Pointer(&output)))
		if uint32(hr) == errNotFound {
			break
		}
		if int32(hr) < 0 {
			return nil, fmt.Errorf("IDXGIAdapter::EnumOutputs(%d): 0x%08X", i, uint32(hr))
		}
		var d outputDesc
		hr = call(output, outputGetDesc, uintptr(unsafe.Pointer(&d)))
		call(output, release)
		if int32(hr) < 0 {
			return nil, fmt.Errorf("IDXGIOutput::GetDesc(%d): 0x%08X", i, uint32(hr))
		}
		var r image.Rectangle
		if d.AttachedToDesktop != 0 {
			c := d.DesktopCoordinates
			r = image.Rect(int(c.Left), int(c.Top), int(c.Right), int(c.Bottom))
		}
		outs = append(outs, r)
	}
	return outs, nil
}

// call calls method idx of the COM object obj.
func call(obj unsafe.Pointer, idx int, args ...uintptr) uintptr {
	vtbl := *(*unsafe.Pointer)(obj)
	fn := *(*uintptr)(unsafe.Add(vtbl, uintptr(idx)*unsafe.Sizeof(uintptr(0))))
	r, _, _ := syscall.SyscallN(fn, append([]uintptr{uintptr(obj)}, args...)...)
	return r
}
