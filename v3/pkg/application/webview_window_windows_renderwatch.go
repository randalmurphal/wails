//go:build windows && !server

package application

import (
	"fmt"
	"time"

	"github.com/wailsapp/wails/v3/internal/webview2/pkg/edge"
	"github.com/wailsapp/wails/v3/pkg/w32"
)

// Renderer-hang detection and recovery — the Windows host side. Every
// decision this file makes is delegated to renderRecoveryState in
// renderwatch_state.go, which is untagged and unit-tested; what lives here is
// the side effects: timers, COM calls, window queries and logging.
//
// Two signals feed one recovery state machine:
//
//  1. WebView2's ProcessFailed notification with kind
//     RENDER_PROCESS_UNRESPONSIVE (see processFailed).
//  2. A host-owned liveness watchdog that pings the renderer main thread on
//     a fixed cadence (this file).
//
// The notification alone is not a usable trigger. Chromium's hang monitor is
// input-driven: components/input/render_input_router.cc starts its timer when
// an input event is dispatched and left unacknowledged, keeps it running only
// while in_flight_event_count_ > 0, and stops it outright while the widget is
// hidden. A renderer that wedges while the user is not touching the window
// therefore raises exactly one notification — the one event that happened to
// be in flight — and never another; a window nobody is touching raises none
// at all. Documentation implying a fixed ~15s re-raise cadence does not match
// that implementation, and the 2026-08-03 incident is the evidence: an
// eight-minute freeze produced a single RENDER_PROCESS_UNRESPONSIVE. Electron,
// CEF and Microsoft's own samples all treat the event as a one-shot trigger
// for a host-owned clock, which is what this file implements.
//
// All state here is main-thread only. WebView2 raises its callbacks on the
// message loop, and the ping and probe timer callbacks hop back onto it with
// InvokeAsync before touching anything. The recovery deadline acts on its own
// goroutine, through the termination state only.

// startRenderWatchdog brings the liveness watchdog up. Idempotent: the
// window creates the watchdog once, and it outlives controller rebuilds
// (it always pings whichever controller w.chromium currently holds).
func (w *windowsWebviewWindow) startRenderWatchdog() {
	if !w.renderRecovery.start(time.Now()) {
		return
	}
	w.armRenderPingTimer(renderPingInterval)
	globalApplication.debug("webview2: render watchdog started",
		"window", w.parent.id,
		"interval", renderPingInterval.String(),
		"hangAfter", renderPingHangDeadline.String())
}

// stopRenderWatchdog tears the watchdog down and abandons any recovery
// episode in flight. Terminal — called when the window is being destroyed,
// so that neither a ping tick nor a navigate deadline can fire into a dead
// window. Idempotent.
func (w *windowsWebviewWindow) stopRenderWatchdog() {
	if !w.renderRecovery.running {
		// Never started: still release the browser handle taken at setup.
		w.renderRecovery.termination.replaced()
		return
	}
	w.endRenderRecovery("watchdog stopped")
	w.renderRecovery.stop()
	w.reportRenderStall()
	globalApplication.debug("webview2: render watchdog stopped", "window", w.parent.id)
}

// setWebviewSuspended records whether the WebView2 is suspended. Pinging a
// suspended webview would wake it every interval and undo the memory trim
// suspending it bought, so the watchdog stands down until it is resumed.
//
// Un-suspending re-arms the tick at the short interval here rather than at
// each call site: both the ordinary restore path and the declined-TrySuspend
// path have to stand the watchdog back up promptly, and a call site that
// forgot would leave the window unwatched for up to
// renderStandDownPingInterval.
func (w *windowsWebviewWindow) setWebviewSuspended(suspended bool) {
	r := &w.renderRecovery
	if r.suspended == suspended {
		return
	}
	r.suspended = suspended
	if !suspended {
		w.restartRenderPingTimer()
	}
}

