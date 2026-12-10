package application

import "time"

// Renderer-hang detection state machine.
//
// This file is deliberately untagged and free of every Windows dependency:
// the decision logic below is what actually has to be right, and keeping it
// behind //go:build windows would mean it could only ever be exercised by
// hand on a Windows box against a live WebView2. The Windows host that drives
// it — timers, COM callbacks, window queries, logging — lives in
// webview_window_windows_renderwatch.go, which owns every side effect and
// delegates every decision here.
//
// All state here is main-thread only: WebView2 raises its callbacks on the
// message loop, and every timer callback hops back onto it with InvokeAsync
// before touching anything. Nothing in this file takes a lock, and nothing in
// it may be called from another goroutine. The one exception is the
// termination field, which the deadline timer's goroutine also uses and which
// guards itself (renderwatch_terminate.go).

const (
	// renderRecoveryNavigateDeadline bounds how long the recovery
	// re-navigation gets to commit before the browser process is terminated. The
	// re-navigation only ever targets lastNavigatedURL — for a packaged app
	// a local asset-server URL that commits in well under a second on a
	// healthy renderer — so overrunning this means the renderer main thread
	// never picked the navigation up at all.
	renderRecoveryNavigateDeadline = 5 * time.Second

	// renderRecoveryProbeDelay is how long a recovery re-navigation waits
	// before dispatching a single liveness probe. If the new document has
	// committed and is running script while slow subresources delay
	// NavigationCompleted past renderRecoveryNavigateDeadline, the probe
	// proves document liveness and avoids rebuilding a healthy controller.
	renderRecoveryProbeDelay = renderRecoveryNavigateDeadline / 2

	// renderRecoveryProbeScript checks that the renderer main thread executes
	// script on a real document (not WebView2's built-in chrome-error page).
	renderRecoveryProbeScript = "location.protocol!=='chrome-error:'?1:0"

	// renderPingInterval is the liveness-ping cadence while the watchdog is
	// up, and also the rate at which it re-evaluates whether it should be
	// pinging at all.
	renderPingInterval = 5 * time.Second

	// renderStandDownPingInterval is the cadence while the watchdog is stood
	// down. A stood-down tick sends nothing; its only job is to notice that
	// the stand-down condition has cleared. A minimised, suspended window can
	// sit in that state for hours, and 5s ticks there would be 720 pointless
	// main-thread wakeups an hour on a window that is deliberately idle. The
	// events that end a stand-down and matter for detection latency —
	// resume, navigation commit, controller replacement — all re-arm at
	// renderPingInterval directly, so the slow cadence never delays stand-up
	// on any path a user can feel.
	renderStandDownPingInterval = 30 * time.Second

	// renderPingHangMisses and renderPingHangDeadline both have to be
	// exceeded before the renderer is declared hung, and they are not two
	// statements of the same rule.
	//
	// The miss bound is the one that decides: at renderPingInterval = 5s the
	// third consecutive unanswered ping lands ~20s after the last pong, which
	// is already past the 15s deadline, so in normal operation the miss count
	// is what fires. It is the right primary test because it counts actual
	// dispatched-and-unanswered requests, which is the thing being measured.
	//
	// The deadline is a wall-clock floor underneath it. It exists for two
	// cases the miss count alone gets wrong. First, shortening
	// renderPingInterval (or a burst of catch-up ticks) would otherwise let
	// three misses accumulate in a fraction of the time and turn a merely
	// busy main thread — a long GC, a heavy layout, a few seconds of
	// synchronous work — into a rebuild, which destroys all in-page state.
	// Second, machine sleep/resume makes the pending timer fire once, very
	// late: wall time has jumped but the renderer has had no chance to run,
	// so silence is huge while the miss count is 1. Requiring both means
	// neither case can trigger recovery on its own.
	renderPingHangMisses   = 3
	renderPingHangDeadline = 15 * time.Second

	// renderFirstNavigationStandDownBudget bounds the cold-start blind spot.
	// The watchdog stands down until the first navigation commits (see
	// renderStandDownFirstNavigation), which is correct for a slow boot and
	// catastrophic for a renderer that wedges before its boot navigation
	// commits: nothing else would ever end the stand-down and the window
	// would stay frozen forever. After this budget the stand-down is no
	// longer honoured and the watchdog starts pinging regardless. 60s is 4x
	// the hang deadline and far past any legitimate bundle boot, and because
	// standing up restarts the deadline from scratch, a wedge that begins
	// during boot is declared at roughly 60s + 20s rather than never.
	renderFirstNavigationStandDownBudget = 60 * time.Second

	// renderNonPongWarnStreak is how many consecutive non-pong ExecuteScript
	// completions are tolerated quietly. A handful is ordinary (a reload
	// discards whatever was in flight); a sustained run means every ping is
	// being answered by the browser without the renderer evaluating
	// anything, which the state machine deliberately refuses to escalate on
	// (see nonPongReceived) and which would otherwise be invisible.
	renderNonPongWarnStreak = 6
)

