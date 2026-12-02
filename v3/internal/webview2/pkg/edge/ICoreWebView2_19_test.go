//go:build windows

package edge

import (
	"testing"
	"unsafe"

	"github.com/wailsapp/wails/v3/internal/webview2/pkg/webview2"
)

// Compile-time ABI verification against the generated WebView2 IDL vtable:
// both differences must evaluate to 0 or compilation fails with constant
// unsigned underflow.
const (
	_ = uint(unsafe.Offsetof(iCoreWebView2_19Vtbl{}.GetMemoryUsageTargetLevel) - unsafe.Offsetof(webview2.ICoreWebView2_19Vtbl{}.GetMemoryUsageTargetLevel))
	_ = uint(unsafe.Offsetof(webview2.ICoreWebView2_19Vtbl{}.GetMemoryUsageTargetLevel) - unsafe.Offsetof(iCoreWebView2_19Vtbl{}.GetMemoryUsageTargetLevel))
	_ = uint(unsafe.Offsetof(iCoreWebView2_19Vtbl{}.PutMemoryUsageTargetLevel) - unsafe.Offsetof(webview2.ICoreWebView2_19Vtbl{}.PutMemoryUsageTargetLevel))
	_ = uint(unsafe.Offsetof(webview2.ICoreWebView2_19Vtbl{}.PutMemoryUsageTargetLevel) - unsafe.Offsetof(iCoreWebView2_19Vtbl{}.PutMemoryUsageTargetLevel))
	_ = uint(unsafe.Sizeof(iCoreWebView2_19Vtbl{}) - unsafe.Sizeof(webview2.ICoreWebView2_19Vtbl{}))
	_ = uint(unsafe.Sizeof(webview2.ICoreWebView2_19Vtbl{}) - unsafe.Sizeof(iCoreWebView2_19Vtbl{}))
	_ = uint(COREWEBVIEW2_MEMORY_USAGE_TARGET_LEVEL_NORMAL - COREWEBVIEW2_MEMORY_USAGE_TARGET_LEVEL(webview2.COREWEBVIEW2_MEMORY_USAGE_TARGET_LEVEL_NORMAL))
	_ = uint(COREWEBVIEW2_MEMORY_USAGE_TARGET_LEVEL(webview2.COREWEBVIEW2_MEMORY_USAGE_TARGET_LEVEL_NORMAL) - COREWEBVIEW2_MEMORY_USAGE_TARGET_LEVEL_NORMAL)
	_ = uint(COREWEBVIEW2_MEMORY_USAGE_TARGET_LEVEL_LOW - COREWEBVIEW2_MEMORY_USAGE_TARGET_LEVEL(webview2.COREWEBVIEW2_MEMORY_USAGE_TARGET_LEVEL_LOW))
	_ = uint(COREWEBVIEW2_MEMORY_USAGE_TARGET_LEVEL(webview2.COREWEBVIEW2_MEMORY_USAGE_TARGET_LEVEL_LOW) - COREWEBVIEW2_MEMORY_USAGE_TARGET_LEVEL_LOW)
	_ = uint(unsafe.Offsetof(iCoreWebView2WebMessageReceivedEventArgs2Vtbl{}.GetAdditionalObjects) - unsafe.Offsetof(webview2.ICoreWebView2WebMessageReceivedEventArgs2Vtbl{}.GetAdditionalObjects))
	_ = uint(unsafe.Offsetof(webview2.ICoreWebView2WebMessageReceivedEventArgs2Vtbl{}.GetAdditionalObjects) - unsafe.Offsetof(iCoreWebView2WebMessageReceivedEventArgs2Vtbl{}.GetAdditionalObjects))
	_ = uint(unsafe.Offsetof(_ICoreWebView2NavigationStartingEventArgsVtbl{}.GetNavigationId) - unsafe.Offsetof(webview2.ICoreWebView2NavigationStartingEventArgsVtbl{}.GetNavigationId))
	_ = uint(unsafe.Offsetof(webview2.ICoreWebView2NavigationStartingEventArgsVtbl{}.GetNavigationId) - unsafe.Offsetof(_ICoreWebView2NavigationStartingEventArgsVtbl{}.GetNavigationId))
	_ = uint(unsafe.Offsetof(_ICoreWebView2NavigationCompletedEventArgsVtbl{}.GetNavigationId) - unsafe.Offsetof(webview2.ICoreWebView2NavigationCompletedEventArgsVtbl{}.GetNavigationId))
	_ = uint(unsafe.Offsetof(webview2.ICoreWebView2NavigationCompletedEventArgsVtbl{}.GetNavigationId) - unsafe.Offsetof(_ICoreWebView2NavigationCompletedEventArgsVtbl{}.GetNavigationId))
)

func TestMemoryUsageTargetLevelGuardsUnreadyChromium(t *testing.T) {
	e := NewChromium()
	if err := e.SetMemoryUsageTargetLevel(COREWEBVIEW2_MEMORY_USAGE_TARGET_LEVEL_LOW); err == nil {
		t.Fatal("SetMemoryUsageTargetLevel succeeded on unready Chromium")
	}
	if _, err := e.GetMemoryUsageTargetLevel(); err == nil {
		t.Fatal("GetMemoryUsageTargetLevel succeeded on unready Chromium")
	}
	if err := e.TrySuspend(); err == nil {
		t.Fatal("TrySuspend succeeded on unready Chromium")
	}
	if err := e.Resume(); err == nil {
		t.Fatal("Resume succeeded on unready Chromium")
	}
	if _, err := e.IsSuspended(); err == nil {
		t.Fatal("IsSuspended succeeded on unready Chromium")
	}
}