// renderNavigationCommitted tells the watchdog that a navigation reached the
// renderer. That both proves the renderer runs script (closing any recovery
// episode) and invalidates every ping issued against the document being
// replaced, which nothing will answer now. It is also what ends the
// first-navigation stand-down, so the tick is re-armed at the short interval.
func (w *windowsWebviewWindow) renderNavigationCommitted() {
	w.endRenderRecovery("navigation completed")
	w.holdRenderBrowserProcess()
	if w.renderRecovery.navigationCommitted(time.Now()) {
		// The rebuilt controller has content: take the indicator down.
		globalApplication.info("webview2: controller rebuild completed", "window", w.parent.id)
		w.repaintRenderRecoveryIndicator()
	}
	w.restartRenderPingTimer()
}

// renderControllerReplaced tells the watchdog that w.chromium now points at a
// different controller, closing any recovery episode still open in the same
// step — the rebuild IS the terminal action of an episode, and a caller that
// did those two in the wrong order would leave a navigate deadline armed
// against a controller that no longer exists.
func (w *windowsWebviewWindow) renderControllerReplaced(reason string) {
	w.endRenderRecovery(reason)
	w.renderRecovery.controllerReplaced(time.Now())
	w.restartRenderPingTimer()
}

// armRenderPingTimer schedules the next watchdog tick. The timer runs for as
// long as the watchdog is up, whether or not it is currently pinging: it is
// also what notices that a stand-down condition has cleared.
func (w *windowsWebviewWindow) armRenderPingTimer(after time.Duration) {
	r := &w.renderRecovery
	if !r.running {
		// The watchdog was stopped while the tick that re-arms it was on the
		// stack — rebuildWebView pumps a nested message loop, so the window
		// really can be torn down underneath a tick.
		return
	}
	// Stopping first makes a double-arm structurally harmless: whichever path
	// armed the timer previously, only one is left pending.
	r.stopPingTimer()
	cycle := r.pingCycle
	r.pingTimer = time.AfterFunc(after, func() {
		InvokeAsync(func() { w.renderPingTick(cycle) })
	})
}

// restartRenderPingTimer drops the pending tick and schedules a fresh one at
// the short interval. Called from the main thread by the events that end a
// stand-down — resume, navigation commit, controller replacement — so that
// stand-up latency is renderPingInterval and not renderStandDownPingInterval.
func (w *windowsWebviewWindow) restartRenderPingTimer() {
	if !w.renderRecovery.running {
		return
	}
	w.renderRecovery.restart()
	w.armRenderPingTimer(renderPingInterval)
}

// renderStandDownInputs gathers the window-derived facts the stand-down
// decision needs. isMinimised/isVisible are only consulted in the suspended
// case, and only once there is an HWND to ask about.
func (w *windowsWebviewWindow) renderStandDownInputs() renderStandDownInputs {
	in := renderStandDownInputs{
		hasHandle:       w.hwnd != 0,
		controllerReady: w.chromium != nil && w.chromium.IsReady(),
		recoveryPending: w.webviewRecoveryPending,
	}
	if in.hasHandle && w.renderRecovery.suspended {
		in.visibleWhileSuspended = !w.isMinimised() && w.isVisible()
	}
	return in
}

// windowStyleHex renders the window's current GWL_STYLE for the watchdog's
// stand-down and arm log lines. Purely diagnostic — no watchdog decision
// reads it — but WS_MINIMIZE/WS_VISIBLE flipping under a wedged renderer is
// exactly the kind of thing a post-incident reader of launcher.log needs to
// be able to see.
func (w *windowsWebviewWindow) windowStyleHex() string {
	if w.hwnd == 0 {
		return "none"
	}
	return fmt.Sprintf("0x%08x", uint32(w32.GetWindowLong(w.hwnd, w32.GWL_STYLE)))
}

