//go:build windows && !server

package application

import "testing"

// TestRenderWatchdogRebuildBudget walks the shared attempt budget through a
// watchdog termination for each number of earlier attempts. The episode's
// charge pays for the rebuild that the termination claims, so that rebuild
// charges nothing; every failed setup after it charges one more attempt, as
// rebuildWebViewWithReason does. Each walk ends in at least one rebuild or
// in a stated terminal state.
func TestRenderWatchdogRebuildBudget(t *testing.T) {
	for prior, want := range map[int]struct {
		episode bool
		setups  int
	}{
		0: {true, 3}, // the claimed rebuild, then two retries
		1: {true, 2}, // the claimed rebuild, then one retry
		2: {true, 1}, // the claimed rebuild only; a failure gives up
		3: {false, 0},
	} {
		w := &windowsWebviewWindow{webviewRecoveryAttempts: prior}
		episode := w.beginWebviewRecovery()
		setups := 0
		if episode {
			setups++
			for w.beginWebviewRecovery() {
				setups++
			}
		}
		if episode != want.episode || setups != want.setups {
			t.Errorf("%d earlier attempts: episode opened %v, %d setups; want %v and %d",
				prior, episode, setups, want.episode, want.setups)
		}
	}
}
