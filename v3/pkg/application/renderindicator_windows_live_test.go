//go:build windows && !server && webview2_recovery_test

package application

import (
	"os"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"github.com/wailsapp/wails/v3/pkg/w32"
)

// indicatorPaintProc routes the live test window's WM_PAINT to the product's
// paint path. The fixture window is a plain STATIC window, whose own window
// procedure never reaches windowsWebviewWindow.WndProc. One callback for the
// process: windows.NewCallback slots are never freed.
var (
	indicatorPaintProc     = windows.NewCallback(indicatorPaintWndProc)
	indicatorPaintWindow   atomic.Pointer[windowsWebviewWindow]
	indicatorPaintOriginal uintptr
	indicatorPaints        atomic.Int32 // WM_PAINT received
	indicatorPaintsInBuild atomic.Int32 // WM_PAINT received while a rebuild was in flight
	indicatorPaintsDrawn   atomic.Int32 // WM_PAINT the indicator painted
)

func indicatorPaintWndProc(hwnd, msg, wparam, lparam uintptr) uintptr {
	if w := indicatorPaintWindow.Load(); w != nil && msg == w32.WM_PAINT {
		indicatorPaints.Add(1)
		if w.renderRecovery.rebuildInFlight {
			indicatorPaintsInBuild.Add(1)
		}
		if w.paintRenderRecoveryIndicator() {
			indicatorPaintsDrawn.Add(1)
			return 0
		}
	}
	return w32.CallWindowProc(indicatorPaintOriginal, w32.HWND(hwnd), uint32(msg), wparam, lparam)
}

const logIndicatorPaint = "webview2: rebuild indicator paint attempted"

// TestLiveRebuildIndicatorPaint shows the window, drives one watchdog rebuild
// (a stalled browser that the deadline terminates), and checks that the
// rebuilding indicator is painted while the controller is rebuilt. It shows a
// window, so it runs only on CI.
func TestLiveRebuildIndicatorPaint(t *testing.T) {
	if os.Getenv("GITHUB_ACTIONS") != "true" {
		t.Skip("this test shows a window; it runs only where GITHUB_ACTIONS=true, never on a developer's desktop")
	}
	c := startLiveRecoveryCase(t, "", liveOptions{})
	w := c.l.w

	indicatorPaints.Store(0)
	indicatorPaintsInBuild.Store(0)
	indicatorPaintsDrawn.Store(0)
	indicatorPaintWindow.Store(w)
	indicatorPaintOriginal = w32.SetWindowLongPtr(w.hwnd, w32.GWLP_WNDPROC, indicatorPaintProc)
	t.Cleanup(func() {
		w32.SetWindowLongPtr(w.hwnd, w32.GWLP_WNDPROC, indicatorPaintOriginal)
		indicatorPaintWindow.Store(nil)
	})

	w32.SetWindowPos(w.hwnd, 0, 0, 0, 640, 480, w32.SWP_NOZORDER|w32.SWP_NOACTIVATE)
	w32.ShowWindow(w.hwnd, w32.SW_SHOWNOACTIVATE)
	w32.UpdateWindow(w.hwnd)
	if !c.l.main.pumpUntil(5*time.Second, func() bool { return indicatorPaints.Load() > 0 }) {
		t.Fatalf("NO_WM_PAINT: the shown window received no WM_PAINT within 5s (visible=%v); "+
			"this runner's session does not paint windows, so the indicator cannot be exercised here",
			w32.IsWindowVisible(w.hwnd))
	}
	t.Logf("SHOWN: %d WM_PAINT before the stall, none painted by the indicator (%d)", indicatorPaints.Load(), indicatorPaintsDrawn.Load())

	old := w.chromium
	pid := c.stallBrowser(t, false)
	c.awaitRecovery(t, old, pid, nil)

	// Logging is asynchronous; give the lines a moment to land.
	var attempts, paints, done []liveLogLine
	c.l.main.pumpUntil(5*time.Second, func() bool {
		attempts = c.l.logs.lines(logAttemptFinished)
		paints = c.l.logs.lines(logIndicatorPaint)
		done = c.l.logs.lines(logRebuildDone)
		return len(attempts) > 0 && len(done) > 0 && len(paints) > 0
	})
	t.Logf("WM_PAINT: %d in total, %d while the rebuild was in flight, %d painted by the indicator; "+
		"%d attempt(s), %d paint-attempted line(s), %d completion line(s)",
		indicatorPaints.Load(), indicatorPaintsInBuild.Load(), indicatorPaintsDrawn.Load(), len(attempts), len(paints), len(done))
	if len(attempts) == 0 || len(done) == 0 {
		t.Fatalf("the rebuild did not log its attempt (%d) and completion (%d)", len(attempts), len(done))
	}
	for _, line := range paints {
		t.Logf("PAINT_ATTEMPTED at %s %v", line.at.Format("15:04:05.000"), line.attrs)
	}
	for _, line := range attempts {
		t.Logf("ATTEMPT_FINISHED at %s %v", line.at.Format("15:04:05.000"), line.attrs)
	}

	switch {
	case indicatorPaintsInBuild.Load() == 0:
		t.Fatal("NO_WM_PAINT_DURING_REBUILD: the window got no WM_PAINT while the controller was rebuilt, " +
			"so the indicator was never asked to paint")
	case len(paints) == 0:
		t.Fatalf("PAINT_NOT_ATTEMPTED: %d WM_PAINT arrived during the rebuild and the indicator path logged no paint",
			indicatorPaintsInBuild.Load())
	case len(paints) > len(attempts):
		t.Errorf("%d paint-attempted lines for %d rebuild attempt(s), want at most one per attempt", len(paints), len(attempts))
	}
	for _, line := range paints {
		if line.attrs["drawTextResult"] == "0" {
			t.Errorf("DrawText failed for the indicator text: %v", line.attrs)
		}
	}
	// The flag is carried by the attempt line, sampled right after the new
	// controller's setup returns; the setup pumps messages, so a WM_PAINT
	// queued by the repaint after Close is serviced inside it.
	last := attempts[len(attempts)-1]
	if last.attrs["indicatorPainted"] != "true" {
		if paints[0].at.Before(done[0].at) {
			t.Errorf("PAINTED_AFTER_SETUP: the attempt line says indicatorPainted=%s, but the indicator painted at %s, "+
				"after setup returned and before the rebuild completed at %s",
				last.attrs["indicatorPainted"], paints[0].at.Format("15:04:05.000"), done[0].at.Format("15:04:05.000"))
		} else {
			t.Errorf("the attempt line says indicatorPainted=%s: %v", last.attrs["indicatorPainted"], last.attrs)
		}
	}
}
