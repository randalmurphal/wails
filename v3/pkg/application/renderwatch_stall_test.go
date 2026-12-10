package application

import (
	"testing"
	"time"
)

// stallTicks ticks without answering until a tick notices a stall, and
// returns that tick. Fails if a tick asks for recovery first.
func (h *renderWatchHarness) stallTicks() renderTickOutcome {
	h.t.Helper()
	for i := 0; i < 10; i++ {
		out := h.tickAfterInterval()
		if out.action == renderTickRecover {
			h.t.Fatalf("tick %d declared a hang before any stall was noticed", i+1)
		}
		if !out.stallSince.IsZero() {
			return out
		}
	}
	h.t.Fatal("no tick noticed the stall")
	return renderTickOutcome{}
}

func TestRenderStallNoticedAtTheSecondMissAndEndedByAPong(t *testing.T) {
	h := newRenderWatchHarness(t)
	healthy := h.now
	out := h.stallTicks()
	// Pings went out at +5 s and +10 s; the tick at +15 s sees both unanswered.
	if got := h.now.Sub(healthy); got != 3*renderPingInterval {
		t.Fatalf("stall noticed %s after the last pong, want %s", got, 3*renderPingInterval)
	}
	if out.stallMissed != renderStallMisses || !out.stallSince.Equal(healthy.Add(renderPingInterval)) {
		t.Fatalf("stall noticed with missed=%d since=%s, want missed=%d since the first unanswered ping at %s",
			out.stallMissed, out.stallSince, renderStallMisses, healthy.Add(renderPingInterval))
	}
	if _, ended := h.r.stall.takeEnd(); ended {
		t.Fatal("a stall reported an end while still open")
	}

	h.advance(2 * time.Second)
	h.pong()
	end, ended := h.r.stall.takeEnd()
	if !ended || end.how != "pong after 12000 ms" || end.waited != 12*time.Second {
		t.Fatalf("stall end = %+v (reported %v), want a pong 12 s after the first unanswered ping", end, ended)
	}
	if _, again := h.r.stall.takeEnd(); again {
		t.Fatal("one stall end was reported twice")
	}
	// The rest of the stalled pings answering ends nothing further.
	h.pong()
	h.pong()
	if _, again := h.r.stall.takeEnd(); again {
		t.Fatal("pongs after the stall ended reported another end")
	}
}

func TestRenderStallIsNoticedOncePerStall(t *testing.T) {
	h := newRenderWatchHarness(t)
	h.tickAfterInterval()
	h.tickAfterInterval()
	// Two pings unanswered; no further ping goes out, so the stall stays
	// short of a hang for as long as the test likes.
	h.dispatchFails = true
	notices := 0
	for i := 0; i < 5; i++ {
		if out := h.tickAfterInterval(); !out.stallSince.IsZero() {
			notices++
		}
	}
	if notices != 1 {
		t.Fatalf("one open stall was noticed %d times, want 1", notices)
	}
	// Once it ends, the next stall is noticed again.
	h.pong()
	h.r.stall.takeEnd()
	h.dispatchFails = false
	if out := h.stallTicks(); out.stallSince.IsZero() {
		t.Fatal("the next stall was not noticed")
	}
}

func TestRenderStallEscalatesIntoAHang(t *testing.T) {
	h := newRenderWatchHarness(t)
	out := h.stallTicks()
	if recovered, hung := h.runTicks(5, false); !hung || recovered.action != renderTickRecover {
		t.Fatal("the stall never became a hang")
	}
	h.r.beginEpisode(h.now)
	end, ended := h.r.stall.takeEnd()
	if !ended || end.how != renderStallEndedEscalated || end.waited != h.now.Sub(out.stallSince) {
		t.Fatalf("stall end = %+v (reported %v), want %q after %s", end, ended, renderStallEndedEscalated, h.now.Sub(out.stallSince))
	}
}

func TestRenderStallEndsWhenItsPingsAreWrittenOff(t *testing.T) {
	t.Run("stand-down", func(t *testing.T) {
		h := newRenderWatchHarness(t)
		h.stallTicks()
		h.in.hasHandle = false
		h.advance(time.Second)
		if out := h.tick(); out.action != renderTickStoodDown {
			t.Fatalf("tick action %v, want a stand-down", out.action)
		}
		if end, ended := h.r.stall.takeEnd(); !ended || end.how != renderStallEndedWrittenOff {
			t.Fatalf("stall end = %+v (reported %v), want %q", end, ended, renderStallEndedWrittenOff)
		}
	})
	t.Run("discarded completion", func(t *testing.T) {
		h := newRenderWatchHarness(t)
		h.stallTicks()
		h.nonPong()
		if end, ended := h.r.stall.takeEnd(); !ended || end.how != renderStallEndedWrittenOff {
			t.Fatalf("stall end = %+v (reported %v), want %q", end, ended, renderStallEndedWrittenOff)
		}
	})
}