// Stand-down reasons. They are compared by value (the log level for
// renderStandDownSuspendedVisible differs from the rest), so they are
// constants rather than inline strings.
const (
	// renderStandDownStarting is the synthetic reason the watchdog holds
	// between start and its first tick, so that the first tick logs a
	// stand-up transition rather than nothing at all.
	renderStandDownStarting = "watchdog starting"

	renderStandDownRecovering         = "recovery episode in progress"
	renderStandDownNoHandle           = "window has no handle"
	renderStandDownSuspended          = "webview suspended"
	renderStandDownControllerNotReady = "webview controller not ready"
	renderStandDownFirstNavigation    = "first navigation has not completed"

	// renderStandDownSuspendedVisible is the one stand-down reason that
	// indicates a host defect rather than normal operation: the webview was
	// suspended for a minimised window and the window came back without
	// ResumeWebview being called. The window is showing suspended (blank)
	// content and no watchdog can help, so it is logged loudly.
	renderStandDownSuspendedVisible = "webview suspended while the window is visible; ResumeWebview was not called on restore"
)

// renderRecoveryState holds the renderer liveness watchdog's state and the
// state of the recovery episode it (or processFailed) opens. Zero value is
// the not-yet-started state; start brings it up.
type renderRecoveryState struct {
	// running is true between start and stop. stop is terminal — it runs
	// when the window is being destroyed and nothing re-arms afterwards.
	running bool

	// suspended mirrors suspendWebview/resumeWebview. A suspended WebView2
	// deliberately runs no script, so pinging it would both fail and defeat
	// the memory trim it exists for. It is the only stand-down condition
	// tied to the window's lifecycle, and deliberately so — see
	// standDownReasonAt.
	suspended bool

	// firstNavigationDone latches on the first navigation that commits into
	// the CURRENT controller, and is cleared only by controllerReplaced.
	//
	// It deliberately does not reuse windowsWebviewWindow.webviewNavigationCompleted,
	// which looks like the same thing and is not: setURL clears that flag on
	// every navigation, so gating on it would blind the watchdog for the
	// whole of every runtime SetURL, and — because the rebuild path
	// re-navigates through setURL — permanently, if a rebuilt renderer
	// wedged before its boot navigation committed. A controller replacement
	// genuinely is a cold start and genuinely should re-blind; an ordinary
	// re-navigation is not and must not.
	firstNavigationDone bool

	// pingCycle identifies the current run of the ping timer. Every armed
	// timer carries the cycle it was armed in; a callback whose cycle no
	// longer matches belongs to a stopped or restarted run and is dropped.
	pingCycle uint64
	pingTimer *time.Timer

	// pingSerial is the serial of the most recently dispatched ping, and
	// lastPongSerial the highest serial the renderer has answered. Each ping
	// carries its serial as the script body and gets it back as the script
	// result, so pongs correlate exactly — a completion left over from
	// before a stand-down can never be mistaken for proof of current
	// liveness. lastPongAt is when the renderer last proved it runs script.
	pingSerial     uint64
	lastPongSerial uint64
	lastPongAt     time.Time

	// lastPingAt is when the most recent ping was dispatched; zero until the
	// first one. Diagnostic only: it goes into the hang snapshot so that a
	// reader can tell "pings went out and were not answered" from "pings
	// stopped going out".
	lastPingAt time.Time

	// nonPongStreak counts consecutive ExecuteScript completions that were
	// not pongs — a failure HRESULT, or an S_OK whose result is not the
	// serial that was sent. Reset by any real pong and by any full deadline
	// reset. Purely diagnostic: no decision reads it.
	nonPongStreak int

	// standDownReason is the reason the watchdog is currently not pinging,
	// or "" while it is. Transitions — including one stand-down reason
	// replacing another — are logged exactly once.
	//
	// standDownSince is when the CURRENT continuous stand-down began: on the
	// ""-to-non-empty transition, and on the two cold starts (start,
	// controllerReplaced). It is not re-stamped when one stand-down reason
	// replaces another, because the budget it feeds bounds total continuous
	// blindness, not blindness-for-this-particular-reason.
	standDownReason string
	standDownSince  time.Time

	// episode counts recovery episodes; it is the identity a pending
	// navigate deadline is matched against. active is true for the duration
	// of an episode: a second hang signal while one is in flight is
	// informational and must not extend the deadline.
	episode            uint64
	active             bool
	navigateTimer      *time.Timer
	recoveryProbeTimer *time.Timer

	// Recovery navigation correlation: when an episode triggers Navigate(url),
	// awaitingRecoveryNav is true until that navigation commits or the episode
	// closes. recoveryNavID records the NavigationId started after the episode
	// requested re-navigation so an earlier cancelled/unrelated navigation
	// cannot declare recovery complete. recoveryNavFailed records that the
	// tracked navigation completed with IsSuccess=false.
	awaitingRecoveryNav bool
	recoveryNavID       uint64
	recoveryNavFailed   bool

	// closedEpisode and closedEpisodeNavigated keep whether the last closed
	// episode's re-navigation started. The deadline's report can reach the
	// UI thread after the browser-exited event already closed the episode.
	closedEpisode          uint64
	closedEpisodeNavigated bool

	// rebuildInFlight spans a controller rebuild: set when rebuildWebView is
	// entered, cleared by a successful navigation into the replacement
	// controller or when recovery gives up / stops. It drives the host's GDI
	// "rebuilding" indicator while no WebView2 child HWND covers the window.
	rebuildInFlight bool

	// indicatorPainted records whether the "rebuilding" indicator has been
	// painted since the current rebuild attempt started. Diagnostic only.
	indicatorPainted bool

	// termination is what an episode's deadline uses to terminate the
	// browser process. Unlike everything above, it is also used by the
	// deadline timer's goroutine, and guards itself.
	termination renderBrowserTermination

	// stall is the open stall, if any, and the slow-pong window.
	stall renderStallWatch
}

