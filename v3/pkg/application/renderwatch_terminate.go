package application

import (
	"sync"
	"time"
)

// Browser-process termination: what a recovery episode does when its
// re-navigation does not recover the page by the deadline.
//
// A rebuild that closes the controller cannot be the escalation. When the
// browser process stops servicing the controller, Close() either blocks the
// host's UI thread (the browser thread that owns the controller's window does
// not answer) or returns and the replacement environment attaches to the same
// stalled browser process, whose controller is then never created. So the
// deadline terminates the browser process instead, and the controller is
// rebuilt only once that process is confirmed dead.
//
// The termination runs on the deadline timer's own goroutine and needs no
// WebView2 call and no particular thread: the handle it uses was opened while
// the controller was healthy. Everything here is guarded by mu, because that
// goroutine and the main thread both use it. Nothing done under mu blocks.

const (
	// renderTerminationExitBound is how long the deadline goroutine waits for
	// a terminated browser process to exit before giving up on it.
	renderTerminationExitBound = 2 * time.Second

	// renderTerminationCap and renderTerminationCapWindow bound how often the
	// watchdog terminates a window's browser: a browser that stalls again
	// right after every restart must not be killed in a loop.
	renderTerminationCap       = 2
	renderTerminationCapWindow = 10 * time.Minute
)

// renderBrowserProcess is a held handle to a controller's browser process.
type renderBrowserProcess interface {
	pid() uint32
	// terminate requests termination; the error is the OS error.
	terminate() error
	// exited reports whether the process has exited, waiting up to wait,
	// and the OS error when the wait itself failed.
	exited(wait time.Duration) (bool, error)
	close()
}

// Why a deadline did not terminate the browser, or that it did.
type renderTerminationOutcome int

const (
	// renderTerminationStale: the deadline no longer applies (proof of life
	// disarmed it, the episode closed, or the controller was replaced).
	renderTerminationStale renderTerminationOutcome = iota
	renderTerminationDead
	renderTerminationCapped
	renderTerminationNoHandle
	renderTerminationRefused
	renderTerminationStillAlive
	renderTerminationWaitFailed
)

func (o renderTerminationOutcome) String() string {
	return [...]string{"stale", "terminated", "cap reached", "no browser process handle",
		"termination refused", "still running after termination", "exit wait failed"}[o]
}

// renderTerminationResult is what the deadline goroutine hands the main thread.
type renderTerminationResult struct {
	outcome    renderTerminationOutcome
	generation uint64
	episode    uint64
	pid        uint32
	err        error // the OS error for a refused termination or a failed wait
}

// renderBrowserTermination is the termination state shared by the main thread
// and the deadline goroutine: the current controller's attempt, plus the
// window's recent terminations for the cap.
type renderBrowserTermination struct {
	mu sync.Mutex
	// attempt is the current controller generation's state. Replacing the
	// controller replaces it whole, so nothing of one controller (its
	// handle, its armed deadline, its failure stand-down) reaches the next.
	attempt *renderTerminationAttempt
	// terminations are the times of recent terminations, and capUntil ends
	// the stand-down the cap imposed. Both belong to the window and survive
	// replacement.
	terminations []time.Time
	capUntil     time.Time
}

// renderTerminationPhase is how far the watchdog got with one controller's
// browser.
type renderTerminationPhase int

const (
	renderTerminationIdle      renderTerminationPhase = iota
	renderTerminationRequested                        // TerminateProcess was called
	renderTerminationExited                           // the exit is confirmed
	renderTerminationClaimed                          // the one rebuild is claimed
)

// renderTerminationAttempt is one controller generation's termination state.
// The deadline goroutine keeps the attempt it acted on, so its result lands
// there even after the controller was replaced.
type renderTerminationAttempt struct {
	generation   uint64
	held         renderBrowserProcess
	armedEpisode uint64 // the episode whose deadline may terminate; 0 when none
	phase        renderTerminationPhase
	failedUntil  time.Time // stand-down after a deadline that could not terminate
	failedReason string
}

// currentLocked returns the current attempt; mu must be held.
func (s *renderBrowserTermination) currentLocked() *renderTerminationAttempt {
	if s.attempt == nil {
		s.attempt = &renderTerminationAttempt{}
	}
	return s.attempt
}

// current returns the current controller generation.
func (s *renderBrowserTermination) current() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.currentLocked().generation
}

// holds reports whether a handle is held for the current generation.
func (s *renderBrowserTermination) holds() bool {
	return s.heldPID() != 0
}

// heldPID is the pid of the held browser process, or 0.
func (s *renderBrowserTermination) heldPID() uint32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if held := s.currentLocked().held; held != nil {
		return held.pid()
	}
	return 0
}

// hold keeps p as the current generation's browser process.
func (s *renderBrowserTermination) hold(p renderBrowserProcess) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.currentLocked()
	if a.held != nil {
		a.held.close()
	}
	a.held = p
}

// replaced starts a new generation with a fresh attempt.
func (s *renderBrowserTermination) replaced() {
	s.mu.Lock()
	defer s.mu.Unlock()
	old := s.currentLocked()
	if old.held != nil {
		old.held.close()
		old.held = nil
	}
	s.attempt = &renderTerminationAttempt{generation: old.generation + 1}
}

