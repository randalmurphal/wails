//go:build windows

package edge

import (
	"errors"
	"unsafe"

	"github.com/wailsapp/wails/v3/internal/webview2/pkg/combridge"
	"golang.org/x/sys/windows"
)

// executeScriptCompletion bridges ICoreWebView2ExecuteScriptCompletedHandler
// through combridge so COM reference ownership (AddRef/Release) keeps the
// handler alive until WebView2 makes its final Release, even after Invoke
// returns.
type executeScriptCompletion interface {
	Complete(errorCode uintptr, result *uint16)
}

type executeScriptCompletionFunc func(errorCode uintptr, result *uint16)

func (f executeScriptCompletionFunc) Complete(errorCode uintptr, result *uint16) {
	f(errorCode, result)
}

func init() {
	combridge.RegisterVTable[combridge.IUnknown, executeScriptCompletion](
		"{49511172-cc67-4bca-9923-137112f4c4cc}",
		func(this uintptr, errorCode uintptr, result *uint16) uintptr {
			combridge.Resolve[executeScriptCompletion](this).Complete(errorCode, result)
			return 0
		},
	)
}

// EvalWithCompletion runs script in the renderer and reports the outcome to
// onCompleted. Eval is fire-and-forget; this is the only way a host can
// observe that the renderer main thread actually ran something, because the
// completion is raised from the renderer's reply. Its absence is therefore
// evidence that the main thread is not running script - see the renderer
// liveness watchdog in pkg/application.
//
// onCompleted is invoked at most once, on the host's message loop, and is
// required. A nil error means the request was dispatched, not that it ran; a
// non-nil error means the request never reached the browser and onCompleted
// will never be called.
//
// WebView2 answers a still-pending request with S_OK and a JSON "null" when
// its target document goes away, so onCompleted firing is not by itself proof
// the renderer evaluated anything - check the result.
func (e *Chromium) EvalWithCompletion(script string, onCompleted func(errorCode uintptr, result string)) error {
	if onCompleted == nil {
		return errors.New("EvalWithCompletion requires a completion callback")
	}
	if !e.IsReady() || e.webview == nil {
		return errors.New("webview not ready")
	}
	if e.shuttingDown {
		return errors.New("webview shutting down")
	}
	u16js, err := windows.UTF16PtrFromString(script)
	if err != nil {
		return err
	}
	callback := combridge.New[executeScriptCompletion](executeScriptCompletionFunc(func(errorCode uintptr, result *uint16) {
		if e.shuttingDown {
			return
		}
		onCompleted(errorCode, windows.UTF16PtrToString(result))
	}))
	defer callback.Close()
	hr, _, _ := e.webview.vtbl.ExecuteScript.Call(
		uintptr(unsafe.Pointer(e.webview)),
		uintptr(unsafe.Pointer(u16js)),
		callback.Ref(),
	)
	if windows.Handle(hr) != windows.S_OK {
		err = windows.Errno(hr)
		if !errors.Is(err, windows.ERROR_IO_PENDING) {
			return err
		}
	}
	return nil
}
