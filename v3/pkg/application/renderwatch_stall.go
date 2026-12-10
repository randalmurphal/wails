package application

import (
	"fmt"
	"time"
)

// A stall is a run of unanswered liveness pings that has not (yet) become a
// hang. Short stalls recover on their own, so they never open a recovery
// episode, and without a record of them a field report of "the window froze
// for a few seconds" has nothing behind it. The watchdog therefore notices a
// stall one ping interval before the hang predicate can fire, the host writes
// one minidump of the browser process for it, and the breadcrumb says how the
// stall ended. None of it takes any recovery action.

const (
	// renderStallMisses is the unanswered-ping count at which a stall is
	// noticed: the oldest unanswered ping has then waited about two ping
	// intervals (10 s), one interval before a hang can be declared.
	renderStallMisses = 2

	// renderStallDumpCooldown bounds the early dumps: at most one per browser
	// process in this long.
	renderStallDumpCooldown = 10 * time.Minute

	// renderSlowPongThreshold and renderSlowPongWindow: once a minute at most,
	// the slowest pong of that minute is logged if it took longer than the
	// threshold.
	renderSlowPongThreshold = 2 * time.Second
	renderSlowPongWindow    = time.Minute

	// renderPingSentSlots is how many recent ping send times are kept. More
	// than the pings that can be outstanding before a hang is declared.
	renderPingSentSlots = 8
)

// How a stall ended, as the breadcrumb records it.
const (
	renderStallEndedEscalated  = "escalated to a hang"
	renderStallEndedStopped    = "the watchdog stopped (window closed)"
	renderStallEndedWrittenOff = "pings written off before an answer " +
		"(stand-down, navigation, controller change, or a discarded completion)"
)

type renderPingSent struct {
	serial uint64
	at     time.Time
}

// renderStallWatch tracks the open stall, if any, and the slow-pong window.
// Main thread only, like the rest of renderRecoveryState.
type renderStallWatch struct {
	sent [renderPingSentSlots]renderPingSent

	// open is true from the tick that noticed the stall until the stall ends.
	// since is when the oldest unanswered ping went out.
	open  bool
	since time.Time
	// job is the early dump the open stall was given, or nil.
	job *renderStallJob

	// ended is the stall that ended and has not been reported yet.
	ended    renderStallEnd
	hasEnded bool

	// The slow-pong window: when it opened, and its slowest pong.
	windowStart   time.Time
	slowest       time.Duration
	slowestSerial uint64
}

// renderStallEnd says how a stall ended and how long it lasted, measured from
// when its oldest unanswered ping went out.
type renderStallEnd struct {
	how    string
	waited time.Duration
	job    *renderStallJob // the early dump the stall was given, or nil
}

func (s *renderStallWatch) dispatched(serial uint64, at time.Time) {
	s.sent[serial%renderPingSentSlots] = renderPingSent{serial: serial, at: at}
}

// sentAt is when the ping carrying serial went out, if it is still recorded.
func (s *renderStallWatch) sentAt(serial uint64) (time.Time, bool) {
	slot := s.sent[serial%renderPingSentSlots]
	return slot.at, slot.serial == serial && !slot.at.IsZero()
}

// begin opens a stall whose oldest unanswered ping went out at since, and
// reports false if one is already open.
func (s *renderStallWatch) begin(since time.Time) bool {
	if s.open {
		return false
	}
	s.open, s.since = true, since
	return true
}

// end closes the open stall, if any, with how.
func (s *renderStallWatch) end(how string, now time.Time) {
	if !s.open {
		return
	}
	if s.job != nil {
		s.job.end() // a dump that has not reached the native call is dropped
	}
	s.open = false
	s.ended = renderStallEnd{how: how, waited: now.Sub(s.since), job: s.job}
	s.job, s.hasEnded = nil, true
}

// takeEnd returns the stall that ended since the last call, once.
func (s *renderStallWatch) takeEnd() (renderStallEnd, bool) {
	if !s.hasEnded {
		return renderStallEnd{}, false
	}
	s.hasEnded = false
	return s.ended, true
}

// answered applies a pong for the ping carrying serial: it ends an open stall,
// and feeds the pong's latency to the slow-pong window.
func (s *renderStallWatch) answered(serial uint64, now time.Time) {
	if s.open {
		s.end(fmt.Sprintf("pong after %d ms", now.Sub(s.since).Milliseconds()), now)
	}
	sent, ok := s.sentAt(serial)
	if !ok {
		return
	}
	if s.windowStart.IsZero() || now.Before(s.windowStart) {
		s.windowStart, s.slowest, s.slowestSerial = now, 0, 0
	}
	if latency := now.Sub(sent); latency > s.slowest {
		s.slowest, s.slowestSerial = latency, serial
	}
}

// slowPong reports the slowest pong of the slow-pong window once the window
// is a minute old, if that pong took longer than the threshold, and starts a
// new window either way.
func (s *renderStallWatch) slowPong(now time.Time) (time.Duration, uint64, bool) {
	if s.windowStart.IsZero() || now.Sub(s.windowStart) < renderSlowPongWindow {
		return 0, 0, false
	}
	slowest, serial := s.slowest, s.slowestSerial
	s.windowStart, s.slowest, s.slowestSerial = now, 0, 0
	return slowest, serial, slowest > renderSlowPongThreshold
}
