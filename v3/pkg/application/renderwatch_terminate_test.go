package application

import (
	"errors"
	"testing"
	"time"
)

// fakeBrowser stands in for a held browser process handle.
type fakeBrowser struct {
	id           uint32
	terminateErr error // what TerminateProcess reports
	dies         bool  // whether terminating it ends it
	dead         bool
	terminated   int
	closed       int
	duringWait   func() // runs while the deadline waits for the exit
	waitErr      error  // what a failed wait reports
}

func (f *fakeBrowser) pid() uint32 { return f.id }

func (f *fakeBrowser) terminate() error {
	f.terminated++
	if f.dies {
		f.dead = true
	}
	return f.terminateErr
}

func (f *fakeBrowser) exited(wait time.Duration) (bool, error) {
	if wait > 0 && f.duringWait != nil {
		f.duringWait()
	}
	if wait > 0 && f.waitErr != nil {
		return false, f.waitErr
	}
	return f.dead, nil
}
func (f *fakeBrowser) close() { f.closed++ }

var terminationBase = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

// heldTermination returns termination state holding a browser that dies when
// terminated.
func heldTermination(pid uint32) (*renderBrowserTermination, *fakeBrowser) {
	s := &renderBrowserTermination{}
	b := &fakeBrowser{id: pid, dies: true}
	s.hold(b)
	return s, b
}

func TestRenderTerminationDeadlineTerminatesTheHeldBrowser(t *testing.T) {
	s, b := heldTermination(41)
	generation := s.arm(1)
	result := s.expire(generation, 1, terminationBase)
	if result.outcome != renderTerminationDead || result.pid != 41 || result.episode != 1 || result.generation != generation {
		t.Fatalf("result = %+v, want the held browser 41 terminated", result)
	}
	if b.terminated != 1 || b.closed != 1 {
		t.Fatalf("terminated %d times and closed %d times, want 1 and 1", b.terminated, b.closed)
	}
	if !s.requestedFor(generation) {
		t.Fatal("the termination is not recorded as the watchdog's")
	}
	if s.heldPID() != 0 {
		t.Fatal("the terminated browser is still held")
	}
}

// One rebuild per terminated controller, whichever of the browser-exited
// event and the deadline's observation arrives first.
func TestRenderTerminationClaimsOneRebuild(t *testing.T) {
	terminated := func() (*renderBrowserTermination, uint64) {
		s, _ := heldTermination(7)
		generation := s.arm(1)
		s.expire(generation, 1, terminationBase)
		return s, generation
	}
	t.Run("event first, then the observation", func(t *testing.T) {
		s, generation := terminated()
		s.browserExited(generation)
		if !s.requestedFor(generation) || !s.claim(generation) {
			t.Fatal("the browser-exited event could not claim the rebuild")
		}
		if s.claim(generation) {
			t.Fatal("the deadline's observation claimed a second rebuild")
		}
	})
	t.Run("observation first, then the event", func(t *testing.T) {
		s, generation := terminated()
		if !s.claim(generation) {
			t.Fatal("the deadline's observation could not claim the rebuild")
		}
		s.browserExited(generation)
		if s.requestedFor(generation) && s.claim(generation) {
			t.Fatal("the browser-exited event claimed a second rebuild")
		}
	})
	t.Run("nothing to claim without a watchdog termination", func(t *testing.T) {
		s, _ := heldTermination(7)
		s.browserExited(s.current())
		if s.requestedFor(s.current()) || s.claim(s.current()) {
			t.Fatal("a browser exit the watchdog did not cause was claimed as its rebuild")
		}
	})
	t.Run("a replaced controller's claim is void", func(t *testing.T) {
		s, generation := terminated()
		s.replaced()
		if s.claim(generation) {
			t.Fatal("a rebuild was claimed for a controller that was already replaced")
		}
	})
}