// renderHangSnapshot is the hang breadcrumb's view of the watchdog and the
// host window at the moment the hang is declared. Main thread only. It makes
// no WebView2 call: the browser process may be the party that stopped
// answering, and a call that waits on it would hang the UI thread inside the
// hang handler.
func (w *windowsWebviewWindow) renderHangSnapshot() *renderHangState {
	state := w.renderRecovery.snapshot(time.Now())
	state.Attempts = w.webviewRecoveryAttempts
	state.WindowStyle = "none"
	if w.hwnd != 0 {
		style := uint32(w32.GetWindowLong(w.hwnd, w32.GWL_STYLE))
		state.WindowStyle = fmt.Sprintf("0x%08x", style)
		state.Minimized = style&w32.WS_MINIMIZE != 0
		state.Maximized = style&w32.WS_MAXIMIZE != 0
		state.Visible = style&w32.WS_VISIBLE != 0
		state.Focused = w.isFocused()
	}
	return &state
}

// renderPingTick is one watchdog tick, on the main thread. It re-evaluates
// the stand-down conditions, checks the hang deadline, and dispatches the
// next ping.
func (w *windowsWebviewWindow) renderPingTick(cycle uint64) {
	r := &w.renderRecovery
	if !r.acceptTick(cycle) {
		// The run this tick belongs to was stopped or restarted while the
		// tick was in flight to the main thread.
		return
	}
	// Keep the cadence going no matter which branch below runs: while stood
	// down this timer is the only thing that will notice the condition
	// clearing. The interval is read after the branches, so a tick that
	// stands down slows the cadence and one that stands up restores it.
	defer func() { w.armRenderPingTimer(r.pingTickInterval()) }()
	defer w.reportRenderStall()

	outcome := r.tick(w.renderStandDownInputs(), time.Now())
	if outcome.stoodUpFrom != "" {
		globalApplication.debug("webview2: render watchdog armed",
			"window", w.parent.id, "after", outcome.stoodUpFrom, "windowStyle", w.windowStyleHex())
	}
	switch outcome.action {
	case renderTickStoodDown:
		if !outcome.standDownChanged {
			return
		}
		if outcome.standDownReason == renderStandDownSuspendedVisible {
			globalApplication.warning(
				"webview2: render watchdog standing down for window %v: %s",
				w.parent.id, outcome.standDownReason)
		} else {
			globalApplication.debug("webview2: render watchdog standing down",
				"window", w.parent.id, "reason", outcome.standDownReason,
				"windowStyle", w.windowStyleHex())
		}
	case renderTickRecover:
		w.beginRenderRecovery(w.chromium, fmt.Sprintf(
			"WebView2 ran no script for %s (%d consecutive liveness pings unanswered)",
			outcome.silent.Round(time.Second), outcome.missed))
	case renderTickPing:
		if !outcome.stallSince.IsZero() {
			w.captureRenderStall(outcome.stallSince, outcome.stallMissed)
		}
		w.sendRenderPing()
	}
}

// sendRenderPing dispatches one liveness ping using constant renderPingScript
// so V8 reuses its compile cache instead of compiling a unique script string
// every ping interval. Correlation is handled by the per-call closure's
// captured serial.
func (w *windowsWebviewWindow) sendRenderPing() {
	if w.chromium == nil {
		return
	}
	r := &w.renderRecovery
	serial := r.nextPingSerial()
	err := w.chromium.EvalWithCompletion(renderPingScript,
		func(errorCode uintptr, result string) {
			w.renderPongReceived(serial, errorCode, result)
		})
	if err != nil {
		// No completion can arrive for a request that was never dispatched,
		// so this ping must not count against the hang deadline. Transient
		// refusals are expected (the controller reconfiguring during a DPI or
		// visibility transition); the next tick retries.
		globalApplication.debug("webview2: render liveness ping not dispatched",
			"window", w.parent.id, "serial", serial, "error", err.Error())
		return
	}
	r.pingDispatched(serial, time.Now())
}

