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
	// exited reports whether the process has exited, waiting up to wait.
	exited(wait time.Duration) bool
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
)

func (o renderTerminationOutcome) String() string {
	return [...]string{"stale", "terminated", "cap reached", "no browser process handle",
		"termination refused", "still running after termination"}[o]
}

// renderTerminationResult is what the deadline goroutine hands the main thread.
type renderTerminationResult struct {
	outcome    renderTerminationOutcome
	generation uint64
	episode    uint64
	pid        uint32
	err        error // the OS error for a refused termination
}

// renderBrowserTermination is the termination state shared by the main thread
// and the deadline goroutine.
type renderBrowserTermination struct {
	mu sync.Mutex

	// generation identifies the current controller; it advances whenever the
	// controller is replaced or the window goes away.
	generation uint64
	held       renderBrowserProcess // the current generation's browser, or nil

	// armedEpisode is the episode whose deadline may terminate; 0 when none.
	armedEpisode uint64

	// requested is the generation whose browser the watchdog terminated,
	// exited the generation whose browser is confirmed dead, and claimed the
	// generation whose rebuild has been claimed; each is valid only when its
	// flag is set.
	requested, exited, claimed          uint64
	hasRequested, hasExited, hasClaimed bool

	// terminations are the times of recent terminations, for the cap.
	terminations []time.Time
	// standDownUntil keeps the watchdog stood down after a deadline that
	// could not terminate, and standDownReason says why.
	standDownUntil  time.Time
	standDownReason string
}

// current returns the current controller generation.
func (s *renderBrowserTermination) current() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.generation
}

// holds reports whether a handle is held for the current generation.
func (s *renderBrowserTermination) holds() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.held != nil
}

// heldPID is the pid of the held browser process, or 0.
func (s *renderBrowserTermination) heldPID() uint32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.held == nil {
		return 0
	}
	return s.held.pid()
}

// hold keeps p as the current generation's browser process.
func (s *renderBrowserTermination) hold(p renderBrowserProcess) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.held != nil {
		s.held.close()
	}
	s.held = p
}

// replaced starts a new generation: the held handle and any armed deadline
// belonged to the controller that is going away.
func (s *renderBrowserTermination) replaced() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.generation++
	s.armedEpisode = 0
	if s.held != nil {
		s.held.close()
		s.held = nil
	}
}

// arm lets episode's deadline terminate the current generation's browser,
// and returns that generation.
func (s *renderBrowserTermination) arm(episode uint64) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.armedEpisode = episode
	return s.generation
}

// disarm cancels episode's pending termination; proof of life and the end
// of the episode both call it. It has no effect once the termination was
// requested.
func (s *renderBrowserTermination) disarm(episode uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.armedEpisode == episode {
		s.armedEpisode = 0
	}
}

// expire runs on the deadline goroutine. It terminates the generation's
// browser if the deadline still applies, the cap allows it, and a handle is
// held, and waits up to renderTerminationExitBound for the process to exit.
func (s *renderBrowserTermination) expire(generation, episode uint64, now time.Time) renderTerminationResult {
	result := renderTerminationResult{generation: generation, episode: episode}
	s.mu.Lock()
	if s.armedEpisode != episode || episode == 0 || s.generation != generation {
		s.mu.Unlock()
		return result
	}
	s.armedEpisode = 0
	recent := s.terminations[:0]
	for _, at := range s.terminations {
		if now.Sub(at) < renderTerminationCapWindow {
			recent = append(recent, at)
		}
	}
	s.terminations = recent
	if s.held != nil {
		// Every outcome names the browser, including the ones that leave it
		// running.
		result.pid = s.held.pid()
	}
	switch {
	case len(recent) >= renderTerminationCap:
		result.outcome = renderTerminationCapped
		s.standDown(recent[0].Add(renderTerminationCapWindow), "browser termination cap reached")
		s.mu.Unlock()
		return result
	case s.held == nil:
		result.outcome = renderTerminationNoHandle
		s.standDown(now.Add(renderTerminationCapWindow), "no browser process handle to terminate")
		s.mu.Unlock()
		return result
	}
	// The handle moves to this goroutine, so a controller replaced meanwhile
	// cannot close it underneath the wait.
	p := s.held
	s.held = nil
	s.requested, s.hasRequested = generation, true
	s.terminations = append(s.terminations, now)
	s.mu.Unlock()
	defer p.close()

	result.pid = p.pid()
	if err := p.terminate(); err != nil && !p.exited(0) {
		// An exited process also refuses termination, so the error counts
		// only while the process is still running.
		result.outcome, result.err = renderTerminationRefused, err
	} else if p.exited(renderTerminationExitBound) {
		result.outcome = renderTerminationDead
	} else {
		result.outcome = renderTerminationStillAlive
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if result.outcome != renderTerminationDead && s.hasExited && s.exited == generation {
		// WebView2 reported the browser exited while this goroutine waited:
		// a terminated process can take longer than the wait to signal.
		result.outcome, result.err = renderTerminationDead, nil
	}
	switch {
	case result.outcome == renderTerminationDead:
		s.exitedLocked(generation)
	case s.generation == generation:
		// Only while this browser's controller is still the window's: a
		// replacement runs on a different browser, which this one's
		// failure says nothing about.
		s.standDown(now.Add(renderTerminationCapWindow), "browser process could not be terminated")
	}
	return result
}

// standDown must be called with mu held.
func (s *renderBrowserTermination) standDown(until time.Time, reason string) {
	if until.After(s.standDownUntil) {
		s.standDownUntil, s.standDownReason = until, reason
	}
}

// standDownReasonAt is why the watchdog must stay stood down after a deadline
// that did not terminate, or "".
func (s *renderBrowserTermination) standDownReasonAt(now time.Time) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if now.Before(s.standDownUntil) {
		return s.standDownReason
	}
	return ""
}

// requestedFor reports whether the watchdog terminated generation's browser.
func (s *renderBrowserTermination) requestedFor(generation uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requestedLocked(generation)
}

// requestedLocked is requestedFor with mu held.
func (s *renderBrowserTermination) requestedLocked(generation uint64) bool {
	return s.hasRequested && s.requested == generation
}

// browserExited records WebView2's report that generation's browser process
// exited, which confirms the watchdog's termination.
func (s *renderBrowserTermination) browserExited(generation uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.exitedLocked(generation)
}

func (s *renderBrowserTermination) exitedLocked(generation uint64) {
	if s.requestedLocked(generation) {
		s.exited, s.hasExited = generation, true
	}
}

// claim reports whether the caller owns the one rebuild that follows the
// watchdog terminating generation's browser, which needs the process
// confirmed dead. The browser-exited event and the deadline goroutine's
// observation both call it; only the first wins.
func (s *renderBrowserTermination) claim(generation uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.generation != generation || !s.hasExited || s.exited != generation || (s.hasClaimed && s.claimed == generation) {
		return false
	}
	s.claimed, s.hasClaimed = generation, true
	return true
}
