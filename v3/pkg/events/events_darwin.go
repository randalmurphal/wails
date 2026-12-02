//go:build darwin && !ios && !purego

package events

/*
#cgo CFLAGS:  -x objective-c
#cgo LDFLAGS: -framework Cocoa -mmacosx-version-min=10.13

#include "events_darwin.h"
#include <stdlib.h>
#include <stdbool.h>
#include <stdatomic.h>

static _Atomic bool hasListener[MAX_EVENTS];
static _Atomic bool windowEventForwardingEnabled;

void registerListener(unsigned int event) {
	if (event < MAX_EVENTS) {
		atomic_store_explicit(&hasListener[event], true, memory_order_release);
	}
}

void setWindowEventForwardingEnabled(bool enabled) {
	atomic_store_explicit(&windowEventForwardingEnabled, enabled, memory_order_release);
}

bool hasListeners(unsigned int event) {
	if (event >= MAX_EVENTS) {
		return false;
	}
	// Application events are never forwarded to JavaScript (see EventManager.handleApplicationEvent),
	// so only cross CGO when a Go listener or hook is registered. This silences high-frequency
	// AppKit runloop-tick callbacks like applicationWillUpdate/applicationDidUpdate by default.
	if (event >= EventApplicationDidBecomeActive && event <= EventApplicationWillUpdate) {
		return atomic_load_explicit(&hasListener[event], memory_order_acquire);
	}
	if (atomic_load_explicit(&windowEventForwardingEnabled, memory_order_acquire)) {
		return true;
	}
	return atomic_load_explicit(&hasListener[event], memory_order_acquire);
}

void resetDarwinEventListenersForTest(void) {
	atomic_store_explicit(&windowEventForwardingEnabled, false, memory_order_release);
	for (unsigned int i = 0; i < MAX_EVENTS; i++) {
		atomic_store_explicit(&hasListener[i], false, memory_order_release);
	}
}
*/
import "C"

func registerListenerForTest(event uint)             { C.registerListener(C.uint(event)) }
func setWindowEventForwardingEnabledForTest(on bool) { C.setWindowEventForwardingEnabled(C.bool(on)) }
func hasListenersForTest(event uint) bool            { return bool(C.hasListeners(C.uint(event))) }
func resetDarwinEventListenersForTest()              { C.resetDarwinEventListenersForTest() }