// renderPongReceived handles the ExecuteScript completion for the ping that
// carried sent. WebView2 raises it on the message loop, so this runs on the
// main thread like the rest of the watchdog.
func (w *windowsWebviewWindow) renderPongReceived(sent uint64, errorCode uintptr, result string) {
	r := &w.renderRecovery
	defer w.reportRenderStall()
	if errorCode != 0 {
		// The request was completed without the renderer evaluating it - the
		// usual cause is the document being replaced while the ping was in
		// flight. That is not evidence of liveness, but it is not evidence of
		// a hang either.
		globalApplication.debug("webview2: render liveness ping failed",
			"window", w.parent.id, "serial", sent, "hresult", fmt.Sprintf("0x%x", errorCode))
		w.renderNonPongReceived(sent)
		return
	}
	if !isRenderPongResult(result) {
		// WebView2 completes still-pending ExecuteScript requests with S_OK
		// and a JSON "null" when their target goes away - every outstanding
		// ping is answered that way the moment the controller is closed or
		// the document is replaced. The renderer did not evaluate anything,
		// so this is not a pong.
		globalApplication.debug("webview2: render liveness ping discarded by the browser",
			"window", w.parent.id, "serial", sent, "result", result)
		w.renderNonPongReceived(sent)
		return
	}
	if r.recordPong(sent, time.Now()) && r.active {
		// Proof of life during an episode cancels its pending termination.
		w.endRenderRecovery("renderer answered a liveness ping")
		w.restartRenderPingTimer()
	}
}

// renderNonPongReceived applies a completion for the ping carrying sent that
// carried no serial back. The state change is deliberately not a full deadline
// reset (see nonPongReceived); a sustained run of them is the one thing that
// silently suppresses detection, so it is warned about — once per run, on the
// tick the streak first gets long enough to mean something, like every other
// transition the watchdog logs.
func (w *windowsWebviewWindow) renderNonPongReceived(sent uint64) {
	streak, counted := w.renderRecovery.nonPongReceived(sent, time.Now())
	if !counted || streak != renderNonPongWarnStreak {
		return
	}
	globalApplication.warning(
		"webview2: %d consecutive render liveness pings answered without the renderer evaluating them "+
			"for window %v; the document is not running script and hang detection is suppressed",
		streak, w.parent.id)
}

