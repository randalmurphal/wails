package edge

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestEmbedStopError(t *testing.T) {
	cause := errors.New("environment creation failed")
	tests := []struct {
		name  string
		stop  embedStop
		phase embedPhase
		want  []string
	}{
		{"timeout", embedStopTimeout, embedPhaseControllerPending,
			[]string{"did not complete initialization within 1m0s", "phase controller pending", "after 37.25s"}},
		{"shutting down", embedStopShuttingDown, embedPhaseControllerPending,
			[]string{"shutting down", "phase controller pending", "after 37.25s"}},
		{"quit", embedStopQuit, embedPhaseEnvironmentPending,
			[]string{"WM_QUIT", "phase environment pending"}},
		{"init error", embedStopInitError, embedPhaseEnvironmentDone,
			[]string{"initialization failed", "phase environment done", "environment creation failed"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := embedStopError(test.stop, test.phase, 37250*time.Millisecond, time.Minute, cause)
			if err == nil {
				t.Fatal("no error for a pump that stopped without a controller")
			}
			for _, want := range test.want {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("error %q does not contain %q", err, want)
				}
			}
			// Only a timeout may call itself one: that misreport is what
			// this error exists to stop.
			if test.stop != embedStopTimeout && strings.Contains(err.Error(), "within") {
				t.Fatalf("non-timeout stop reported as a timeout: %q", err)
			}
		})
	}
	if err := embedStopError(embedStopInitError, embedPhaseEnvironmentDone, 0, time.Minute, cause); !errors.Is(err, cause) {
		t.Fatal("the initialization error is not wrapped")
	}
	if err := embedStopError(embedStopReady, embedPhaseControllerPending, 0, time.Minute, nil); err != nil {
		t.Fatalf("a ready controller produced an error: %v", err)
	}
}
