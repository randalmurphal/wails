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
static _Atomic int windowEventForwardingCount;

void registerListener(unsigned int event) {
	if (event < MAX_EVENTS) {
		atomic_store_explicit(&hasListener[event], true, memory_order_release);
	}
}

void incrementWindowEventForwardingCount(void) {
	atomic_fetch_add_explicit(&windowEventForwardingCount, 1, memory_order_acq_rel);
}

void decrementWindowEventForwardingCount(void) {
	int cur = atomic_load_explicit(&windowEventForwardingCount, memory_order_acquire);
	while (cur > 0) {
		if (atomic_compare_exchange_weak_explicit(
				&windowEventForwardingCount, &cur, cur - 1,
				memory_order_acq_rel, memory_order_acquire)) {
			return;
		}
	}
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
	if (atomic_load_explicit(&windowEventForwardingCount, memory_order_acquire) > 0) {
		return true;
	}
	return atomic_load_explicit(&hasListener[event], memory_order_acquire);
}

void resetDarwinEventListenersForTest(void) {
	atomic_store_explicit(&windowEventForwardingCount, 0, memory_order_release);
	for (unsigned int i = 0; i < MAX_EVENTS; i++) {
		atomic_store_explicit(&hasListener[i], false, memory_order_release);
	}
}
*/
import "C"

func registerListenerForTest(event uint)     { C.registerListener(C.uint(event)) }
func incrementWindowEventForwardingForTest() { C.incrementWindowEventForwardingCount() }
func decrementWindowEventForwardingForTest() { C.decrementWindowEventForwardingCount() }
func hasListenersForTest(event uint) bool    { return bool(C.hasListeners(C.uint(event))) }
func resetDarwinEventListenersForTest()      { C.resetDarwinEventListenersForTest() }