// snapshot fills the watchdog half of the hang snapshot. The host adds the
// window half.
func (r *renderRecoveryState) snapshot(now time.Time) renderHangState {
	state := renderHangState{
		PingSerial:        r.pingSerial,
		LastPongSerial:    r.lastPongSerial,
		LastPongAgeMs:     now.Sub(r.lastPongAt).Milliseconds(),
		LastPingSentAgeMs: -1,
		NonPongStreak:     r.nonPongStreak,
		StandDownReason:   r.standDownReason,
		HostSuspended:     r.suspended,
		RebuildInFlight:   r.rebuildInFlight,
	}
	if !r.lastPingAt.IsZero() {
		state.LastPingSentAgeMs = now.Sub(r.lastPingAt).Milliseconds()
	}
	return state
}

// indicatorPaintedNow records that the rebuilding indicator was painted, and
// reports whether this was the first paint of the current rebuild attempt.
func (r *renderRecoveryState) indicatorPaintedNow() bool {
	if r.indicatorPainted {
		return false
	}
	r.indicatorPainted = true
	return true
}

// start brings the watchdog up. Reports false if it was already running, in
// which case nothing was changed.
func (r *renderRecoveryState) start(now time.Time) bool {
	if r.running {
		return false
	}
	r.running = true
	r.pingCycle++
	r.standDownReason = renderStandDownStarting
	r.standDownSince = now
	r.resetPingDeadline(now)
	return true
}

// stop tears the watchdog down, cancelling the ping timer. Terminal, and
// idempotent; reports false if it was not running. The caller closes any open
// recovery episode first, so that the episode's own teardown is logged.
func (r *renderRecoveryState) stop() bool {
	if !r.running {
		return false
	}
	r.running = false
	// Invalidate every tick already in flight to the main thread: rebuildWebView
	// pumps a nested message loop, so a tick really can be mid-flight while the
	// window is torn down underneath it.
	r.pingCycle++
	r.stopPingTimer()
	// endEpisode nils navigateTimer with active, so a live one here would mean
	// that invariant broke. Stopping unconditionally means a dead window can
	// never be rebuilt by a timer regardless.
	r.stopNavigateTimer()
	r.stopRecoveryProbeTimer()
	r.active = false
	r.awaitingRecoveryNav = false
	r.recoveryNavID = 0
	r.recoveryNavFailed = false
	// The window is going away: its browser process handle with it, and any
	// open stall ends here so its record gets an end.
	r.termination.replaced()
	r.stall.end(renderStallEndedStopped, time.Now())
	// The window is being destroyed: no rebuild is in flight any more.
	r.rebuildInFlight = false
	return true
}

