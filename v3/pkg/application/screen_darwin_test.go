//go:build darwin && !ios && !server

package application

import (
	"strconv"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

// TestAllScreensReturnDIPAndPhysicalGeometry verifies that native NSScreen
// conversion directly emits canonical DIP Bounds/WorkArea and scaled
// PhysicalBounds/PhysicalWorkArea without needing an async cache lookup.
func TestAllScreensReturnDIPAndPhysicalGeometry(t *testing.T) {
	screens := allScreens()
	if len(screens) == 0 {
		t.Skip("no screens attached (headless)")
	}

	primaryCount := 0
	for i, s := range screens {
		if s.IsPrimary {
			primaryCount++
		}
		if s.Bounds.Width <= 0 || s.Bounds.Height <= 0 {
			t.Errorf("screen %d: non-positive DIP bounds %+v", i, s.Bounds)
		}
		if s.WorkArea.Width <= 0 || s.WorkArea.Height <= 0 {
			t.Errorf("screen %d: non-positive DIP workArea %+v", i, s.WorkArea)
		}
		if s.WorkArea.Width > s.Bounds.Width || s.WorkArea.Height > s.Bounds.Height {
			t.Errorf("screen %d: workArea %+v exceeds DIP bounds %+v", i, s.WorkArea, s.Bounds)
		}
		if s.ScaleFactor <= 0 {
			t.Errorf("screen %d: invalid scaleFactor %v", i, s.ScaleFactor)
		}
		wantPhysW := int(float64(s.Bounds.Width) * float64(s.ScaleFactor))
		wantPhysH := int(float64(s.Bounds.Height) * float64(s.ScaleFactor))
		if s.PhysicalBounds.Width != wantPhysW || s.PhysicalBounds.Height != wantPhysH {
			t.Errorf("screen %d: PhysicalBounds=%dx%d, want %dx%d (DIP=%dx%d scale=%v)",
				i, s.PhysicalBounds.Width, s.PhysicalBounds.Height, wantPhysW, wantPhysH,
				s.Bounds.Width, s.Bounds.Height, s.ScaleFactor)
		}
		if s.X != s.Bounds.X || s.Y != s.Bounds.Y {
			t.Errorf("screen %d: X/Y (%d,%d) disagrees with Bounds (%d,%d)", i, s.X, s.Y, s.Bounds.X, s.Bounds.Y)
		}
	}
	if primaryCount != 1 {
		t.Fatalf("found %d primary screens, want 1", primaryCount)
	}
}

func TestNativeScreenOrErrorHandlesValidUncachedAndEmptyScreens(t *testing.T) {
	if _, err := nativeScreenOrError(nil); err == nil {
		t.Fatal("nil screen returned nil error")
	}
	if _, err := nativeScreenOrError(&Screen{}); err == nil {
		t.Fatal("empty screen returned nil error")
	}
	fresh := &Screen{
		ID:        "999999",
		Bounds:    Rect{X: 1470, Y: 0, Width: 2560, Height: 1440},
		WorkArea:  Rect{X: 1470, Y: 25, Width: 2560, Height: 1415},
		IsPrimary: false,
	}
	got, err := nativeScreenOrError(fresh)
	if err != nil {
		t.Fatalf("valid uncached screen returned error: %v", err)
	}
	if got != fresh {
		t.Fatalf("got %p, want fresh native DIP screen %p", got, fresh)
	}
}

type darwinRunSpyImpl struct {
	webviewWindowImpl
	runs  atomic.Int32
	shows atomic.Int32
}

func (s *darwinRunSpyImpl) run()    { s.runs.Add(1) }
func (s *darwinRunSpyImpl) show()   { s.shows.Add(1) }
func (s *darwinRunSpyImpl) on(uint) {}

// TestMacosRunAndConcurrentShowDoNotDeadlock exercises the real WebviewWindow.Run
// and Show paths on macOS (both cgo and purego), including synchronous
// RegisterHook inside the real newWindowImpl AND an overlapping Show() ->
// InvokeSync(w.Run) executing on the UI thread before impl.run drains.
func TestMacosRunAndConcurrentShowDoNotDeadlock(t *testing.T) {
	probe := &threadProbeApp{}
	prevApp := globalApplication
	globalApplication = &App{impl: probe}
	t.Cleanup(func() { globalApplication = prevApp })

	var spy *darwinRunSpyImpl
	prevFactory := newWebviewWindowImpl
	newWebviewWindowImpl = func(w *WebviewWindow) webviewWindowImpl {
		// Run the real macOS constructor so its synchronous RegisterHook runs
		// under the exact same locking as production, then wrap run/show so no
		// live NSApplication loop is required in unit tests.
		realImpl := newWindowImpl(w)
		spy = &darwinRunSpyImpl{webviewWindowImpl: realImpl}
		return spy
	}
	t.Cleanup(func() { newWebviewWindowImpl = prevFactory })

	w := &WebviewWindow{
		eventListeners: make(map[uint][]*WindowEventListener),
		eventHooks:     make(map[uint][]*WindowEventListener),
	}

	// Start Run() off the main thread. It queues construction + impl.run onto
	// the UI thread and waits for the UI queue to drain.
	runDone := make(chan struct{})
	go func() {
		w.Run()
		close(runDone)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		probe.mu.Lock()
		queued := len(probe.pending)
		probe.mu.Unlock()
		if queued > 0 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	// Before the UI turn runs, w.impl must not be published yet so Show()
	// cannot invoke impl.show() on an uninitialized native window.
	if w.windowImpl() != nil {
		t.Fatal("Run published impl before UI-thread initialization")
	}

	// Simulate Show() running on the UI thread ahead of the queued Run() turn:
	// it must construct the real macOS impl (including synchronous RegisterHook),
	// publish w.impl, and run impl.run() once without deadlocking, and the
	// already-queued Run() turn must then observe w.impl != nil and no-op.
	probe.onMain.Store(true)
	w.Show()
	if w.windowImpl() == nil {
		t.Fatal("Show on UI thread did not initialize impl")
	}
	if len(w.eventHooks) == 0 {
		t.Fatal("macOS newWindowImpl did not register its navigation hook")
	}
	// A second Show now takes the initialized impl.show() path.
	w.Show()
	probe.runPending()

	select {
	case <-runDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not complete after draining UI queue")
	}
	if spy.runs.Load() != 1 || spy.shows.Load() != 1 {
		t.Fatalf("runs=%d shows=%d, want 1 and 1", spy.runs.Load(), spy.shows.Load())
	}
}

// TestScreenStringsSurviveAutoreleasePool guards against storing autoreleased
// UTF8String buffers in the C Screen struct (#5556). getAllScreens runs inside
// an explicit autorelease pool that drains before the structs reach Go, so the
// screen id and name must be malloc'd copies — a dangling pointer into a
// drained pool yields garbage here (deterministically so under
// MallocScribble=1, which poisons freed memory with 0x55 bytes).
func TestScreenStringsSurviveAutoreleasePool(t *testing.T) {
	screens := allScreens()
	if len(screens) == 0 {
		t.Skip("no screens attached (headless)")
	}

	for i, screen := range screens {
		// The id is the CGDirectDisplayID formatted with %d, so it must
		// parse back as an integer.
		if _, err := strconv.ParseInt(screen.ID, 10, 64); err != nil {
			t.Errorf("screen %d: ID %q is not numeric — points at freed memory? %v", i, screen.ID, err)
		}
		if !utf8.ValidString(screen.Name) {
			t.Errorf("screen %d: Name %q is not valid UTF-8 — points at freed memory?", i, screen.Name)
		}
		t.Logf("screen %d: ID=%q Name=%q primary=%v", i, screen.ID, screen.Name, screen.IsPrimary)
	}
}