func TestRenderTerminationProofOfLifeCancels(t *testing.T) {
	t.Run("before the deadline", func(t *testing.T) {
		s, b := heldTermination(9)
		generation := s.arm(3)
		s.disarm(3)
		if result := s.expire(generation, 3, terminationBase); result.outcome != renderTerminationStale || b.terminated != 0 {
			t.Fatalf("outcome %v after proof of life, terminated %d times; want stale and untouched", result.outcome, b.terminated)
		}
	})
	t.Run("not after the termination was requested", func(t *testing.T) {
		s, _ := heldTermination(9)
		generation := s.arm(3)
		s.expire(generation, 3, terminationBase)
		s.disarm(3) // a late navigation completion from the old controller
		if !s.claim(generation) {
			t.Fatal("proof of life after the termination cancelled its rebuild")
		}
	})
}

func TestRenderTerminationIgnoresALateTimerFromAnOldController(t *testing.T) {
	s, old := heldTermination(11)
	generation := s.arm(1)
	s.replaced()
	if old.closed != 1 {
		t.Fatalf("the replaced controller's handle was closed %d times, want 1", old.closed)
	}
	newer := &fakeBrowser{id: 12, dies: true}
	s.hold(newer)
	// The same episode number armed again for the newer controller, so only
	// the generation tells the old timer apart.
	s.arm(1)
	if result := s.expire(generation, 1, terminationBase); result.outcome != renderTerminationStale {
		t.Fatalf("an old controller's deadline produced %v, want stale", result.outcome)
	}
	if old.terminated != 0 || newer.terminated != 0 {
		t.Fatalf("an old controller's deadline terminated a browser (old %d, newer %d)", old.terminated, newer.terminated)
	}
}

func TestRenderTerminationWithoutAHandleIsNotDestructive(t *testing.T) {
	s := &renderBrowserTermination{}
	generation := s.arm(1)
	if result := s.expire(generation, 1, terminationBase); result.outcome != renderTerminationNoHandle {
		t.Fatalf("outcome %v without a handle, want %v", result.outcome, renderTerminationNoHandle)
	}
	if s.claim(generation) {
		t.Fatal("a rebuild was claimed although nothing was terminated")
	}
	if s.standDownReasonAt(terminationBase.Add(time.Minute)) == "" {
		t.Fatal("the watchdog is not stood down after a deadline it could not act on")
	}
	if reason := s.standDownReasonAt(terminationBase.Add(renderTerminationCapWindow + time.Second)); reason != "" {
		t.Fatalf("still stood down after the window aged out: %q", reason)
	}
}

func TestRenderTerminationRefused(t *testing.T) {
	denied := errors.New("access denied")
	t.Run("while the process runs", func(t *testing.T) {
		s := &renderBrowserTermination{}
		s.hold(&fakeBrowser{id: 5, terminateErr: denied})
		generation := s.arm(1)
		result := s.expire(generation, 1, terminationBase)
		if result.outcome != renderTerminationRefused || !errors.Is(result.err, denied) {
			t.Fatalf("result = %+v, want refused with the OS error", result)
		}
		if s.claim(generation) || s.standDownReasonAt(terminationBase) == "" {
			t.Fatal("a refused termination rebuilt, or left the watchdog up")
		}
	})
	t.Run("because the process had already exited", func(t *testing.T) {
		s := &renderBrowserTermination{}
		s.hold(&fakeBrowser{id: 5, terminateErr: denied, dead: true})
		generation := s.arm(1)
		if result := s.expire(generation, 1, terminationBase); result.outcome != renderTerminationDead {
			t.Fatalf("outcome %v for an already-exited browser, want %v", result.outcome, renderTerminationDead)
		}
		if !s.claim(generation) {
			t.Fatal("an already-exited browser was not rebuilt")
		}
	})
}