// restart invalidates the in-flight ping tick and reports the cycle the
// caller must arm the replacement timer with. Used where an event has just
// made the watchdog relevant again (resume, navigation commit, controller
// replacement) and waiting out a stood-down tick would be pointless latency.
func (r *renderRecoveryState) restart() uint64 {
	r.pingCycle++
	r.stopPingTimer()
	return r.pingCycle
}

func (r *renderRecoveryState) stopPingTimer() {
	if r.pingTimer != nil {
		r.pingTimer.Stop()
		r.pingTimer = nil
	}
}

func (r *renderRecoveryState) stopNavigateTimer() {
	if r.navigateTimer != nil {
		r.navigateTimer.Stop()
		r.navigateTimer = nil
	}
}

func (r *renderRecoveryState) stopRecoveryProbeTimer() {
	if r.recoveryProbeTimer != nil {
		r.recoveryProbeTimer.Stop()
		r.recoveryProbeTimer = nil
	}
}

// acceptTick reports whether a ping tick armed in cycle still belongs to the
// current run.
func (r *renderRecoveryState) acceptTick(cycle uint64) bool {
	return r.running && r.pingCycle == cycle
}

// acceptNavigateDeadline reports whether a navigate deadline that fired for
// episode should still escalate. The deadline can have been cancelled, or
// superseded by a later episode, while its callback was in flight to the main
// thread.
func (r *renderRecoveryState) acceptNavigateDeadline(episode uint64) bool {
	return r.running && r.active && r.episode == episode
}

// pingTickInterval is how long the next tick should be armed for. See
// renderStandDownPingInterval.
func (r *renderRecoveryState) pingTickInterval() time.Duration {
	if r.standDownReason != "" {
		return renderStandDownPingInterval
	}
	return renderPingInterval
}

// renderStandDownInputs are the window-derived facts the stand-down decision
// needs and the state does not hold. Gathered by the host immediately before
// the decision, never cached.
type renderStandDownInputs struct {
	// hasHandle is w.hwnd != 0.
	hasHandle bool
	// controllerReady is w.chromium != nil && w.chromium.IsReady().
	controllerReady bool
	// recoveryPending is w.webviewRecoveryPending (a serialized process-failure
	// or rebuild operation is currently queued or running).
	recoveryPending bool
	// visibleWhileSuspended is set only when the state is already suspended
	// and the window is neither minimised nor hidden - the host-defect case.
	// Diagnostic only: both suspended branches stand down.
	visibleWhileSuspended bool
}

// standDownReasonAt reports why the watchdog must not ping right now, or ""
// when it should. Conditions are polled each tick rather than tracked through
// window events: the states that matter arrive through several unrelated
// paths, and a watchdog that silently stopped because one of them was missed
// would be worse than no watchdog at all.
//
// Deliberately NOT gated on the window being minimised or hidden, even though
// a hang there is not user-visible and rebuilding is cheapest then. Windows
// flips those bits as a CONSEQUENCE of the hang: under a real WebView2, a
// wedged renderer intermittently leaves the host window reporting WS_MINIMIZE
// with nobody having minimised it (one 90s-wedge run flipped within 7s and
// stayed flipped; the next did not flip at all; an idle control window never
// flipped). A gate the failure itself can trip is a gate that disables
// detection exactly when it is needed. The one state that genuinely makes
// pinging impossible — a suspended webview, which runs no script by design —
// is state this host sets itself, and Windows cannot flip it underneath us.
func (r *renderRecoveryState) standDownReasonAt(in renderStandDownInputs, now time.Time) string {
	switch {
	case r.active || in.recoveryPending:
		return renderStandDownRecovering
	case r.termination.standDownReasonAt(now) != "":
		// A deadline could not terminate the browser, or the termination cap
		// is reached: detecting another hang could only end the same way.
		return r.termination.standDownReasonAt(now)
	case !in.hasHandle:
		return renderStandDownNoHandle
	case r.suspended:
		if in.visibleWhileSuspended {
			return renderStandDownSuspendedVisible
		}
		return renderStandDownSuspended
	case !in.controllerReady:
		return renderStandDownControllerNotReady
	case !r.firstNavigationDone && now.Sub(r.standDownSince) < renderFirstNavigationStandDownBudget:
		// Blind during the very first load of a controller. A cold start
		// legitimately monopolises the renderer main thread while the bundle
		// parses and boots, and an ExecuteScript issued in that window queues
		// behind it — so watching here risks declaring a slow start a hang,
		// and a rebuild would only restart the same slow start, in a loop.
		// Bounded by renderFirstNavigationStandDownBudget so a renderer that
		// wedges before its boot navigation commits is still eventually
		// caught.
		return renderStandDownFirstNavigation
	}
	return ""
}