// beginRenderRecovery opens a renderer-recovery episode. It is the single
// entry point for both hang signals — the RENDER_PROCESS_UNRESPONSIVE
// notification and the liveness watchdog — so that they can never run two
// overlapping recoveries.
//
// The episode re-navigates to the last host-requested URL and gives it
// renderRecoveryNavigateDeadline to commit. A renderer whose main thread
// still pumps IPC recovers there: the navigation commits, navigationCompleted
// closes the episode, and the page's state is the only thing lost. Otherwise
// the deadline terminates the WebView2 browser process (renderwatch_terminate.go)
// and the controller is rebuilt on a fresh one; every window sharing that
// user data folder reloads.
//
// Main thread only.
func (w *windowsWebviewWindow) beginRenderRecovery(origin *edge.Chromium, reason string) {
	if w.isWindowTearingDown() || w.webviewRecoveryPending {
		return
	}
	if origin != nil && w.chromium != origin {
		globalApplication.debug("webview2: render recovery ignored for replaced controller",
			"window", w.parent.id, "signal", reason)
		return
	}
	r := &w.renderRecovery
	if !r.running {
		globalApplication.debug("webview2: render recovery ignored; watchdog not running",
			"window", w.parent.id, "signal", reason)
		return
	}
	if r.active {
		globalApplication.debug("webview2: render recovery already in progress",
			"window", w.parent.id, "episode", r.episode, "signal", reason)
		return
	}
	if standDown := r.termination.standDownReasonAt(time.Now()); standDown != "" {
		// Checked before the attempt is charged; beginEpisode refuses too.
		globalApplication.debug("webview2: render recovery refused during a termination stand-down",
			"window", w.parent.id, "standDown", standDown, "signal", reason)
		return
	}
	if !w.beginWebviewRecovery() {
		globalApplication.error(
			"webview2: render recovery budget exhausted (%d consecutive attempts without recovery) for window %v: %s",
			maxWebviewRecoveryAttempts, w.parent.id, reason)
		return
	}
	episode, opened := r.beginEpisode(time.Now())
	if !opened {
		return
	}
	w.reportRenderStall()
	globalApplication.error("webview2: render recovery episode %d started for window %v (attempt %d of %d): %s",
		episode, w.parent.id, w.webviewRecoveryAttempts, maxWebviewRecoveryAttempts, reason)

	// The deadline is armed before anything else here can block, and it
	// terminates the browser from the timer's own goroutine: it needs neither
	// this thread nor any WebView2 call.
	generation := r.termination.arm(episode)
	r.navigateTimer = time.AfterFunc(renderRecoveryNavigateDeadline, func() {
		result := r.termination.expire(generation, episode, time.Now())
		if result.outcome == renderTerminationStale {
			return
		}
		globalApplication.info("webview2: render recovery deadline passed",
			"window", w.parent.id, "episode", episode, "outcome", result.outcome.String(),
			"browserPid", result.pid, "error", renderErrorCode(result.err))
		InvokeAsync(func() { w.renderTerminationFinished(result) })
	})

	// Capture forensics while the stuck processes are still alive and
	// dumpable; the dumps run on a goroutine.
	w.captureRenderHang(episode, reason)
	if !r.termination.armed(episode) {
		// The capture's synchronous process enumeration outlasted the
		// deadline: re-navigating now would only call into the stalled
		// controller after its browser was terminated.
		globalApplication.info("webview2: render recovery deadline passed during capture; not re-navigating",
			"window", w.parent.id, "episode", episode)
		return
	}

	url := w.lastNavigatedURL
	if w.chromium == nil || !w.chromium.IsReady() || url == "" {
		globalApplication.error(
			"webview2: render recovery episode %d for window %v cannot re-navigate (no ready controller or no recorded URL); waiting for the deadline",
			episode, w.parent.id)
		return
	}
	navController := w.chromium
	r.expectRecoveryNavigation()
	navErr := navController.NavigateWithError(url)
	globalApplication.info("webview2: render recovery re-navigation requested",
		"window", w.parent.id,
		"episode", episode,
		"result", renderErrorCode(navErr),
		"deadline", renderRecoveryNavigateDeadline.String())
	w.setWebviewSuspended(false)
	r.recoveryProbeTimer = time.AfterFunc(renderRecoveryProbeDelay, func() {
		InvokeAsync(func() { w.sendRenderRecoveryProbe(episode, navController) })
	})
}

// sendRenderRecoveryProbe checks whether a slow-loading recovery navigation has
// already committed a live document running script before the full navigate
// deadline expires, avoiding unnecessary controller rebuilds when subresources
// delay NavigationCompleted.
func (w *windowsWebviewWindow) sendRenderRecoveryProbe(episode uint64, origin *edge.Chromium) {
	if w.isWindowTearingDown() || w.webviewRecoveryPending {
		return
	}
	r := &w.renderRecovery
	// navID is the navigation this probe would prove, captured now so a late
	// reply from a superseded navigation cannot validate a newer document.
	navID := r.recoveryNavID
	dispatch := "skipped: controller replaced or not ready"
	if origin != nil && w.chromium == origin && w.chromium.IsReady() {
		dispatch = "skipped: episode closed, or its navigation not started or failed"
		if r.acceptRecoveryProbe(episode) {
			err := origin.EvalWithCompletion(renderRecoveryProbeScript, func(errorCode uintptr, result string) {
				current := !w.isWindowTearingDown() && w.chromium == origin
				accepted := current && w.renderRecovery.recordRecoveryProbeResult(episode, navID, errorCode, result)
				globalApplication.info("webview2: render recovery probe completed",
					"window", w.parent.id, "episode", episode, "navigationId", navID,
					"hresult", fmt.Sprintf("0x%08x", uint32(errorCode)),
					"pong", isRenderPongResult(result),
					"controllerCurrent", current,
					"accepted", accepted)
				if accepted {
					w.renderNavigationCommitted()
					w.resetWebviewRecoveryBudget()
				}
			})
			dispatch = renderErrorCode(err)
		}
	}
	globalApplication.info("webview2: render recovery probe dispatch",
		"window", w.parent.id, "episode", episode, "dispatch", dispatch,
		"navigationId", navID, "navigationStarted", navID != 0,
		"navigationFailed", r.recoveryNavFailed)
}