func TestRenderTerminationStillAliveAtTheBound(t *testing.T) {
	s := &renderBrowserTermination{}
	s.hold(&fakeBrowser{id: 6}) // terminate succeeds, the process never exits
	generation := s.arm(1)
	if result := s.expire(generation, 1, terminationBase); result.outcome != renderTerminationStillAlive {
		t.Fatalf("outcome %v, want %v", result.outcome, renderTerminationStillAlive)
	}
	if s.claim(generation) {
		t.Fatal("a browser that never exited was rebuilt; setup could attach to it")
	}
	if s.standDownReasonAt(terminationBase) == "" {
		t.Fatal("the watchdog is not stood down")
	}
	// If the process does exit later, its browser-exited event claims the
	// rebuild then.
	s.browserExited(generation)
	if !s.claim(generation) {
		t.Fatal("the browser's later exit could not claim the rebuild")
	}
}

func TestRenderTerminationCap(t *testing.T) {
	s := &renderBrowserTermination{}
	terminateAt := func(episode uint64, at time.Time) (renderTerminationOutcome, *fakeBrowser) {
		s.replaced()
		b := &fakeBrowser{id: uint32(100 + episode), dies: true}
		s.hold(b)
		result := s.expire(s.arm(episode), episode, at)
		if result.pid != b.id {
			t.Fatalf("episode %d: the %v result names browser %d, want the held browser %d", episode, result.outcome, result.pid, b.id)
		}
		return result.outcome, b
	}
	if outcome, _ := terminateAt(1, terminationBase); outcome != renderTerminationDead {
		t.Fatalf("first termination: %v", outcome)
	}
	if outcome, _ := terminateAt(2, terminationBase.Add(time.Minute)); outcome != renderTerminationDead {
		t.Fatalf("second termination: %v", outcome)
	}
	outcome, third := terminateAt(3, terminationBase.Add(2*time.Minute))
	if outcome != renderTerminationCapped || third.terminated != 0 {
		t.Fatalf("third termination within the window: %v, terminated %d times; want the cap and no termination", outcome, third.terminated)
	}
	if s.standDownReasonAt(terminationBase.Add(9*time.Minute)) == "" {
		t.Fatal("the watchdog is not stood down while the cap holds")
	}
	agedOut := terminationBase.Add(renderTerminationCapWindow + time.Second)
	if reason := s.standDownReasonAt(agedOut); reason != "" {
		t.Fatalf("still stood down once the first termination aged out: %q", reason)
	}
	if outcome, _ := terminateAt(4, agedOut); outcome != renderTerminationDead {
		t.Fatalf("termination after the first aged out: %v, want %v", outcome, renderTerminationDead)
	}
}

// The watchdog state drives the termination state at its own transitions.
func TestRenderRecoveryStateDrivesTermination(t *testing.T) {
	t.Run("closing the episode disarms its deadline", func(t *testing.T) {
		var r renderRecoveryState
		r.start(terminationBase)
		b := &fakeBrowser{id: 3, dies: true}
		r.termination.hold(b)
		episode, _ := r.beginEpisode(time.Now())
		generation := r.termination.arm(episode)
		r.endEpisode(terminationBase)
		if result := r.termination.expire(generation, episode, terminationBase); result.outcome != renderTerminationStale || b.terminated != 0 {
			t.Fatalf("a closed episode's deadline produced %v", result.outcome)
		}
	})
	t.Run("replacing the controller releases its browser", func(t *testing.T) {
		var r renderRecoveryState
		r.start(terminationBase)
		b := &fakeBrowser{id: 3}
		r.termination.hold(b)
		before := r.termination.current()
		r.controllerReplaced(terminationBase)
		if b.closed != 1 || r.termination.current() == before || r.termination.holds() {
			t.Fatalf("closed %d times, generation %d -> %d, still held %v", b.closed, before, r.termination.current(), r.termination.holds())
		}
	})
	t.Run("stopping the watchdog releases the browser", func(t *testing.T) {
		var r renderRecoveryState
		r.start(terminationBase)
		b := &fakeBrowser{id: 3}
		r.termination.hold(b)
		r.stop()
		if b.closed != 1 {
			t.Fatalf("closed %d times, want 1", b.closed)
		}
	})
	t.Run("a deadline that could not act stands the watchdog down", func(t *testing.T) {
		var r renderRecoveryState
		r.start(terminationBase)
		r.firstNavigationDone = true
		in := renderStandDownInputs{hasHandle: true, controllerReady: true}
		episode, _ := r.beginEpisode(time.Now())
		r.termination.expire(r.termination.arm(episode), episode, terminationBase)
		r.endEpisode(terminationBase)
		if reason := r.standDownReasonAt(in, terminationBase.Add(time.Minute)); reason == "" {
			t.Fatal("the watchdog would detect another hang it cannot end")
		}
		if reason := r.standDownReasonAt(in, terminationBase.Add(renderTerminationCapWindow+time.Second)); reason != "" {
			t.Fatalf("still stood down after the window: %q", reason)
		}
	})
}