// renderTickAction is what a watchdog tick decided the host should do.
type renderTickAction int

const (
	// renderTickStoodDown: a stand-down condition holds; send nothing.
	renderTickStoodDown renderTickAction = iota
	// renderTickPing: dispatch the next liveness ping.
	renderTickPing
	// renderTickRecover: the hang predicate fired; open a recovery episode.
	renderTickRecover
)

// renderTickOutcome carries a tick's decision plus everything the host needs
// to log it. Nothing here is state — the state changes have already been
// applied to the receiver by the time tick returns.
type renderTickOutcome struct {
	action renderTickAction

	// standDownReason is the reason in force, set only for
	// renderTickStoodDown. standDownChanged reports whether it differs from
	// the reason the previous tick was holding, so that a stand-down that
	// persists for hours logs once rather than every tick.
	standDownReason  string
	standDownChanged bool

	// stoodUpFrom is the stand-down reason that ended on this tick, or "" if
	// the watchdog was already up. Independent of action: a tick can stand up
	// and immediately declare a hang.
	stoodUpFrom string

	// missed and silent describe the hang, set only for renderTickRecover.
	missed uint64
	silent time.Duration

	// stallSince is set, only for renderTickPing, on the tick that noticed a
	// stall: when its oldest unanswered ping went out. stallMissed is how
	// many pings were unanswered then.
	stallSince  time.Time
	stallMissed uint64
}

// tick runs one watchdog tick: re-evaluate the stand-down conditions, apply
// the resulting transition, and — if the watchdog is up — decide between
// pinging and declaring the renderer hung. The host does the I/O the outcome
// asks for; every decision is here.
func (r *renderRecoveryState) tick(in renderStandDownInputs, now time.Time) renderTickOutcome {
	if reason := r.standDownReasonAt(in, now); reason != "" {
		return renderTickOutcome{
			action:           renderTickStoodDown,
			standDownReason:  reason,
			standDownChanged: r.applyStandDown(reason, now),
		}
	}
	out := renderTickOutcome{stoodUpFrom: r.applyStandUp(now)}
	missed, silent, hung := r.hangDetected(now)
	if hung {
		out.action = renderTickRecover
		out.missed, out.silent = missed, silent
		return out
	}
	out.action = renderTickPing
	if missed >= renderStallMisses {
		since, ok := r.stall.sentAt(r.lastPongSerial + 1)
		if !ok {
			since = r.lastPongAt
		}
		if r.stall.begin(since) {
			out.stallSince, out.stallMissed = since, missed
		}
	}
	return out
}

// applyStandDown records that the watchdog is standing down for reason, and
// reports whether that is a transition worth logging.
//
// Anything dispatched before or during the stand-down is written off here
// rather than at stand-up, so the deadline is always measured from the most
// recent tick that could have been answered.
func (r *renderRecoveryState) applyStandDown(reason string, now time.Time) bool {
	if r.standDownReason == "" {
		r.standDownSince = now
	}
	changed := r.standDownReason != reason
	r.standDownReason = reason
	r.resetPingDeadline(now)
	return changed
}

// applyStandUp clears the stand-down and returns the reason that ended, or ""
// if the watchdog was already up (in which case nothing was changed).
func (r *renderRecoveryState) applyStandUp(now time.Time) string {
	previous := r.standDownReason
	if previous == "" {
		return ""
	}
	r.standDownReason = ""
	r.resetPingDeadline(now)
	return previous
}

