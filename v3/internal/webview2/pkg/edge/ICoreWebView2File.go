//go:build windows

package edge

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

type _ICoreWebView2FileVtbl struct {
	_IUnknownVtbl
	GetPath ComProc
}

type ICoreWebView2File struct {
	vtbl *_ICoreWebView2FileVtbl
}

func (i *ICoreWebView2File) AddRef() uint32 {
	ret, _, _ := i.vtbl.AddRef.Call(uintptr(unsafe.Pointer(i)))

	return uint32(ret)
}

func (i *ICoreWebView2File) Release() uint32 {
	ret, _, _ := i.vtbl.Release.Call(uintptr(unsafe.Pointer(i)))

	return uint32(ret)
}

// GetICoreWebView2File queries an IUnknown object from an
// ICoreWebView2ObjectCollectionView for ICoreWebView2File. Returns nil when
// unk is nil or does not implement ICoreWebView2File.
func (u *IUnknown) GetICoreWebView2File() *ICoreWebView2File {
	if u == nil {
		return nil
	}
	var result *ICoreWebView2File
	iid := NewGUID("{f2c19559-6bc1-4583-a757-90021be9afec}")
	hr, _, _ := u.Vtbl.QueryInterface.Call(
		uintptr(unsafe.Pointer(u)),
		uintptr(unsafe.Pointer(iid)),
		uintptr(unsafe.Pointer(&result)),
	)
	if windows.Handle(hr) != windows.S_OK {
		return nil
	}
	return result
}

func (i *ICoreWebView2File) GetPath() (string, error) {

	var _path *uint16
	hr, _, _ := i.vtbl.GetPath.Call(
		uintptr(unsafe.Pointer(i)),
		uintptr(unsafe.Pointer(&_path)),
	)
	if windows.Handle(hr) != windows.S_OK {
		return "", windows.Errno(hr)
	}

	path := windows.UTF16PtrToString(_path)
	windows.CoTaskMemFree(unsafe.Pointer(_path))
	return path, nil
}