// endRenderRecovery closes the current episode, cancelling its navigate
// deadline. Called when a navigation commits (proof of a responsive
// renderer), when the controller is rebuilt (the escalation has happened),
// and when the window goes away. A no-op when no episode is open, so callers
// on the ordinary path do not need to check.
//
// Main thread only.
func (w *windowsWebviewWindow) endRenderRecovery(reason string) {
	if !w.renderRecovery.endEpisode(time.Now()) {
		return
	}
	globalApplication.info("webview2: render recovery episode closed",
		"window", w.parent.id, "episode", w.renderRecovery.episode, "reason", reason)
	// The disposition half of the forensic record: reason is what actually
	// happened to the episode (re-navigation committed, controller rebuilt,
	// window torn down), which is the one thing a dump on its own cannot say.
	w.recordRenderEpisodeClosed(w.renderRecovery.episode, reason)
}

// renderTerminationFinished applies a deadline's outcome on the main thread.
// A dead browser process is rebuilt through the one claim for its
// controller. Anything else changes nothing on screen: the episode closes,
// the page is left as it is, and the watchdog stays stood down (see
// renderBrowserTermination.standDownReasonAt).
func (w *windowsWebviewWindow) renderTerminationFinished(result renderTerminationResult) {
	r := &w.renderRecovery
	navigationStarted := r.episodeNavigated(result.episode)
	globalApplication.info("webview2: render recovery re-navigation did not recover the page",
		"window", w.parent.id, "episode", result.episode, "navigationStarted", navigationStarted,
		"outcome", result.outcome.String(), "browserPid", result.pid, "error", renderErrorCode(result.err))
	w.recordRenderDeadline(result, navigationStarted)
	if result.outcome == renderTerminationDead {
		w.claimRenderRebuild(result.generation)
		return
	}
	if r.active && r.episode == result.episode {
		w.endRenderRecovery("deadline passed; " + result.outcome.String())
	}
}

// renderWatchdogRebuildReason is the rebuild reason after the watchdog
// terminated the browser process.
const renderWatchdogRebuildReason = "browser process terminated by the render watchdog"

// claimRenderRebuild rebuilds the controller whose browser process the
// watchdog terminated, once: the browser-exited event and the deadline's own
// observation both call it, and only the first claim acts. The episode's
// attempt charge pays for this rebuild, so it charges nothing again.
func (w *windowsWebviewWindow) claimRenderRebuild(generation uint64) {
	if !w.renderRecovery.termination.claim(generation) {
		return
	}
	w.endRenderRecovery(renderWatchdogRebuildReason)
	if w.webviewRecoveryPending {
		// A queued recovery will replace the controller; make it a rebuild.
		w.webviewRecoveryPendingAction = webviewRecoveryRebuild
		return
	}
	w.webviewRecoveryPending = true
	w.webviewRecoveryPendingAction = webviewRecoveryRebuild
	go InvokeAsync(func() {
		defer func() {
			w.webviewRecoveryPending = false
			w.webviewRecoveryPendingAction = webviewRecoveryNone
		}()
		if w.isWindowTearingDown() || w.renderRecovery.termination.current() != generation {
			return
		}
		w.rebuildWebViewWithReason(renderWatchdogRebuildReason)
	})
}