// resetPingDeadline discards the outstanding pings and restarts the hang
// deadline from now. Used wherever the renderer is about to get, or has just
// been given, a clean slate — stand-down, stand-up, end of a recovery
// episode, navigation commit, controller replacement — so that a stale
// outstanding ping can never trip the watchdog the moment it comes back.
//
// Note what it does that nonPongReceived deliberately does not: it
// moves lastPongAt forward, which is a claim that the renderer is known-good
// as of now. Only call it where that claim is true.
func (r *renderRecoveryState) resetPingDeadline(now time.Time) {
	r.stall.end(renderStallEndedWrittenOff, now)
	r.lastPongSerial = r.pingSerial
	r.lastPongAt = now
	r.nonPongStreak = 0
}

// missedPings is how many dispatched pings the renderer has not answered.
// Written as a comparison rather than a subtraction because lastPongSerial
// can legitimately equal pingSerial and must never be allowed to exceed it
// (unsigned underflow).
func (r *renderRecoveryState) missedPings() uint64 {
	if r.pingSerial <= r.lastPongSerial {
		return 0
	}
	return r.pingSerial - r.lastPongSerial
}

// nextPingSerial is the serial the next ping should carry. The state is not
// advanced until pingDispatched confirms the request actually went out.
func (r *renderRecoveryState) nextPingSerial() uint64 {
	return r.pingSerial + 1
}

// pingDispatched records that the ping carrying serial reached the browser. A
// ping that was never dispatched must not count against the hang deadline —
// no completion can arrive for it.
func (r *renderRecoveryState) pingDispatched(serial uint64, now time.Time) {
	r.pingSerial = serial
	r.lastPingAt = now
	r.stall.dispatched(serial, now)
}

// renderPingScript is the constant JavaScript expression evaluated by each
// liveness ping. Keeping it constant avoids compiling thousands of unique
// scripts over multi-day uptime (which defeats V8's compile cache and grows
// DevTools Inspector script metadata whenever CDP is touched). Per-ping
// correlation is handled by the completion handler closure's captured serial.
const renderPingScript = "1"

// isRenderPongResult reports whether an ExecuteScript result proves the
// renderer actually evaluated renderPingScript. WebView2 completes pending
// ExecuteScript calls with S_OK and JSON "null" when the target document is
// replaced or the controller is closed; those must be rejected as non-pongs.
func isRenderPongResult(result string) bool {
	return result == renderPingScript
}

// pingIsOutstanding reports whether the ping carrying serial is one the
// watchdog is still waiting on. A completion for a ping already written off —
// by a deadline reset, or by an earlier discard that forgot everything in
// flight — says nothing new, and a serial never dispatched at all cannot be
// genuine.
func (r *renderRecoveryState) pingIsOutstanding(serial uint64) bool {
	return serial > r.lastPongSerial && serial <= r.pingSerial
}

// recordPong applies a completion that carried a ping serial back, and
// reports whether it advanced the liveness proof.
func (r *renderRecoveryState) recordPong(serial uint64, now time.Time) bool {
	// Getting a serial back at all means the renderer evaluated script, which
	// is exactly what the non-pong streak counts the absence of — even when
	// the pong is too old to move the deadline.
	r.nonPongStreak = 0
	if !r.pingIsOutstanding(serial) {
		// Superseded (an older ping answering after a newer one) or from a run
		// the watchdog has already written off. Either way it says nothing
		// about the renderer's current state.
		return false
	}
	r.lastPongSerial = serial
	r.lastPongAt = now
	r.stall.answered(serial, now)
	return true
}

// nonPongReceived applies a completion that was NOT a pong: a failure HRESULT,
// or the S_OK/"null" WebView2 answers still-pending ExecuteScript requests
// with when their target document goes away. It reports the consecutive
// non-pong streak, and false if the completion was for a ping already written
// off, in which case nothing changed.
//
// It writes the outstanding pings off without touching lastPongAt, and that
// split is the whole point. Advancing lastPongAt (which a full
// resetPingDeadline would) credits the renderer with proof it never gave: a
// recurring non-pong source — a document that is torn down and never commits
// — would hold measured silence near zero forever and the watchdog could
// never fire. Leaving the outstanding pings counted instead would let an
// ordinary burst of reloads accumulate misses and trip the watchdog on a
// perfectly healthy renderer. Forgetting the serials and keeping the clock
// gives neither: a discard storm cannot trip the miss gate, and it cannot
// manufacture liveness either, so the moment the storm stops the accumulated
// silence is already counted against the renderer and detection is immediate.
//
// The cost is that a PERMANENT discard storm suppresses detection — misses
// keep resetting to zero and the miss gate never reaches
// renderPingHangMisses. That is deliberate: every discarded completion is the
// browser process answering, so the failure is a broken document rather than
// a wedged main thread, and a controller rebuild is the wrong response. The
// streak this returns is what makes it visible instead.
func (r *renderRecoveryState) nonPongReceived(sent uint64, now time.Time) (int, bool) {
	if !r.pingIsOutstanding(sent) {
		return r.nonPongStreak, false
	}
	r.stall.end(renderStallEndedWrittenOff, now)
	r.lastPongSerial = r.pingSerial
	r.nonPongStreak++
	return r.nonPongStreak, true
}

