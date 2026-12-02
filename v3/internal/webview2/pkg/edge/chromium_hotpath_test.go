//go:build windows

package edge

import (
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestMessageReceivedDoesNotEchoBackToWebView(t *testing.T) {
	postCalls := 0
	var received string

	u16Msg, err := windows.UTF16PtrFromString("hello-from-js")
	if err != nil {
		t.Fatal(err)
	}
	args := &ICoreWebView2WebMessageReceivedEventArgs{vtbl: &iCoreWebView2WebMessageReceivedEventArgsVtbl{
		TryGetWebMessageAsString: NewComProc(func(_ uintptr, out uintptr) uintptr {
			// Allocate with CoTaskMemAlloc since TryGetWebMessageAsString calls CoTaskMemFree.
			// Here we check via a simpler path: return E_FAIL to verify error handling, or
			// test via an alloc helper; wait - CoTaskMemAlloc isn't wrapped directly, so let's
			// use ole32.CoTaskMemAlloc.
			ole32 := windows.NewLazySystemDLL("ole32.dll")
			alloc := ole32.NewProc("CoTaskMemAlloc")
			n := (len("hello-from-js") + 1) * 2
			ptr, _, _ := alloc.Call(uintptr(n))
			dst := unsafe.Slice((*uint16)(unsafe.Pointer(ptr)), len("hello-from-js")+1)
			src := unsafe.Slice(u16Msg, len("hello-from-js")+1)
			copy(dst, src)
			*(**uint16)(unsafe.Pointer(out)) = (*uint16)(unsafe.Pointer(ptr))
			return 0
		}),
	}}

	sender := &ICoreWebView2{vtbl: &iCoreWebView2Vtbl{
		PostWebMessageAsString: NewComProc(func(uintptr, uintptr) uintptr {
			postCalls++
			return 0
		}),
	}}

	e := NewChromium()
	e.hasGetAdditionalObjects = false
	e.MessageCallback = func(msg string, _ *ICoreWebView2, _ *ICoreWebView2WebMessageReceivedEventArgs) {
		received = msg
	}

	e.MessageReceived(sender, args)

	if received != "hello-from-js" {
		t.Fatalf("received = %q, want %q", received, "hello-from-js")
	}
	if postCalls != 0 {
		t.Fatalf("PostWebMessageAsString called %d times, want 0", postCalls)
	}
}

func TestSettings2GetUserAgentWritesOutPointer(t *testing.T) {
	const wantUA = "Mozilla/5.0 Edge/130.0"
	u16, err := windows.UTF16PtrFromString(wantUA)
	if err != nil {
		t.Fatal(err)
	}
	var gotOutPtr uintptr
	s2 := &ICoreWebView2Settings2{Vtbl: &ICoreWebView2Settings2Vtbl{
		GetUserAgent: NewComProc(func(_ uintptr, out uintptr) uintptr {
			gotOutPtr = out
			if out == 0 {
				return uintptr(windows.E_POINTER)
			}
			ole32 := windows.NewLazySystemDLL("ole32.dll")
			alloc := ole32.NewProc("CoTaskMemAlloc")
			n := (len(wantUA) + 1) * 2
			ptr, _, _ := alloc.Call(uintptr(n))
			dst := unsafe.Slice((*uint16)(unsafe.Pointer(ptr)), len(wantUA)+1)
			src := unsafe.Slice(u16, len(wantUA)+1)
			copy(dst, src)
			*(**uint16)(unsafe.Pointer(out)) = (*uint16)(unsafe.Pointer(ptr))
			return 0
		}),
	}}

	got, err := s2.GetUserAgent()
	if err != nil {
		t.Fatalf("GetUserAgent returned error: %v", err)
	}
	if gotOutPtr == 0 {
		t.Fatal("GetUserAgent passed NULL out-pointer")
	}
	if got != wantUA {
		t.Fatalf("GetUserAgent = %q, want %q", got, wantUA)
	}
}

func TestSettingsAndControllerQueriesReleaseCOMRefs(t *testing.T) {
	settingsReleases := 0
	s4Releases := 0
	s6Releases := 0
	s9Releases := 0
	c4Releases := 0

	s4 := &ICoreWebView2Settings4{Vtbl: &ICoreWebView2Settings4Vtbl{
		_IUnknownVtbl:                _IUnknownVtbl{Release: NewComProc(func(uintptr) uintptr { s4Releases++; return 0 })},
		PutIsGeneralAutofillEnabled:  NewComProc(func(uintptr, uintptr) uintptr { return 0 }),
		PutIsPasswordAutosaveEnabled: NewComProc(func(uintptr, uintptr) uintptr { return 0 }),
	}}
	s6 := &ICoreWebView2Settings6{Vtbl: &ICoreWebView2Settings6Vtbl{
		_IUnknownVtbl:               _IUnknownVtbl{Release: NewComProc(func(uintptr) uintptr { s6Releases++; return 0 })},
		GetIsSwipeNavigationEnabled: NewComProc(func(_ uintptr, out uintptr) uintptr { *(*int32)(unsafe.Pointer(out)) = 1; return 0 }),
		PutIsSwipeNavigationEnabled: NewComProc(func(uintptr, uintptr) uintptr { return 0 }),
	}}
	s9 := &ICoreWebView2Settings9{Vtbl: &ICoreWebView2Settings9Vtbl{
		_IUnknownVtbl:                      _IUnknownVtbl{Release: NewComProc(func(uintptr) uintptr { s9Releases++; return 0 })},
		PutIsNonClientRegionSupportEnabled: NewComProc(func(uintptr, uintptr) uintptr { return 0 }),
	}}

	iidS4 := *NewGUID("{cb56846c-4168-4d53-b04f-03b6d6796ff2}")
	iidS6 := *NewGUID("{11cb3acd-9bc8-43b8-83bf-f40753714f87}")
	iidS9 := *NewGUID("{0528a73b-e92d-49f4-927a-e547dddaa37d}")

	settings := &ICoreWebViewSettings{vtbl: &_ICoreWebViewSettingsVtbl{
		_IUnknownVtbl: _IUnknownVtbl{
			Release: NewComProc(func(uintptr) uintptr { settingsReleases++; return 0 }),
			QueryInterface: NewComProc(func(_, riid, ppv uintptr) uintptr {
				g := *(*GUID)(unsafe.Pointer(riid))
				switch g {
				case iidS4:
					*(**ICoreWebView2Settings4)(unsafe.Pointer(ppv)) = s4
					return 0
				case iidS6:
					*(**ICoreWebView2Settings6)(unsafe.Pointer(ppv)) = s6
					return 0
				case iidS9:
					*(**ICoreWebView2Settings9)(unsafe.Pointer(ppv)) = s9
					return 0
				}
				return uintptr(windows.E_NOINTERFACE)
			}),
		},
	}}

	c4 := &ICoreWebView2Controller4{Vtbl: &ICoreWebView2Controller4Vtbl{
		_IUnknownVtbl:        _IUnknownVtbl{Release: NewComProc(func(uintptr) uintptr { c4Releases++; return 0 })},
		PutAllowExternalDrop: NewComProc(func(uintptr, uintptr) uintptr { return 0 }),
		GetAllowExternalDrop: NewComProc(func(_ uintptr, out uintptr) uintptr { *(*int32)(unsafe.Pointer(out)) = 1; return 0 }),
	}}
	controller := &ICoreWebView2Controller{vtbl: &_ICoreWebView2ControllerVtbl{
		_IUnknownVtbl: _IUnknownVtbl{
			QueryInterface: NewComProc(func(_, _, ppv uintptr) uintptr {
				*(**ICoreWebView2Controller4)(unsafe.Pointer(ppv)) = c4
				return 0
			}),
		},
	}}

	e := NewChromium()
	e.webview2RuntimeVersion = "140.0.0.0"
	e.webview = &ICoreWebView2{vtbl: &iCoreWebView2Vtbl{
		GetSettings: NewComProc(func(_, ppv uintptr) uintptr {
			*(**ICoreWebViewSettings)(unsafe.Pointer(ppv)) = settings
			return 0
		}),
	}}
	e.controller = controller

	if err := e.PutIsGeneralAutofillEnabled(true); err != nil {
		t.Fatal(err)
	}
	if err := e.PutIsPasswordAutosaveEnabled(true); err != nil {
		t.Fatal(err)
	}
	if err := e.PutIsSwipeNavigationEnabled(true); err != nil {
		t.Fatal(err)
	}
	if _, err := e.GetIsSwipeNavigationEnabled(); err != nil {
		t.Fatal(err)
	}
	if err := e.PutIsNonClientRegionSupportEnabled(true); err != nil {
		t.Fatal(err)
	}
	if err := e.AllowExternalDrag(true); err != nil {
		t.Fatal(err)
	}
	if _, err := e.GetAllowExternalDrag(); err != nil {
		t.Fatal(err)
	}

	if settingsReleases != 5 || s4Releases != 2 || s6Releases != 2 || s9Releases != 1 || c4Releases != 2 {
		t.Fatalf("unexpected COM release counts: settings=%d s4=%d s6=%d s9=%d c4=%d",
			settingsReleases, s4Releases, s6Releases, s9Releases, c4Releases)
	}
}
