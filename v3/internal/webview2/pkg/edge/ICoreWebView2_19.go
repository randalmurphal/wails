//go:build windows

package edge

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

// COREWEBVIEW2_MEMORY_USAGE_TARGET_LEVEL specifies the desired memory usage
// level of a WebView2 instance (ICoreWebView2_19).
type COREWEBVIEW2_MEMORY_USAGE_TARGET_LEVEL uint32

const (
	COREWEBVIEW2_MEMORY_USAGE_TARGET_LEVEL_NORMAL COREWEBVIEW2_MEMORY_USAGE_TARGET_LEVEL = 0
	COREWEBVIEW2_MEMORY_USAGE_TARGET_LEVEL_LOW    COREWEBVIEW2_MEMORY_USAGE_TARGET_LEVEL = 1
)

// iCoreWebView2_19Vtbl extends iCoreWebView2_3Vtbl (73 slots, indices 0..72)
// across ICoreWebView2_4.._18 (46 slots, indices 73..118) to reach
// ICoreWebView2_19's GetMemoryUsageTargetLevel (slot 119) and
// PutMemoryUsageTargetLevel (slot 120), matching WebView2 IDL and
// pkg/webview2.ICoreWebView2_19Vtbl.
type iCoreWebView2_19Vtbl struct {
	iCoreWebView2_3Vtbl
	_                         [46]ComProc
	GetMemoryUsageTargetLevel ComProc
	PutMemoryUsageTargetLevel ComProc
}

type ICoreWebView2_19 struct {
	vtbl *iCoreWebView2_19Vtbl
}

func (i *ICoreWebView2_19) AddRef() uint32 {
	ret, _, _ := i.vtbl.AddRef.Call(uintptr(unsafe.Pointer(i)))

	return uint32(ret)
}

func (i *ICoreWebView2_19) Release() uint32 {
	ret, _, _ := i.vtbl.Release.Call(uintptr(unsafe.Pointer(i)))

	return uint32(ret)
}

func (i *ICoreWebView2_19) GetMemoryUsageTargetLevel() (COREWEBVIEW2_MEMORY_USAGE_TARGET_LEVEL, error) {
	var value COREWEBVIEW2_MEMORY_USAGE_TARGET_LEVEL
	hr, _, _ := i.vtbl.GetMemoryUsageTargetLevel.Call(
		uintptr(unsafe.Pointer(i)),
		uintptr(unsafe.Pointer(&value)),
	)
	if windows.Handle(hr) != windows.S_OK {
		return 0, windows.Errno(hr)
	}

	return value, nil
}

func (i *ICoreWebView2_19) PutMemoryUsageTargetLevel(value COREWEBVIEW2_MEMORY_USAGE_TARGET_LEVEL) error {
	hr, _, _ := i.vtbl.PutMemoryUsageTargetLevel.Call(
		uintptr(unsafe.Pointer(i)),
		uintptr(value),
	)
	if windows.Handle(hr) != windows.S_OK {
		return windows.Errno(hr)
	}

	return nil
}

func (i *ICoreWebView2) GetICoreWebView2_19() *ICoreWebView2_19 {
	var result *ICoreWebView2_19

	iidICoreWebView2_19 := NewGUID("{6921f954-79b0-437f-a997-c85811897c68}")
	_, _, _ = i.vtbl.QueryInterface.Call(
		uintptr(unsafe.Pointer(i)),
		uintptr(unsafe.Pointer(iidICoreWebView2_19)),
		uintptr(unsafe.Pointer(&result)))

	return result
}

func (e *Chromium) GetICoreWebView2_19() *ICoreWebView2_19 {
	return e.webview.GetICoreWebView2_19()
}
