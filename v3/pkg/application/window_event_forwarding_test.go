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
	// Isolate windowEvents from any background consumer goroutine started by
	// earlier tests (e.g., server-mode app.Run tests in the same package binary).
	ch := make(chan *windowEvent, 5)
	prev := windowEvents
	windowEvents = ch
	t.Cleanup(func() { windowEvents = prev })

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
	// must not block or push onto windowEvents (even past its 5-slot buffer).
	for i := 0; i < cap(ch)+10; i++ {
		w.emit(events.Windows.WindowPaint)
	}
	if got := len(ch); got != 0 {
		t.Fatalf("queued %d dead-letter events, want 0", got)
	}

	// Registering a native listener enables emission for that event only.
	cancelListener := w.OnWindowEvent(events.Windows.WindowPaint, func(*WindowEvent) {})
	w.emit(events.Windows.WindowPaint)
	if got := len(ch); got != 1 {
		t.Fatalf("queued %d events with listener, want 1", got)
	}
	drain()
	cancelListener()

	// After unsubscribing, dead-letter events are skipped again.
	w.emit(events.Windows.WindowPaint)
	if got := len(ch); got != 0 {
		t.Fatalf("queued %d events after unsubscribe, want 0", got)
	}

	// Registering a native hook also enables emission.
	cancelHook := w.RegisterHook(events.Windows.WindowPaint, func(*WindowEvent) {})
	w.emit(events.Windows.WindowPaint)
	if got := len(ch); got != 1 {
		t.Fatalf("queued %d events with hook, want 1", got)
	}
	drain()
	cancelHook()

	// When JS forwarding is enabled (default), events are always emitted.
	w.options.DisableWindowEventForwarding = false
	w.emit(events.Windows.WindowPaint)
	if got := len(ch); got != 1 {
		t.Fatalf("queued %d events with forwarding enabled, want 1", got)
	}
}