// holdRenderBrowserProcess opens a handle to the browser process of a
// controller that has just shown it is healthy, for the deadline to
// terminate. The handle lives until the controller is replaced.
func (w *windowsWebviewWindow) holdRenderBrowserProcess() {
	r := &w.renderRecovery
	if w.chromium == nil || r.termination.holds() {
		return
	}
	pid, err := w.chromium.BrowserProcessID()
	if err == nil {
		var p renderBrowserProcess
		if p, err = openRenderBrowserProcess(pid); err == nil {
			r.termination.hold(p)
			return
		}
	}
	globalApplication.warning("webview2: no handle to window %v's browser process %d; a hang could not be ended by terminating it: %s",
		w.parent.id, pid, renderErrorCode(err))
}

// The "rebuilding" indicator.
//
// A controller rebuild closes the old controller and blocks for as long as
// the new one takes to create — ~22s in the incident, during which the window
// showed nothing but its background colour and the user, reasonably,
// concluded the app was dead and closed it. The child WebView2 HWND is gone
// by then, so the host window's own WM_PAINT is visible and is all it takes
// to say "still alive, wait".

const renderRecoveryIndicatorText = "Renderer stopped responding — rebuilding the view…"

// repaintRenderRecoveryIndicator asks for a repaint when the indicator flag
// has just flipped, in either direction.
func (w *windowsWebviewWindow) repaintRenderRecoveryIndicator() {
	if w.hwnd == 0 {
		return
	}
	w32.InvalidateRect(w.hwnd, nil, true)
}

// paintRenderRecoveryIndicator services WM_PAINT while a rebuild is in
// flight, and reports whether it did — the caller falls through to the
// default handling when it did not.
func (w *windowsWebviewWindow) paintRenderRecoveryIndicator() bool {
	if !w.renderRecovery.rebuildInFlight || w.hwnd == 0 {
		return false
	}
	var ps w32.PAINTSTRUCT
	hdc := w32.BeginPaint(w.hwnd, &ps)
	if hdc == 0 {
		return false
	}
	defer w32.EndPaint(w.hwnd, &ps)

	// GetClientRect returns nil for a window in a transient state, and
	// FillRect/DrawText on a nil rect crash. The paint is still consumed:
	// BeginPaint has already validated the region.
	rc := w32.GetClientRect(w.hwnd)
	if rc == nil {
		return true
	}
	col := w.parent.options.BackgroundColour
	background := w32.COLORREF(uint32(col.Red) | uint32(col.Green)<<8 | uint32(col.Blue)<<16)
	brush := w32.CreateSolidBrush(background)
	w32.FillRect(hdc, rc, brush)
	w32.DeleteObject(w32.HGDIOBJ(brush))

	previousFont := w32.SelectObject(hdc, w32.GetStockObject(w32.DEFAULT_GUI_FONT))
	defer w32.SelectObject(hdc, previousFont)
	w32.SetBkMode(hdc, w32.TRANSPARENT)
	w32.SetTextColor(hdc, indicatorTextColour(col))
	text := w32.MustStringToUTF16(renderRecoveryIndicatorText)
	drawn := w32.DrawText(hdc, text, -1, rc, w32.DT_CENTER|w32.DT_VCENTER|w32.DT_SINGLELINE|w32.DT_NOPREFIX)
	if w.renderRecovery.indicatorPaintedNow() {
		// What was attempted, not what is on screen: DrawText returns the
		// text height, or 0 when it failed.
		globalApplication.info("webview2: rebuild indicator paint attempted",
			"window", w.parent.id, "drawTextResult", drawn)
	}
	return true
}

// indicatorTextColour picks black or white against the window's own
// background colour, which is the only theming available here — the app's
// stylesheet lives in the renderer that just died. Rec. 601 luma, the same
// rule the Windows shell uses for accent-coloured text.
func indicatorTextColour(background RGBA) w32.COLORREF {
	luma := (299*uint32(background.Red) + 587*uint32(background.Green) + 114*uint32(background.Blue)) / 1000
	if luma < 128 {
		return w32.COLORREF(0x00FFFFFF)
	}
	return w32.COLORREF(0)
}