// A terminated browser can signal its exit later than the deadline waits for
// it. When WebView2 reports the exit meanwhile, the termination worked: the
// outcome is "terminated", and nothing stands the watchdog down.
func TestRenderTerminationExitReportedDuringTheWait(t *testing.T) {
	s := &renderBrowserTermination{}
	b := &fakeBrowser{id: 41} // terminate succeeds; the handle never signals
	s.hold(b)
	generation := s.arm(1)
	b.duringWait = func() {
		// The UI thread: the browser-exited event confirms the exit, claims
		// the rebuild, and the rebuild replaces the controller.
		s.browserExited(generation)
		if !s.claim(generation) {
			t.Error("the browser-exited event could not claim the rebuild")
		}
		s.replaced()
	}
	result := s.expire(generation, 1, terminationBase)
	if result.outcome != renderTerminationDead || result.err != nil {
		t.Fatalf("outcome %v (err %v), want %v", result.outcome, result.err, renderTerminationDead)
	}
	if reason := s.standDownReasonAt(terminationBase); reason != "" {
		t.Fatalf("the replacement controller's watchdog is stood down: %q", reason)
	}
	if s.claim(generation) {
		t.Fatal("the rebuild was claimed twice")
	}
}

// A browser that really is still running stands the watchdog down only while
// its own controller is the window's.
func TestRenderTerminationStillAliveAfterTheControllerWasReplaced(t *testing.T) {
	s := &renderBrowserTermination{}
	b := &fakeBrowser{id: 41}
	s.hold(b)
	generation := s.arm(1)
	b.duringWait = s.replaced
	if result := s.expire(generation, 1, terminationBase); result.outcome != renderTerminationStillAlive {
		t.Fatalf("outcome %v, want %v", result.outcome, renderTerminationStillAlive)
	}
	if reason := s.standDownReasonAt(terminationBase); reason != "" {
		t.Fatalf("the replacement controller's watchdog is stood down over the old browser: %q", reason)
	}
	if s.claim(generation) {
		t.Fatal("a browser never confirmed dead was rebuilt")
	}
}

// A: no recovery episode may open while a termination stand-down holds,
// whichever hang signal asks for it.
func TestRenderRecoveryRefusedDuringTerminationStandDown(t *testing.T) {
	h := newRenderWatchHarness(t)
	episode, _ := h.r.beginEpisode(h.now)
	// No handle is held, so the deadline stands the watchdog down.
	result := h.r.termination.expire(h.r.termination.arm(episode), episode, h.now)
	if result.outcome != renderTerminationNoHandle {
		t.Fatalf("outcome %v, want %v", result.outcome, renderTerminationNoHandle)
	}
	h.r.endEpisode(h.now)
	if again, opened := h.r.beginEpisode(h.now); opened {
		t.Fatalf("episode %d opened during the stand-down %q", again, h.r.termination.standDownReasonAt(h.now))
	}
}

