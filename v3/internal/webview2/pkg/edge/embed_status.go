package edge

import (
	"fmt"
	"time"
)

// Why EmbedWithError's message pump stopped, and how far controller creation
// had got. Untagged and free of Windows dependencies so that the error it
// produces is unit-tested on any host; chromium.go owns the pump and the COM
// callbacks that move the phase forward.

// embedStop is why pumpUntilInited returned.
type embedStop uint8

const (
	embedStopReady embedStop = iota
	embedStopTimeout
	embedStopShuttingDown
	embedStopQuit
	embedStopInitError
)

// embedPhase is how far controller creation had got. It only moves forward.
type embedPhase uint8

const (
	// The environment was requested and its completion has not arrived.
	embedPhaseEnvironmentPending embedPhase = iota
	// The environment completion arrived; the controller was not requested
	// yet, or requesting it failed.
	embedPhaseEnvironmentDone
	// The controller was requested and its completion has not arrived (or
	// arrived and initialization has not finished).
	embedPhaseControllerPending
)

func (p embedPhase) String() string {
	switch p {
	case embedPhaseEnvironmentPending:
		return "environment pending"
	case embedPhaseEnvironmentDone:
		return "environment done"
	case embedPhaseControllerPending:
		return "controller pending"
	}
	return fmt.Sprintf("phase %d", uint8(p))
}

// embedStopError is the error EmbedWithError returns when the pump stops
// without a ready controller. It names the reason, the phase and the elapsed
// time, so that "the user closed the window during a rebuild" can no longer
// be reported as a timeout. initErr is wrapped when the reason is an
// initialization error, so errors.Is still sees it.
func embedStopError(stop embedStop, phase embedPhase, elapsed, timeout time.Duration, initErr error) error {
	where := fmt.Sprintf("phase %s, after %s", phase, elapsed.Round(time.Millisecond))
	switch stop {
	case embedStopReady:
		return nil
	case embedStopTimeout:
		return fmt.Errorf("WebView2 controller did not complete initialization within %s (%s)", timeout, where)
	case embedStopShuttingDown:
		return fmt.Errorf("WebView2 controller initialization abandoned because the instance is shutting down (%s)", where)
	case embedStopQuit:
		return fmt.Errorf("WebView2 controller initialization abandoned because WM_QUIT was received (%s)", where)
	case embedStopInitError:
		return fmt.Errorf("WebView2 controller initialization failed (%s): %w", where, initErr)
	}
	return fmt.Errorf("WebView2 controller initialization stopped for reason %d (%s)", uint8(stop), where)
}
