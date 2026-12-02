//go:build windows

package edge

import (
	"unsafe"

	"github.com/wailsapp/wails/v3/internal/webview2/pkg/combridge"
	"golang.org/x/sys/windows"
)

// trySuspendCompletion bridges ICoreWebView2TrySuspendCompletedHandler through
// combridge so COM QueryInterface and AddRef/Release follow standard COM rules
// and keep the completion closure alive until WebView2 makes its final Release.
type trySuspendCompletion interface {
	Complete(errorCode int32, isSuccessful int32)
}

type trySuspendCompletionFunc func(errorCode int32, isSuccessful int32)

func (f trySuspendCompletionFunc) Complete(errorCode int32, isSuccessful int32) {
	f(errorCode, isSuccessful)
}

func init() {
	combridge.RegisterVTable[combridge.IUnknown, trySuspendCompletion](
		"{00f206a7-9d17-4605-91f6-4e8e4de192e3}",
		func(this uintptr, errorCode int32, isSuccessful int32) uintptr {
			combridge.Resolve[trySuspendCompletion](this).Complete(errorCode, isSuccessful)
			return 0
		},
	)
}

type iCoreWebView2_3Vtbl struct {
	iCoreWebView2_2Vtbl
	TrySuspend                          ComProc
	Resume                              ComProc
	GetIsSuspended                      ComProc
	SetVirtualHostNameToFolderMapping   ComProc
	ClearVirtualHostNameToFolderMapping ComProc
}

type ICoreWebView2_3 struct {
	vtbl *iCoreWebView2_3Vtbl
}

func (i *ICoreWebView2_3) AddRef() uint32 {
	ret, _, _ := i.vtbl.AddRef.Call(uintptr(unsafe.Pointer(i)))

	return uint32(ret)
}

func (i *ICoreWebView2_3) Release() uint32 {
	ret, _, _ := i.vtbl.Release.Call(uintptr(unsafe.Pointer(i)))

	return uint32(ret)
}

func (i *ICoreWebView2_3) SetVirtualHostNameToFolderMapping(hostName, folderPath string, accessKind COREWEBVIEW2_HOST_RESOURCE_ACCESS_KIND) error {
	_hostName, err := windows.UTF16PtrFromString(hostName)
	if err != nil {
		return err
	}

	_folderPath, err := windows.UTF16PtrFromString(folderPath)
	if err != nil {
		return err
	}

	hr, _, _ := i.vtbl.SetVirtualHostNameToFolderMapping.Call(
		uintptr(unsafe.Pointer(i)),
		uintptr(unsafe.Pointer(_hostName)),
		uintptr(unsafe.Pointer(_folderPath)),
		uintptr(accessKind),
	)
	if windows.Handle(hr) != windows.S_OK {
		return windows.Errno(hr)
	}

	return nil
}

// TrySuspend asks the browser to suspend the WebView to reduce memory
// (script, layout and rendering stop; most renderer caches are purged).
// The controller's IsVisible must already be false - a visible WebView
// fails with ERROR_INVALID_STATE. The outcome is delivered through
// handlerRef (a COM ICoreWebView2TrySuspendCompletedHandler*); the HRESULT
// here only covers dispatching the request.
func (i *ICoreWebView2_3) TrySuspend(handlerRef uintptr) error {
	hr, _, _ := i.vtbl.TrySuspend.Call(
		uintptr(unsafe.Pointer(i)),
		handlerRef,
	)
	if windows.Handle(hr) != windows.S_OK {
		return windows.Errno(hr)
	}

	return nil
}

// Resume resumes a suspended WebView. No-op success when not suspended.
func (i *ICoreWebView2_3) Resume() error {
	hr, _, _ := i.vtbl.Resume.Call(uintptr(unsafe.Pointer(i)))
	if windows.Handle(hr) != windows.S_OK {
		return windows.Errno(hr)
	}

	return nil
}

func (i *ICoreWebView2_3) GetIsSuspended() (bool, error) {
	var suspended int32
	hr, _, _ := i.vtbl.GetIsSuspended.Call(
		uintptr(unsafe.Pointer(i)),
		uintptr(unsafe.Pointer(&suspended)),
	)
	if windows.Handle(hr) != windows.S_OK {
		return false, windows.Errno(hr)
	}

	return suspended != 0, nil
}

func (i *ICoreWebView2) GetICoreWebView2_3() *ICoreWebView2_3 {
	var result *ICoreWebView2_3

	iidICoreWebView2_3 := NewGUID("{A0D6DF20-3B92-416D-AA0C-437A9C727857}")
	_, _, _ = i.vtbl.QueryInterface.Call(
		uintptr(unsafe.Pointer(i)),
		uintptr(unsafe.Pointer(iidICoreWebView2_3)),
		uintptr(unsafe.Pointer(&result)))

	return result
}

func (e *Chromium) GetICoreWebView2_3() *ICoreWebView2_3 {
	return e.webview.GetICoreWebView2_3()
}
