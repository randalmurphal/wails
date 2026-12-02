//go:build darwin && purego

package application

import (
	"testing"

	"github.com/wailsapp/wails/v3/pkg/events"
)

func TestMacosAppOnRecordsListener(t *testing.T) {
	eventID := uint(events.Mac.ApplicationDidFinishLaunching)
	other := uint(events.Mac.ApplicationDidHide)
	if other == eventID {
		t.Skip("test event ids must differ")
	}

	appEventListeners.Delete(eventID)
	appEventListeners.Delete(other)
	t.Cleanup(func() {
		appEventListeners.Delete(eventID)
		appEventListeners.Delete(other)
	})

	app := &macosApp{}
	app.on(eventID)

	if _, ok := appEventListeners.Load(eventID); !ok {
		t.Fatalf("macosApp.on(%d) did not record the listener", eventID)
	}
	if _, ok := appEventListeners.Load(other); ok {
		t.Fatalf("macosApp.on(%d) recorded unrelated event %d", eventID, other)
	}

	// hasAppListener honors the recorded table (mirroring cgo hasListeners).
	if !hasAppListener(eventID) {
		t.Fatalf("hasAppListener(%d) = false, want true", eventID)
	}
	if hasAppListener(other) {
		t.Fatalf("hasAppListener(%d) = true, want false for unregistered event", other)
	}

	winEvent := uint(events.Mac.WindowDidResize)
	appEventListeners.Delete(winEvent)
	prevForwarding := windowEventForwardingEnabled.Swap(false)
	t.Cleanup(func() {
		appEventListeners.Delete(winEvent)
		windowEventForwardingEnabled.Store(prevForwarding)
	})
	if hasWindowListener(winEvent) {
		t.Fatalf("hasWindowListener(%d) = true, want false with forwarding disabled", winEvent)
	}
	windowEventForwardingEnabled.Store(true)
	if !hasWindowListener(winEvent) {
		t.Fatalf("hasWindowListener(%d) = false, want true with forwarding enabled", winEvent)
	}
	if hasAppListener(other) {
		t.Fatalf("windowEventForwardingEnabled unexpectedly enabled unregistered app event %d", other)
	}
	windowEventForwardingEnabled.Store(false)
	(&macosWebviewWindow{}).on(winEvent)
	if !hasWindowListener(winEvent) {
		t.Fatalf("hasWindowListener(%d) = false after macosWebviewWindow.on", winEvent)
	}
}