// C: a failure stand-down belongs to the controller that produced it. Each
// ordering of the deadline's result, the browser's exit, the rebuild claim
// and the replacement leaves the replacement watched.
func TestRenderTerminationFailureStandDownEndsWithItsController(t *testing.T) {
	t.Run("timeout, exit, claim, replacement", func(t *testing.T) {
		s := &renderBrowserTermination{}
		s.hold(&fakeBrowser{id: 41}) // terminated, but never signals in time
		generation := s.arm(1)
		if result := s.expire(generation, 1, terminationBase); result.outcome != renderTerminationStillAlive {
			t.Fatalf("outcome %v, want %v", result.outcome, renderTerminationStillAlive)
		}
		if s.standDownReasonAt(terminationBase) == "" {
			t.Fatal("no stand-down while the stalled controller is current")
		}
		s.browserExited(generation)
		if !s.claim(generation) {
			t.Fatal("the late exit could not claim the rebuild")
		}
		s.replaced()
		if reason := s.standDownReasonAt(terminationBase); reason != "" {
			t.Fatalf("the replacement inherited %q", reason)
		}
	})
	t.Run("no handle, replacement", func(t *testing.T) {
		s := &renderBrowserTermination{}
		generation := s.arm(1)
		if result := s.expire(generation, 1, terminationBase); result.outcome != renderTerminationNoHandle {
			t.Fatalf("outcome %v, want %v", result.outcome, renderTerminationNoHandle)
		}
		s.replaced()
		if reason := s.standDownReasonAt(terminationBase); reason != "" {
			t.Fatalf("the replacement inherited %q", reason)
		}
	})
	t.Run("replacement, timeout", func(t *testing.T) {
		s := &renderBrowserTermination{}
		b := &fakeBrowser{id: 41}
		s.hold(b)
		generation := s.arm(1)
		b.duringWait = s.replaced
		s.expire(generation, 1, terminationBase)
		if reason := s.standDownReasonAt(terminationBase); reason != "" {
			t.Fatalf("the replacement inherited %q", reason)
		}
	})
	t.Run("the cap survives replacement", func(t *testing.T) {
		s := &renderBrowserTermination{}
		for episode := uint64(1); episode <= 3; episode++ {
			s.replaced()
			s.hold(&fakeBrowser{id: uint32(episode), dies: true})
			s.expire(s.arm(episode), episode, terminationBase)
		}
		s.replaced()
		if reason := s.standDownReasonAt(terminationBase); reason != "browser termination cap reached" {
			t.Fatalf("after replacement the stand-down is %q, want the cap", reason)
		}
	})
}

// G: a wait that failed is its own outcome and keeps the OS error.
func TestRenderTerminationWaitFailure(t *testing.T) {
	s := &renderBrowserTermination{}
	waitErr := errors.New("wait failed")
	s.hold(&fakeBrowser{id: 41, waitErr: waitErr})
	result := s.expire(s.arm(1), 1, terminationBase)
	if result.outcome != renderTerminationWaitFailed || !errors.Is(result.err, waitErr) {
		t.Fatalf("outcome %v err %v, want %v with the wait's error", result.outcome, result.err, renderTerminationWaitFailed)
	}
	if s.standDownReasonAt(terminationBase) == "" {
		t.Fatal("a termination that could not be confirmed did not stand the watchdog down")
	}
}

// D3: once the deadline has run, the episode is no longer armed, so the host
// does not navigate or probe for it.
func TestRenderTerminationArmedUntilTheDeadlineRuns(t *testing.T) {
	s := &renderBrowserTermination{}
	generation := s.arm(1)
	if !s.armed(1) {
		t.Fatal("not armed right after arm")
	}
	s.expire(generation, 1, terminationBase)
	if s.armed(1) {
		t.Fatal("still armed after the deadline ran")
	}
	s.arm(2)
	s.replaced()
	if s.armed(2) {
		t.Fatal("still armed after the controller was replaced")
	}
}