// hangDetected applies the two-condition hang predicate. See
// renderPingHangMisses for why it is two conditions and which one leads.
func (r *renderRecoveryState) hangDetected(now time.Time) (missed uint64, silent time.Duration, hung bool) {
	missed = r.missedPings()
	silent = now.Sub(r.lastPongAt)
	return missed, silent, missed >= renderPingHangMisses && silent >= renderPingHangDeadline
}

// expectRecoveryNavigation marks that the active recovery episode is about to
// start a re-navigation whose NavigationId will arrive in NavigationStarting.
func (r *renderRecoveryState) expectRecoveryNavigation() {
	r.awaitingRecoveryNav = true
	r.recoveryNavID = 0
	r.recoveryNavFailed = false
}

// navigationStarted tracks the latest NavigationId started during an active
// recovery re-navigation or a post-rebuild boot navigation so earlier or
// superseded navigations cannot trigger or satisfy recovery.
func (r *renderRecoveryState) navigationStarted(navID uint64) {
	if navID == 0 || !((r.active && r.awaitingRecoveryNav) || r.rebuildInFlight) {
		return
	}
	r.recoveryNavID = navID
	r.recoveryNavFailed = false
}

// episodeNavigated reports whether episode's re-navigation started, whether
// the episode is still open or is the one that closed last.
func (r *renderRecoveryState) episodeNavigated(episode uint64) bool {
	if r.active && r.episode == episode {
		return r.recoveryNavID != 0
	}
	return r.closedEpisode == episode && r.closedEpisodeNavigated
}

// hasFailedRebuildNavigation reports whether the replacement controller's
// latest boot navigation ended in failure and has neither been superseded by a
// newer navigation nor succeeded.
func (r *renderRecoveryState) hasFailedRebuildNavigation() bool {
	return r.rebuildInFlight && !r.active && r.recoveryNavFailed
}

// shouldResetWebviewRecoveryBudget reports whether a navigation completion
// represents a successful recovery and can replenish the retry budget.
func shouldResetWebviewRecoveryBudget(isSuccess bool, err error) bool {
	return err == nil && isSuccess
}

// acceptNavigationCompleted reports whether a NavigationCompleted event proves
// the expected navigation succeeded and may close recovery / reset the budget.
// Failed navigations (IsSuccess=false or unreadable) never satisfy recovery.
// While awaiting a recovery re-navigation, a readable NavigationId matching
// recoveryNavID is strictly required; an earlier, superseded, or unreadable
// NavigationId is rejected.
func (r *renderRecoveryState) acceptNavigationCompleted(isSuccess bool, navErr error, navID uint64, hasNavID bool) bool {
	if !shouldResetWebviewRecoveryBudget(isSuccess, navErr) {
		if r.active && r.awaitingRecoveryNav {
			if hasNavID && r.recoveryNavID != 0 && navID == r.recoveryNavID {
				r.recoveryNavFailed = true
			}
		} else if r.rebuildInFlight && !r.active {
			if !hasNavID || r.recoveryNavID == 0 || navID == r.recoveryNavID {
				r.recoveryNavFailed = true
			}
		}
		return false
	}
	if r.active && r.awaitingRecoveryNav {
		if !hasNavID || r.recoveryNavID == 0 || navID != r.recoveryNavID {
			return false
		}
	} else if r.rebuildInFlight && r.recoveryNavID != 0 {
		if !hasNavID || navID != r.recoveryNavID {
			return false
		}
	}
	return true
}