// arm lets episode's deadline terminate the current generation's browser,
// and returns that generation.
func (s *renderBrowserTermination) arm(episode uint64) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.currentLocked()
	a.armedEpisode = episode
	return a.generation
}

// armed reports whether episode's deadline is still pending on the current
// controller: not expired, not disarmed, not replaced.
func (s *renderBrowserTermination) armed(episode uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return episode != 0 && s.currentLocked().armedEpisode == episode
}

// disarm cancels episode's pending termination; proof of life and the end
// of the episode both call it. It has no effect once the termination was
// requested.
func (s *renderBrowserTermination) disarm(episode uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if a := s.currentLocked(); a.armedEpisode == episode {
		a.armedEpisode = 0
	}
}

// expire runs on the deadline goroutine. It terminates the generation's
// browser if the deadline still applies, the cap allows it, and a handle is
// held, and waits up to renderTerminationExitBound for the process to exit.
func (s *renderBrowserTermination) expire(generation, episode uint64, now time.Time) renderTerminationResult {
	result := renderTerminationResult{generation: generation, episode: episode}
	s.mu.Lock()
	a := s.currentLocked()
	if episode == 0 || a.generation != generation || a.armedEpisode != episode {
		s.mu.Unlock()
		return result
	}
	a.armedEpisode = 0
	recent := s.terminations[:0]
	for _, at := range s.terminations {
		if now.Sub(at) < renderTerminationCapWindow {
			recent = append(recent, at)
		}
	}
	s.terminations = recent
	// The handle moves to this goroutine, so a controller replaced meanwhile
	// cannot close it underneath the wait.
	p, requested := a.held, false
	if p != nil {
		// Every outcome names the browser, including those that leave it running.
		result.pid = p.pid()
	}
	switch {
	case len(recent) >= renderTerminationCap:
		result.outcome = renderTerminationCapped
		s.capUntil = recent[0].Add(renderTerminationCapWindow)
	case p == nil:
		result.outcome = renderTerminationNoHandle
		a.failedUntil, a.failedReason = now.Add(renderTerminationCapWindow), "no browser process handle to terminate"
	default:
		a.held, a.phase, requested = nil, renderTerminationRequested, true
		s.terminations = append(s.terminations, now)
	}
	s.mu.Unlock()
	if !requested {
		return result
	}
	defer p.close()

	result.outcome, result.err = terminateRenderBrowser(p)
	s.mu.Lock()
	defer s.mu.Unlock()
	if result.outcome != renderTerminationDead && a.phase >= renderTerminationExited {
		// WebView2 reported the browser exited while this goroutine waited:
		// a terminated process can take longer than the wait to signal.
		result.outcome, result.err = renderTerminationDead, nil
	}
	if result.outcome == renderTerminationDead {
		a.exitedLocked()
	} else {
		// This attempt's own stand-down: it ends with its controller.
		a.failedUntil, a.failedReason = now.Add(renderTerminationCapWindow), "browser process could not be terminated"
	}
	return result
}

// terminateRenderBrowser terminates p and waits for it to exit.
func terminateRenderBrowser(p renderBrowserProcess) (renderTerminationOutcome, error) {
	if err := p.terminate(); err != nil {
		// An exited process also refuses termination, so the error counts
		// only while the process is still running.
		if exited, _ := p.exited(0); !exited {
			return renderTerminationRefused, err
		}
	}
	switch exited, err := p.exited(renderTerminationExitBound); {
	case err != nil:
		return renderTerminationWaitFailed, err
	case exited:
		return renderTerminationDead, nil
	}
	return renderTerminationStillAlive, nil
}

// standDownReasonAt is why the watchdog must stay stood down after a deadline
// that did not terminate, or "".
func (s *renderBrowserTermination) standDownReasonAt(now time.Time) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if now.Before(s.capUntil) {
		return "browser termination cap reached"
	}
	if a := s.currentLocked(); now.Before(a.failedUntil) {
		return a.failedReason
	}
	return ""
}

// requestedFor reports whether the watchdog terminated generation's browser.
func (s *renderBrowserTermination) requestedFor(generation uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.currentLocked()
	return a.generation == generation && a.phase >= renderTerminationRequested
}

// browserExited records WebView2's report that generation's browser process
// exited, which confirms the watchdog's termination.
func (s *renderBrowserTermination) browserExited(generation uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if a := s.currentLocked(); a.generation == generation {
		a.exitedLocked()
	}
}

// exitedLocked confirms a requested termination; mu must be held.
func (a *renderTerminationAttempt) exitedLocked() {
	if a.phase == renderTerminationRequested {
		a.phase = renderTerminationExited
	}
}

// claim reports whether the caller owns the one rebuild that follows the
// watchdog terminating generation's browser, which needs the process
// confirmed dead. The browser-exited event and the deadline goroutine's
// observation both call it; only the first wins.
func (s *renderBrowserTermination) claim(generation uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.currentLocked()
	if a.generation != generation || a.phase != renderTerminationExited {
		return false
	}
	a.phase = renderTerminationClaimed
	return true
}