func TestRenderStallNeverNoticedOnAHealthyRenderer(t *testing.T) {
	h := newRenderWatchHarness(t)
	for i := 0; i < 200; i++ {
		out := h.tickAfterInterval()
		if !out.stallSince.IsZero() {
			t.Fatalf("tick %d noticed a stall on a renderer that answers every ping", i+1)
		}
		h.advance(time.Second)
		h.pong()
	}
	if _, ended := h.r.stall.takeEnd(); ended {
		t.Fatal("a stall end was reported with no stall")
	}
}

func TestRenderSlowPongIsReportedOncePerMinute(t *testing.T) {
	h := newRenderWatchHarness(t)
	windowStart := h.now
	h.tickAfterInterval()
	h.advance(3 * time.Second)
	h.pong()
	slowSerial := h.r.lastPongSerial
	if _, _, slow := h.r.stall.slowPong(h.now); slow {
		t.Fatal("reported before the minute was over")
	}
	// A faster pong later in the same minute does not hide the slow one.
	h.tickAfterInterval()
	h.advance(100 * time.Millisecond)
	h.pong()

	latency, serial, slow := h.r.stall.slowPong(windowStart.Add(renderSlowPongWindow))
	if !slow || latency != 3*time.Second || serial != slowSerial {
		t.Fatalf("slowPong = %s serial %d (%v), want 3s serial %d", latency, serial, slow, slowSerial)
	}
	if _, _, again := h.r.stall.slowPong(windowStart.Add(renderSlowPongWindow + time.Second)); again {
		t.Fatal("reported twice in one minute")
	}

	// A minute whose slowest pong is under the threshold reports nothing.
	h.now = windowStart.Add(renderSlowPongWindow + 5*time.Second)
	h.tick()
	h.advance(renderSlowPongThreshold)
	h.pong()
	if _, _, slow := h.r.stall.slowPong(windowStart.Add(2 * renderSlowPongWindow)); slow {
		t.Fatalf("reported a minute whose slowest pong took exactly the %s threshold", renderSlowPongThreshold)
	}
}

// The early dump is limited per browser process: one per 10 minutes.
func TestRenderStallDumpRateLimit(t *testing.T) {
	if renderStallDumpCooldown != 10*time.Minute {
		t.Fatalf("renderStallDumpCooldown = %s, want 10m", renderStallDumpCooldown)
	}
	limiter := renderForensicsPIDLimiter{cooldown: renderStallDumpCooldown}
	start := time.Date(2026, 8, 7, 12, 0, 0, 0, time.UTC)
	steps := []struct {
		pid   uint32
		after time.Duration
		want  bool
	}{
		{pid: 100, after: 0, want: true},
		{pid: 100, after: time.Second, want: false},
		{pid: 100, after: renderStallDumpCooldown - time.Millisecond, want: false},
		{pid: 200, after: time.Minute, want: true}, // another browser process
		{pid: 200, after: 2 * time.Minute, want: false},
		{pid: 100, after: renderStallDumpCooldown, want: true},
		{pid: 100, after: renderStallDumpCooldown + time.Minute, want: false},
		{pid: 0, after: time.Hour, want: false}, // no held browser
	}
	for _, step := range steps {
		if got := limiter.claim(step.pid, start.Add(step.after)); got != step.want {
			t.Fatalf("claim(pid %d, +%s) = %v, want %v", step.pid, step.after, got, step.want)
		}
	}
}

// F: a window closed during a stall still ends it, with a fixed outcome.
func TestRenderStallEndsWhenTheWatchdogStops(t *testing.T) {
	h := newRenderWatchHarness(t)
	h.stallTicks()
	h.r.stop()
	end, ended := h.r.stall.takeEnd()
	if !ended || end.how != renderStallEndedStopped {
		t.Fatalf("stall end = %+v (reported %v), want %q", end, ended, renderStallEndedStopped)
	}
}

// 1a: every transition that ends a stall ends its dump job at once, before
// any watchdog report.
func TestRenderStallEndEndsItsDumpJob(t *testing.T) {
	for name, end := range map[string]func(h *renderWatchHarness){
		"pong":        func(h *renderWatchHarness) { h.pong() },
		"navigation":  func(h *renderWatchHarness) { h.r.navigationCommitted(h.now) },
		"replacement": func(h *renderWatchHarness) { h.r.controllerReplaced(h.now) },
		"escalation":  func(h *renderWatchHarness) { h.r.beginEpisode(h.now) },
		"stop":        func(h *renderWatchHarness) { h.r.stop() },
	} {
		t.Run(name, func(t *testing.T) {
			h := newRenderWatchHarness(t)
			h.stallTicks()
			job := newRenderStallJob()
			h.r.stall.job = job
			end(h)
			if job.begin(func() bool { return true }) {
				t.Fatal("the dump job could still begin after its stall ended")
			}
			if ended, ok := h.r.stall.takeEnd(); !ok || ended.job != job {
				t.Fatalf("the stall end does not carry its job: %+v %v", ended, ok)
			}
		})
	}
}