// acceptRecoveryProbe reports whether a mid-episode liveness probe is still
// eligible to confirm a slow-loading live document for episode. Once the
// episode's deadline has run, the probe would only run script against the
// controller whose browser it just terminated.
func (r *renderRecoveryState) acceptRecoveryProbe(episode uint64) bool {
	return r.running && r.active && r.episode == episode &&
		r.awaitingRecoveryNav && r.recoveryNavID != 0 && !r.recoveryNavFailed &&
		r.termination.armed(episode)
}

// recordRecoveryProbeResult reports whether a recovery liveness probe response
// dispatched for navID proved that the current replacement document is alive
// and running script. A late completion from a superseded navigation is rejected.
func (r *renderRecoveryState) recordRecoveryProbeResult(episode uint64, navID uint64, errorCode uintptr, result string) bool {
	if errorCode != 0 || !isRenderPongResult(result) || navID == 0 || r.recoveryNavID != navID {
		return false
	}
	return r.acceptRecoveryProbe(episode)
}

// navigationCommitted records that a navigation reached the renderer. That
// both proves the renderer runs script and invalidates every ping issued
// against the document being replaced, which nothing will answer now.
//
// Reports whether it ended a rebuild: a successful navigation committing IS the
// proof that the rebuilt controller works, so it retires the GDI indicator.
func (r *renderRecoveryState) navigationCommitted(now time.Time) bool {
	r.firstNavigationDone = true
	r.resetPingDeadline(now)
	if !r.rebuildInFlight {
		return false
	}
	r.rebuildInFlight = false
	r.recoveryNavID = 0
	r.recoveryNavFailed = false
	return true
}

// rebuildStarted records that the host is replacing the controller, and
// reports whether that is a change (the host paints its indicator on the
// transition).
func (r *renderRecoveryState) rebuildStarted() bool {
	r.recoveryNavID = 0
	r.recoveryNavFailed = false
	r.indicatorPainted = false
	if r.rebuildInFlight {
		return false
	}
	r.rebuildInFlight = true
	return true
}

// rebuildFailed clears rebuildInFlight when controller recovery gives up or
// aborts on teardown so the GDI "rebuilding" indicator is not left stuck.
func (r *renderRecoveryState) rebuildFailed() bool {
	if !r.rebuildInFlight {
		return false
	}
	r.rebuildInFlight = false
	return true
}

// controllerReplaced records that the host now points at a different
// controller. Everything the watchdog knew described the old one: its
// outstanding pings will never be answered (and a late completion from it must
// not be read as the new renderer being alive), a fresh controller is never
// suspended, and its first navigation has not committed yet — a rebuild is a
// cold start in every sense, including for the first-navigation budget, which
// restarts here.
func (r *renderRecoveryState) controllerReplaced(now time.Time) {
	r.termination.replaced()
	r.suspended = false
	r.firstNavigationDone = false
	r.standDownSince = now
	r.resetPingDeadline(now)
}

// beginEpisode opens a recovery episode and returns its identity. Reports
// false when one is already open: repeat hang signals during an episode are
// informational, and extending the deadline for each one would let a renderer
// that keeps reporting itself unresponsive postpone the rebuild indefinitely.
//
// It also refuses while a termination stand-down holds: the controller whose
// browser the deadline could not terminate must not be re-navigated, whichever
// hang signal asks.
func (r *renderRecoveryState) beginEpisode(now time.Time) (uint64, bool) {
	if r.active || r.termination.standDownReasonAt(now) != "" {
		return r.episode, false
	}
	r.stall.end(renderStallEndedEscalated, now)
	r.active = true
	r.episode++
	return r.episode, true
}

// endEpisode closes the open episode and cancels its navigate deadline and
// recovery probe timer, reporting whether one was open.
func (r *renderRecoveryState) endEpisode(now time.Time) bool {
	if !r.active {
		return false
	}
	r.termination.disarm(r.episode)
	r.stopNavigateTimer()
	r.stopRecoveryProbeTimer()
	r.closedEpisode, r.closedEpisodeNavigated = r.episode, r.recoveryNavID != 0
	r.active = false
	r.awaitingRecoveryNav = false
	r.recoveryNavID = 0
	r.recoveryNavFailed = false
	// The renderer this window is about to watch is either freshly navigated
	// or freshly built; either way the previous episode's outstanding pings
	// say nothing about it.
	r.resetPingDeadline(now)
	return true
}
