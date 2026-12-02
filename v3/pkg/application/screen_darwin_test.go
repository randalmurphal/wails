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
	parent          *WebviewWindow
	runs            atomic.Int32
	shows           atomic.Int32
	hides           atomic.Int32
	visibleAfterRun atomic.Bool
}

func (s *darwinRunSpyImpl) run() {
	s.runs.Add(1)
	s.visibleAfterRun.Store(!s.parent.options.Hidden)
}
func (s *darwinRunSpyImpl) show() {
	s.shows.Add(1)
	s.visibleAfterRun.Store(true)
}
func (s *darwinRunSpyImpl) hide() {
	s.hides.Add(1)
	s.visibleAfterRun.Store(false)
}
func (s *darwinRunSpyImpl) on(uint) {}

type activationBlockedApp struct {
	threadProbeApp
	activated  atomic.Bool
	waitCalled atomic.Bool
	activateC  chan struct{}
}

func (a *activationBlockedApp) isActivated() bool {
	return a.activated.Load()
}

func (a *activationBlockedApp) waitForActivation() {
	a.waitCalled.Store(true)
	if a.activateC != nil {
		<-a.activateC
	}
}

// TestMacosRunAndConcurrentShowDoNotDeadlock exercises the real WebviewWindow.Run,
// Show, and Hide paths on macOS (both cgo and purego): synchronous RegisterHook
// inside the real newWindowImpl, pre-activation Show (ServiceStartup and GTK4
// post-running pre-activation error handlers), RegisterService error-handler
// Show without runLock recursion, single Show on a Hidden window in both race
// orderings, and queued Show followed by Hide without stale overwrites.
func TestMacosRunAndConcurrentShowDoNotDeadlock(t *testing.T) {
	t.Run("show before startup or GTK activation records visibility without blocking", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			running bool
		}{
			{name: "before running (ServiceStartup)", running: false},
			{name: "running before GTK activation (shortcut error handler)", running: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				probe := &activationBlockedApp{}
				prevApp := globalApplication
				globalApplication = &App{impl: probe, running: tc.running}
				t.Cleanup(func() { globalApplication = prevApp })

				w := &WebviewWindow{
					options:        WebviewWindowOptions{Hidden: true},
					eventListeners: make(map[uint][]*WindowEventListener),
					eventHooks:     make(map[uint][]*WindowEventListener),
				}
				w.Show()
				if probe.waitCalled.Load() {
					t.Fatal("pre-activation Show waited for GTK activation on the main thread")
				}
				if w.isHiddenRequested() {
					t.Fatal("pre-activation Show did not record visible intent")
				}
				if w.windowImpl() != nil {
					t.Fatal("pre-activation Show initialized impl before activation")
				}
			})
		}
	})

	t.Run("late RegisterService error handler calling Show does not deadlock on runLock", func(t *testing.T) {
		probe := &activationBlockedApp{}
		w := &WebviewWindow{
			options:        WebviewWindowOptions{Hidden: true},
			eventListeners: make(map[uint][]*WindowEventListener),
			eventHooks:     make(map[uint][]*WindowEventListener),
		}
		var handlerRan atomic.Bool
		app := &App{
			impl:    probe,
			running: true,
			options: Options{
				ErrorHandler: func(error) {
					w.Show()
					handlerRan.Store(true)
				},
			},
		}
		prevApp := globalApplication
		globalApplication = app
		t.Cleanup(func() { globalApplication = prevApp })

		done := make(chan struct{})
		go func() {
			app.RegisterService(NewService(&struct{}{}))
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("RegisterService deadlocked calling ErrorHandler -> Show")
		}
		if !handlerRan.Load() || w.isHiddenRequested() {
			t.Fatalf("handlerRan=%v hidden=%v, want true and false", handlerRan.Load(), w.isHiddenRequested())
		}
	})

	t.Run("single show wins race ahead of queued run on hidden window", func(t *testing.T) {
		probe := &threadProbeApp{}
		prevApp := globalApplication
		globalApplication = &App{impl: probe, running: true}
		t.Cleanup(func() { globalApplication = prevApp })

		var spy *darwinRunSpyImpl
		prevFactory := newWebviewWindowImpl
		newWebviewWindowImpl = func(w *WebviewWindow) webviewWindowImpl {
			realImpl := newWindowImpl(w)
			spy = &darwinRunSpyImpl{webviewWindowImpl: realImpl, parent: w}
			return spy
		}
		t.Cleanup(func() { newWebviewWindowImpl = prevFactory })

		w := &WebviewWindow{
			options:        WebviewWindowOptions{Hidden: true},
			eventListeners: make(map[uint][]*WindowEventListener),
			eventHooks:     make(map[uint][]*WindowEventListener),
		}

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
		if w.windowImpl() != nil {
			t.Fatal("Run published impl before UI-thread initialization")
		}

		// Single Show() on UI thread wins ahead of queued Run(): constructs the
		// real macOS impl (including synchronous RegisterHook) with Hidden=false
		// so the window is visible without needing a second Show().
		probe.onMain.Store(true)
		w.Show()
		if w.windowImpl() == nil {
			t.Fatal("Show on UI thread did not initialize impl")
		}
		if len(w.eventHooks) == 0 {
			t.Fatal("macOS newWindowImpl did not register its navigation hook")
		}
		probe.runPending()

		select {
		case <-runDone:
		case <-time.After(2 * time.Second):
			t.Fatal("Run did not complete after draining UI queue")
		}
		if spy.runs.Load() != 1 || !spy.visibleAfterRun.Load() || w.options.Hidden {
			t.Fatalf("runs=%d visible=%v hidden=%v, want runs=1 visible=true hidden=false",
				spy.runs.Load(), spy.visibleAfterRun.Load(), w.options.Hidden)
		}
	})

	t.Run("run wins race ahead of single show on hidden window", func(t *testing.T) {
		probe := &threadProbeApp{}
		prevApp := globalApplication
		globalApplication = &App{impl: probe, running: true}
		t.Cleanup(func() { globalApplication = prevApp })

		var spy *darwinRunSpyImpl
		prevFactory := newWebviewWindowImpl
		newWebviewWindowImpl = func(w *WebviewWindow) webviewWindowImpl {
			realImpl := newWindowImpl(w)
			spy = &darwinRunSpyImpl{webviewWindowImpl: realImpl, parent: w}
			return spy
		}
		t.Cleanup(func() { newWebviewWindowImpl = prevFactory })

		w := &WebviewWindow{
			options:        WebviewWindowOptions{Hidden: true},
			eventListeners: make(map[uint][]*WindowEventListener),
			eventHooks:     make(map[uint][]*WindowEventListener),
		}

		runDone := make(chan struct{})
		showDone := make(chan struct{})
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
		// Off-thread Show() queues behind Run().
		go func() {
			w.Show()
			close(showDone)
		}()
		for time.Now().Before(deadline) {
			probe.mu.Lock()
			queued := len(probe.pending)
			probe.mu.Unlock()
			if queued >= 2 {
				break
			}
			time.Sleep(time.Millisecond)
		}

		probe.onMain.Store(true)
		probe.runPending()

		for _, ch := range []chan struct{}{runDone, showDone} {
			select {
			case <-ch:
			case <-time.After(2 * time.Second):
				t.Fatal("Run/Show did not complete after draining UI queue")
			}
		}
		if spy.runs.Load() != 1 || spy.shows.Load() != 1 || !spy.visibleAfterRun.Load() || w.options.Hidden {
			t.Fatalf("runs=%d shows=%d visible=%v hidden=%v, want runs=1 shows=1 visible=true hidden=false",
				spy.runs.Load(), spy.shows.Load(), spy.visibleAfterRun.Load(), w.options.Hidden)
		}
	})

	t.Run("queued Show then Hide converges hidden without stale option overwrite", func(t *testing.T) {
		probe := &threadProbeApp{}
		prevApp := globalApplication
		globalApplication = &App{impl: probe, running: true}
		t.Cleanup(func() { globalApplication = prevApp })

		var spy *darwinRunSpyImpl
		prevFactory := newWebviewWindowImpl
		newWebviewWindowImpl = func(w *WebviewWindow) webviewWindowImpl {
			realImpl := newWindowImpl(w)
			spy = &darwinRunSpyImpl{webviewWindowImpl: realImpl, parent: w}
			return spy
		}
		t.Cleanup(func() { newWebviewWindowImpl = prevFactory })

		w := &WebviewWindow{
			options:        WebviewWindowOptions{Hidden: true},
			eventListeners: make(map[uint][]*WindowEventListener),
			eventHooks:     make(map[uint][]*WindowEventListener),
		}
		probe.onMain.Store(true)
		w.Run()
		probe.onMain.Store(false)

		showDone := make(chan struct{})
		hideDone := make(chan struct{})
		go func() {
			w.Show()
			close(showDone)
		}()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			probe.mu.Lock()
			queued := len(probe.pending)
			probe.mu.Unlock()
			if queued >= 1 {
				break
			}
			time.Sleep(time.Millisecond)
		}
		go func() {
			w.Hide()
			close(hideDone)
		}()
		for time.Now().Before(deadline) {
			probe.mu.Lock()
			queued := len(probe.pending)
			probe.mu.Unlock()
			if queued >= 2 {
				break
			}
			time.Sleep(time.Millisecond)
		}

		probe.onMain.Store(true)
		probe.runPending()

		for _, ch := range []chan struct{}{showDone, hideDone} {
			select {
			case <-ch:
			case <-time.After(2 * time.Second):
				t.Fatal("Show/Hide did not complete after draining UI queue")
			}
		}
		if spy.visibleAfterRun.Load() || !w.options.Hidden || !w.isHiddenRequested() {
			t.Fatalf("visible=%v options.Hidden=%v requested=%v, want false, true, true",
				spy.visibleAfterRun.Load(), w.options.Hidden, w.isHiddenRequested())
		}
	})

	t.Run("navigation showIfNotHiddenOnUIThread never overwrites queued Hide", func(t *testing.T) {
		probe := &threadProbeApp{}
		prevApp := globalApplication
		globalApplication = &App{impl: probe, running: true}
		t.Cleanup(func() { globalApplication = prevApp })

		var spy *darwinRunSpyImpl
		prevFactory := newWebviewWindowImpl
		newWebviewWindowImpl = func(w *WebviewWindow) webviewWindowImpl {
			realImpl := newWindowImpl(w)
			spy = &darwinRunSpyImpl{webviewWindowImpl: realImpl, parent: w}
			return spy
		}
		t.Cleanup(func() { newWebviewWindowImpl = prevFactory })

		w := &WebviewWindow{
			options:        WebviewWindowOptions{Hidden: false},
			eventListeners: make(map[uint][]*WindowEventListener),
			eventHooks:     make(map[uint][]*WindowEventListener),
		}
		probe.onMain.Store(true)
		w.Run()

		// Off-thread Hide records hidden intent and queues applyVisibilityOnUIThread.
		probe.onMain.Store(false)
		hideDone := make(chan struct{})
		go func() {
			w.Hide()
			close(hideDone)
		}()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			probe.mu.Lock()
			queued := len(probe.pending)
			probe.mu.Unlock()
			if queued >= 1 {
				break
			}
			time.Sleep(time.Millisecond)
		}

		// First navigation fires on UI thread before queued Hide runs:
		// showIfNotHiddenOnUIThread must NOT call Show or flip hidden intent.
		probe.onMain.Store(true)
		if w.showIfNotHiddenOnUIThread() {
			t.Fatal("showIfNotHiddenOnUIThread returned true despite queued Hide")
		}
		probe.runPending()
		select {
		case <-hideDone:
		case <-time.After(2 * time.Second):
			t.Fatal("Hide did not complete")
		}
		if spy.shows.Load() != 0 || spy.visibleAfterRun.Load() || !w.options.Hidden {
			t.Fatalf("shows=%d visible=%v hidden=%v, want 0, false, true",
				spy.shows.Load(), spy.visibleAfterRun.Load(), w.options.Hidden)
		}
	})

	t.Run("pre-activation runOrDeferToAppRun defers only main-thread windows", func(t *testing.T) {
		probe := &activationBlockedApp{activateC: make(chan struct{})}
		app := &App{impl: probe, running: true}
		prevApp := globalApplication
		globalApplication = app
		t.Cleanup(func() { globalApplication = prevApp })

		var spy atomic.Pointer[darwinRunSpyImpl]
		prevFactory := newWebviewWindowImpl
		newWebviewWindowImpl = func(w *WebviewWindow) webviewWindowImpl {
			realImpl := newWindowImpl(w)
			s := &darwinRunSpyImpl{webviewWindowImpl: realImpl, parent: w}
			spy.Store(s)
			return s
		}
		t.Cleanup(func() { newWebviewWindowImpl = prevFactory })

		// 1. Non-window runnable (e.g. SystemTray) runs synchronously on the main thread.
		probe.onMain.Store(true)
		var ranInline bool
		app.runOrDeferToAppRun(runnableFunc(func() { ranInline = true }))
		if !ranInline {
			t.Fatal("non-window runnable was unexpectedly deferred off the main thread")
		}

		// 2. Main-thread pre-activation WebviewWindow returns immediately instead
		// of deadlocking on waitForActivation(), then initializes once activation closes.
		w := &WebviewWindow{
			options:        WebviewWindowOptions{Hidden: true},
			eventListeners: make(map[uint][]*WindowEventListener),
			eventHooks:     make(map[uint][]*WindowEventListener),
		}
		app.runOrDeferToAppRun(w)

		// Wait until the deferred goroutine enters waitForActivation().
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) && !probe.waitCalled.Load() {
			time.Sleep(time.Millisecond)
		}
		if !probe.waitCalled.Load() {
			t.Fatal("deferred pre-activation window did not wait for activation")
		}

		// The deferred worker runs off the main thread, so once activation closes
		// it queues InvokeSync onto probe.pending; drain it on the main thread.
		probe.onMain.Store(false)
		probe.activated.Store(true)
		close(probe.activateC)
		deadline = time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			probe.runPending()
			if s := spy.Load(); s != nil && s.runs.Load() == 1 {
				break
			}
			time.Sleep(time.Millisecond)
		}
		if s := spy.Load(); s == nil || s.runs.Load() != 1 {
			t.Fatal("deferred pre-activation window did not run after activation")
		}
	})
}

type runnableFunc func()

func (f runnableFunc) Run() { f() }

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
