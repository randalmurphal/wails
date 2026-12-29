//go:build darwin && purego

package application

import (
	"testing"

	"github.com/wailsapp/wails/v3/pkg/events"
)

func TestMacosPuregoPushAppEventGatesUnregisteredEvents(t *testing.T) {
	eventID := events.Mac.ApplicationDidFinishLaunching
	updateID := events.Mac.ApplicationDidUpdate

	appEventListeners.Delete(uint(eventID))
	appEventListeners.Delete(uint(updateID))
	prevCount := windowEventForwardingCount.Swap(0)
	t.Cleanup(func() {
		appEventListeners.Delete(uint(eventID))
		appEventListeners.Delete(uint(updateID))
		windowEventForwardingCount.Store(prevCount)
	})

	ch := make(chan *ApplicationEvent, 4)

	// Unregistered application update ticks must not enqueue onto applicationEvents.
	pushAppEventTo(updateID, nil, ch)
	if len(ch) != 0 {
		t.Fatalf("pushAppEventTo queued %d unregistered events, want 0", len(ch))
	}

	// Window event forwarding must not open the gate for unregistered app events.
	registerWindowEventForwarding()
	pushAppEventTo(updateID, nil, ch)
	if len(ch) != 0 {
		t.Fatalf("pushAppEventTo queued %d app events under window forwarding, want 0", len(ch))
	}
	unregisterWindowEventForwarding()

	// Registering a listener opens the production enqueue boundary for that event only.
	(&macosApp{}).on(uint(eventID))
	pushAppEventTo(eventID, nil, ch)
	if len(ch) != 1 {
		t.Fatalf("pushAppEventTo queued %d registered events, want 1", len(ch))
	}
	if ev := <-ch; ev.Id != uint(eventID) {
		t.Fatalf("queued event id = %d, want %d", ev.Id, eventID)
	}
	pushAppEventTo(updateID, nil, ch)
	if len(ch) != 0 {
		t.Fatalf("pushAppEventTo queued unrelated event %d", updateID)
	}
}

func TestMacosPuregoWindowForwardingRefcountRestoresFiltering(t *testing.T) {
	winEvent := uint(events.Mac.WindowDidResize)
	appEventListeners.Delete(winEvent)
	prevCount := windowEventForwardingCount.Swap(0)
	t.Cleanup(func() {
		appEventListeners.Delete(winEvent)
		windowEventForwardingCount.Store(prevCount)
	})

	if hasWindowListener(winEvent) {
		t.Fatal("hasWindowListener returned true with forwarding count 0 and no listeners")
	}

	registerWindowEventForwarding()
	registerWindowEventForwarding()
	if !hasWindowListener(winEvent) {
		t.Fatal("hasWindowListener returned false with two forwarding windows")
	}

	unregisterWindowEventForwarding()
	if !hasWindowListener(winEvent) {
		t.Fatal("hasWindowListener disabled prematurely with one forwarding window left")
	}

	unregisterWindowEventForwarding()
	// Extra unregister must floor at zero without underflowing.
	unregisterWindowEventForwarding()
	if hasWindowListener(winEvent) {
		t.Fatal("hasWindowListener remained true after last forwarding window closed")
	}

	(&macosWebviewWindow{}).on(winEvent)
	if !hasWindowListener(winEvent) {
		t.Fatal("hasWindowListener returned false after explicit macosWebviewWindow.on")
	}
}

func TestMacosPuregoProcessMessageSetsChildFrame(t *testing.T) {
	drain := func() {
		for {
			select {
			case <-windowMessageBuffer:
			default:
				return
			}
		}
	}
	drain()
	t.Cleanup(drain)

	processMessage(7, "wails:drag", "https://example.com", false)
	childMsg := <-windowMessageBuffer
	if !childMsg.childFrame || childMsg.originInfo == nil || childMsg.originInfo.IsMainFrame {
		t.Fatalf("child message = %+v, want childFrame=true and IsMainFrame=false", childMsg)
	}

	processMessage(7, "wails:drag", "http://127.0.0.1:1234", true)
	mainMsg := <-windowMessageBuffer
	if mainMsg.childFrame || mainMsg.originInfo == nil || !mainMsg.originInfo.IsMainFrame {
		t.Fatalf("main message = %+v, want childFrame=false and IsMainFrame=true", mainMsg)
	}
}
