//go:build darwin && !ios && !server

package application

import (
	"strconv"
	"testing"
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

// TestMacosNewWindowImplDoesNotDeadlockWithRunLocking exercises the real macOS
// constructor path (both cgo and purego) synchronously registering hooks on
// WebviewWindow during startup without deadlocking on implLock.
func TestMacosNewWindowImplDoesNotDeadlockWithRunLocking(t *testing.T) {
	w := &WebviewWindow{
		eventListeners: make(map[uint][]*WindowEventListener),
		eventHooks:     make(map[uint][]*WindowEventListener),
	}
	impl := newWindowImpl(w)
	if impl == nil {
		t.Fatal("newWindowImpl returned nil")
	}
	w.implLock.Lock()
	w.impl = impl
	w.implLock.Unlock()
	if w.windowImpl() != impl {
		t.Fatal("windowImpl did not return published impl")
	}
	// Verify Run()'s lock ordering directly: acquiring runLock while calling
	// newWindowImpl (which calls RegisterHook -> windowImpl -> implLock.RLock)
	// must complete without self-deadlock.
	w2 := &WebviewWindow{
		eventListeners: make(map[uint][]*WindowEventListener),
		eventHooks:     make(map[uint][]*WindowEventListener),
	}
	w2.runLock.Lock()
	impl2 := newWindowImpl(w2)
	w2.implLock.Lock()
	w2.impl = impl2
	w2.implLock.Unlock()
	w2.runLock.Unlock()
	if len(w2.eventHooks) == 0 {
		t.Fatal("macOS newWindowImpl did not register its navigation hook")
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
