package updater_test

import (
	"context"
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wailsapp/wails/v3/pkg/updater"
)

// TestRestartRelaunchHelperChild is invoked by TestRestartCarriesTheConfiguredLaunchArguments
// as the spawned helper subprocess. It writes the real readiness file and persists
// the received WAILS_UPDATER_HELPER_ARGS to a test-owned output file before exiting.
func TestRestartRelaunchHelperChild(t *testing.T) {
	capturePath := os.Getenv("WAILS_TEST_RELAUNCH_CAPTURE")
	if capturePath == "" {
		return
	}
	argsRaw := os.Getenv("WAILS_UPDATER_HELPER_ARGS")
	tmp := capturePath + ".tmp"
	if err := os.WriteFile(tmp, []byte(argsRaw), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, capturePath); err != nil {
		t.Fatal(err)
	}
	if readyPath := os.Getenv("WAILS_UPDATER_HELPER_READY"); readyPath != "" {
		if err := os.WriteFile(readyPath, []byte("ready"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRestartCarriesTheConfiguredLaunchArguments(t *testing.T) {
	original := []string{"--connect", "gpu", "--config-root", "/a b/雪", ""}
	for _, tc := range []struct {
		name     string
		override []string
	}{
		{"original", nil},
		{"normalized", []string{"--frontend", "--config-root", "/a b"}},
		{"cleared", []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			capturePath := filepath.Join(t.TempDir(), "captured-args")
			t.Setenv("WAILS_TEST_RELAUNCH_CAPTURE", capturePath)
			t.Cleanup(updater.SetSelfExecutableForTest(os.Executable))
			t.Cleanup(updater.SetSelfArgumentsForTest(func() []string { return original }))
			t.Cleanup(updater.SetNewDetachedCommandForTest(func(path string) *exec.Cmd {
				return exec.Command(path, "-test.run=^TestRestartRelaunchHelperChild$")
			}))

			body := []byte("payload")
			provider := &fakeProvider{
				name: "p",
				body: body,
				rel: &updater.Release{
					Version:  "2.0.0",
					Artifact: updater.Artifact{Filename: "app.bin", Size: int64(len(body))},
				},
			}
			host := &fakeHost{}
			u := updater.New(host)
			want := slices.Clone(original)
			if tc.override != nil {
				want = slices.Clone(tc.override)
			}
			if err := u.Init(updater.Config{
				CurrentVersion:     "1.0.0",
				Providers:          []updater.Provider{provider},
				RelaunchArgs:       tc.override,
				HelperReadyTimeout: 5 * time.Second,
			}); err != nil {
				t.Fatal(err)
			}
			// Init must own its argument snapshot, not a caller's mutable slice.
			if len(tc.override) > 0 {
				tc.override[0] = "mutated"
			}
			if _, err := u.Check(context.Background()); err != nil {
				t.Fatal(err)
			}
			if err := u.DownloadAndInstall(context.Background()); err != nil {
				t.Fatal(err)
			}
			stagingDir := filepath.Dir(u.DownloadedPath())
			t.Cleanup(func() { _ = os.RemoveAll(stagingDir) })

			if err := u.Restart(context.Background()); err != nil {
				t.Fatal(err)
			}

			rawBytes, err := os.ReadFile(capturePath)
			if err != nil {
				t.Fatalf("read captured helper args: %v", err)
			}
			raw := string(rawBytes)
			var got []string
			if raw != "" {
				decoded, err := base64.StdEncoding.DecodeString(raw)
				if err != nil || len(decoded) == 0 || decoded[len(decoded)-1] != 0 {
					t.Fatal("invalid helper launch metadata")
				}
				got = strings.Split(string(decoded[:len(decoded)-1]), "\x00")
			}
			if !slices.Equal(got, want) {
				t.Fatalf("relaunch lost arguments: got %q, want %q", got, want)
			}
		})
	}
}
