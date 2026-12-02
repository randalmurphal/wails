//go:build windows

package edge

import (
	"sync/atomic"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestEvalWithCompletionGuards(t *testing.T) {
	e := NewChromium()
	if err := e.EvalWithCompletion("1", nil); err == nil {
		t.Fatal("expected error for nil callback")
	}
	if err := e.EvalWithCompletion("1", func(uintptr, string) {}); err == nil {
		t.Fatal("expected error for unready Chromium")
	}
	atomic.StoreUintptr(&e.inited, 1)
	e.webview = &ICoreWebView2{}
	e.ShuttingDown()
	if err := e.EvalWithCompletion("1", func(uintptr, string) {}); err == nil {
		t.Fatal("expected error for shutting down Chromium")
	}
}

func TestEvalWithCompletionCombridgeLifecycle(t *testing.T) {
	var capturedHandler uintptr
	var gotCode uintptr
	var gotResult string
	invoked := 0

	wv := &ICoreWebView2{vtbl: &iCoreWebView2Vtbl{
		ExecuteScript: NewComProc(func(_ uintptr, _ uintptr, handler uintptr) uintptr {
			capturedHandler = handler
			// Simulate WebView2 taking a COM ref for async completion.
			comAddr(handler).addRef()
			return uintptr(windows.ERROR_IO_PENDING)
		}),
	}}

	e := NewChromium()
	e.webview = wv
	atomic.StoreUintptr(&e.inited, 1)

	if err := e.EvalWithCompletion("1", func(code uintptr, result string) {
		invoked++
		gotCode = code
		gotResult = result
	}); err != nil {
		t.Fatalf("EvalWithCompletion failed: %v", err)
	}
	if capturedHandler == 0 {
		t.Fatal("ExecuteScript did not receive handler")
	}

	// Simulate async WebView2 Invoke after EvalWithCompletion has returned and
	// called callback.Close(), followed by WebView2's final Release.
	vtbl := *(**[4]ComProc)(unsafe.Pointer(capturedHandler))
	u16, err := windows.UTF16PtrFromString("1")
	if err != nil {
		t.Fatal(err)
	}
	vtbl[3].Call(capturedHandler, 0, uintptr(unsafe.Pointer(u16)))
	if invoked != 1 || gotCode != 0 || gotResult != "1" {
		t.Fatalf("got invoked=%d code=%d result=%q, want 1/0/%q", invoked, gotCode, gotResult, "1")
	}
	// Final COM Release after Invoke must succeed cleanly without UAF or panic.
	if rc := comAddr(capturedHandler).release(); rc != 0 {
		t.Fatalf("final Release returned refcount %d, want 0", rc)
	}
}
