package application

import (
	"strings"
	"testing"
	"time"

	"github.com/wailsapp/wails/v3/pkg/events"
)

type eventForwardingImpl struct {
	webviewWindowImpl
	scripts []string
}

func (*eventForwardingImpl) on(uint) {}

func (e *eventForwardingImpl) execJS(js string) {
	e.scripts = append(e.scripts, js)
}

func TestWindowEventForwardingPreservesNativeCallbacks(t *testing.T) {
	for _, disabled := range []bool{false, true} {
		t.Run(map[bool]string{false: "default", true: "disabled"}[disabled], func(t *testing.T) {
			probe := &threadProbeApp{}
			probe.onMain.Store(true)
			prevApp := globalApplication
			globalApplication = &App{impl: probe}
			t.Cleanup(func() { globalApplication = prevApp })

			impl := &eventForwardingImpl{}
			window := &WebviewWindow{
				options:        WebviewWindowOptions{DisableWindowEventForwarding: disabled},
				impl:           impl,
				runtimeLoaded:  true,
				eventListeners: make(map[uint][]*WindowEventListener),
				eventHooks:     make(map[uint][]*WindowEventListener),
			}
			called := make(chan struct{}, 1)
			hooked := false
			window.RegisterHook(events.Common.WindowDidResize, func(*WindowEvent) { hooked = true })
			window.OnWindowEvent(events.Common.WindowDidResize, func(*WindowEvent) { called <- struct{}{} })
			window.HandleWindowEvent(uint(events.Common.WindowDidResize))
			probe.runPending()
			if !hooked {
				t.Fatal("native hook did not run")
			}
			select {
			case <-called:
			case <-time.After(time.Second):
				t.Fatal("native listener did not run")
			}
			want := 1
			if disabled {
				want = 0
			}
			if len(impl.scripts) != want {
				t.Fatalf("executed %d scripts, want %d (%v)", len(impl.scripts), want, impl.scripts)
			}
			// Explicit event delivery and bootstrap ExecJS remain available.
			window.DispatchWailsEvent(&CustomEvent{Name: "explicit"})
			window.ExecJS("bootstrap()")
			probe.runPending()
			if len(impl.scripts) != want+2 || !strings.Contains(impl.scripts[want], "explicit") || impl.scripts[want+1] != "bootstrap()" {
				t.Fatalf("explicit JavaScript delivery changed: %v", impl.scripts)
			}
		})
	}
}

func TestEmitSkipsDeadLetterWindowEventsWhenForwardingDisabled(t *testing.T) {
	ch := make(chan *windowEvent, 2)

	drain := func() {
		for {
			select {
			case <-ch:
			default:
				return
			}
		}
	}

	w := &WebviewWindow{
		id:             42,
		options:        WebviewWindowOptions{DisableWindowEventForwarding: true},
		eventListeners: make(map[uint][]*WindowEventListener),
		eventHooks:     make(map[uint][]*WindowEventListener),
	}

	// Emitting an event with no hooks, no listeners, and JS forwarding disabled
	// must skip enqueueing. Check predicate + single bounded send so a
	// regression fails immediately instead of blocking.
	if w.hasEventConsumers(uint(events.Windows.WindowPaint)) {
		t.Fatal("hasEventConsumers = true with no hooks, no listeners, and forwarding disabled")
	}
	w.emitTo(events.Windows.WindowPaint, ch)
	if got := len(ch); got != 0 {
		t.Fatalf("queued %d dead-letter events, want 0", got)
	}

	// Registering a native listener enables emission for that event only.
	cancelListener := w.OnWindowEvent(events.Windows.WindowPaint, func(*WindowEvent) {})
	w.emitTo(events.Windows.WindowPaint, ch)
	if got := len(ch); got != 1 {
		t.Fatalf("queued %d events with listener, want 1", got)
	}
	drain()
	cancelListener()

	// After unsubscribing, dead-letter events are skipped again.
	w.emitTo(events.Windows.WindowPaint, ch)
	if got := len(ch); got != 0 {
		t.Fatalf("queued %d events after unsubscribe, want 0", got)
	}

	// Registering a native hook also enables emission.
	cancelHook := w.RegisterHook(events.Windows.WindowPaint, func(*WindowEvent) {})
	w.emitTo(events.Windows.WindowPaint, ch)
	if got := len(ch); got != 1 {
		t.Fatalf("queued %d events with hook, want 1", got)
	}
	drain()
	cancelHook()

	// When JS forwarding is enabled (default), events are always emitted.
	w.options.DisableWindowEventForwarding = false
	w.emitTo(events.Windows.WindowPaint, ch)
	if got := len(ch); got != 1 {
		t.Fatalf("queued %d events with forwarding enabled, want 1", got)
	}
}

func TestHandleWindowEventSelfRemovingHookDoesNotSkipNextHook(t *testing.T) {
	w := &WebviewWindow{
		options:        WebviewWindowOptions{DisableWindowEventForwarding: true},
		eventListeners: make(map[uint][]*WindowEventListener),
		eventHooks:     make(map[uint][]*WindowEventListener),
	}
	var order []int
	var cancelFirst func()
	cancelFirst = w.RegisterHook(events.Common.WindowDidResize, func(*WindowEvent) {
		order = append(order, 1)
		cancelFirst()
	})
	w.RegisterHook(events.Common.WindowDidResize, func(*WindowEvent) {
		order = append(order, 2)
	})

	w.HandleWindowEvent(uint(events.Common.WindowDidResize))
	if len(order) != 2 || order[0] != 1 || order[1] != 2 {
		t.Fatalf("hook invocation order = %v, want [1 2]", order)
	}

	// Second event must only run hook 2 because hook 1 removed itself.
	order = nil
	w.HandleWindowEvent(uint(events.Common.WindowDidResize))
	if len(order) != 1 || order[0] != 2 {
		t.Fatalf("second hook invocation order = %v, want [2]", order)
	}
}
