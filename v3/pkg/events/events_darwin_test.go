//go:build darwin && !ios && !purego

package events

import "testing"

func TestDarwinHasListenersHonorsRegistrationAndForwarding(t *testing.T) {
	resetDarwinEventListenersForTest()
	t.Cleanup(resetDarwinEventListenersForTest)

	appUpdate := uint(Mac.ApplicationWillUpdate)
	appLaunch := uint(Mac.ApplicationDidFinishLaunching)
	winResize := uint(Mac.WindowDidResize)

	// Unregistered application and window events return false when forwarding is off.
	if hasListenersForTest(appUpdate) {
		t.Fatal("unregistered ApplicationWillUpdate returned true")
	}
	if hasListenersForTest(winResize) {
		t.Fatal("unregistered WindowDidResize returned true while forwarding disabled")
	}

	// Registering an application event enables only that event.
	registerListenerForTest(appLaunch)
	if !hasListenersForTest(appLaunch) {
		t.Fatal("registered ApplicationDidFinishLaunching returned false")
	}
	if hasListenersForTest(appUpdate) {
		t.Fatal("registering ApplicationDidFinishLaunching enabled ApplicationWillUpdate")
	}

	// Refcounted window event forwarding enables window events while at least
	// one forwarding window is open, NEVER unregistered application events,
	// and restores filtering once the last forwarding window closes.
	incrementWindowEventForwardingForTest()
	incrementWindowEventForwardingForTest()
	if !hasListenersForTest(winResize) {
		t.Fatal("WindowDidResize returned false when window event forwarding is enabled")
	}
	if hasListenersForTest(appUpdate) {
		t.Fatal("window event forwarding unexpectedly enabled ApplicationWillUpdate")
	}

	decrementWindowEventForwardingForTest()
	if !hasListenersForTest(winResize) {
		t.Fatal("WindowDidResize disabled prematurely while a second forwarding window remains")
	}
	decrementWindowEventForwardingForTest()
	// Extra decrement must floor at zero without underflowing.
	decrementWindowEventForwardingForTest()
	if hasListenersForTest(winResize) {
		t.Fatal("WindowDidResize still true after last forwarding window closed")
	}
	registerListenerForTest(winResize)
	if !hasListenersForTest(winResize) {
		t.Fatal("registered WindowDidResize returned false")
	}

	// Out-of-bounds event IDs never read past hasListener.
	if hasListenersForTest(999999) {
		t.Fatal("out-of-bounds event returned true")
	}
}
