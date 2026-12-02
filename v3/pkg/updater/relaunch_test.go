package updater

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestLaunchArgumentsRoundTrip(t *testing.T) {
	for _, args := range [][]string{nil, {}, {""}, {"--connect", "gpu", "--config-root", "/a b/雪", "", "quote'\"line\n", string([]byte{0xff, 'x'})}} {
		got, err := decodeLaunchArgs(encodeLaunchArgs(args))
		if err != nil || !slices.Equal(got, args) {
			t.Fatalf("argument round trip failed: %v", err)
		}
	}
	for _, raw := range []string{"!", "YQ=="} {
		if _, err := decodeLaunchArgs(raw); err == nil {
			t.Fatal("malformed launch state accepted")
		}
	}
}

func TestRelaunchCommandPreservesArgvOnEveryPlatform(t *testing.T) {
	args := []string{"--connect", "gpu with spaces", "--config-root", "/a'\"b", ""}
	for _, platform := range []string{"darwin", "linux", "windows"} {
		for _, path := range []string{"/Applications/My App.app", "/opt/My App/bin/app"} {
			want := append([]string{path}, args...)
			if platform == "darwin" && strings.HasSuffix(path, ".app") {
				want = append([]string{"open", "-n", path, "--args"}, args...)
			}
			if got := relaunchCommand(path, args, platform).Args; !reflect.DeepEqual(got, want) {
				t.Fatalf("%s argv mismatch: %v", platform, got)
			}
		}
	}
	if got := relaunchCommand("/Applications/My App.app", nil, "darwin").Args; !reflect.DeepEqual(got, []string{"open", "-n", "/Applications/My App.app"}) {
		t.Fatalf("argument-free bundle launch: %v", got)
	}
}

func TestHelperClearsLaunchMetadataEvenBeforeAFailedSwap(t *testing.T) {
	keys := []string{envHelperMode, envHelperTarget, envHelperNew, envHelperPID, envHelperLog, envHelperReady, envHelperArgs}
	for _, key := range keys {
		t.Setenv(key, "fixture")
	}
	if code := runHelperSwap(t.TempDir()+"/missing", "", 0, "", instantWaiter, &fakeLauncher{}); code != 10 {
		t.Fatalf("unexpected failure code %d", code)
	}
	for _, key := range keys {
		if os.Getenv(key) != "" {
			t.Errorf("helper metadata %s survived failure", key)
		}
	}
}

func TestConfigRefusesNULArguments(t *testing.T) {
	cfg := Config{CurrentVersion: "1.0.0", RelaunchArgs: []string{"x\x00y"}}
	if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "NUL") {
		t.Fatalf("NUL argument validation: %v", err)
	}
}

func TestOSLauncherChildRecordsArgv(t *testing.T) {
	outPath := os.Getenv("WAILS_TEST_RELAUNCH_ARGV_OUT")
	if outPath == "" {
		return
	}
	// Strip the leading test-filter flag we used to invoke this helper test.
	var captured []string
	if idx := slices.Index(os.Args, "--"); idx >= 0 {
		captured = os.Args[idx+1:]
	}
	data, err := json.Marshal(captured)
	if err != nil {
		t.Fatal(err)
	}
	tmp := outPath + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, outPath); err != nil {
		t.Fatal(err)
	}
}

func TestOSLauncherDeliversExactArgvToChildProcess(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	outPath := filepath.Join(t.TempDir(), "argv.json")
	t.Setenv("WAILS_TEST_RELAUNCH_ARGV_OUT", outPath)

	want := []string{"--connect", "gpu with spaces", "--config-root", "/a b/雪", ""}
	launchArgs := append([]string{"-test.run=^TestOSLauncherChildRecordsArgv$", "--"}, want...)
	if err := (osLauncher{args: launchArgs}).launch(self); err != nil {
		t.Fatalf("osLauncher.launch: %v", err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(outPath)
		if err == nil {
			var got []string
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Fatalf("unmarshal child argv: %v", err)
			}
			if !slices.Equal(got, want) {
				t.Fatalf("child received argv %q, want %q", got, want)
			}
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatal("relaunched child process did not record its argv within timeout")
}

func TestDiscardStagingRemovesUnclaimedDirUpdatesStateAndRetriesFailures(t *testing.T) {
	u := New(nil)
	parent := t.TempDir()
	stageDir := filepath.Join(parent, "wails-update-stage")
	if err := os.MkdirAll(stageDir, 0o755); err != nil {
		t.Fatal(err)
	}
	payload := filepath.Join(stageDir, "app.bin")
	if err := os.WriteFile(payload, []byte("payload"), 0o600); err != nil {
		t.Fatal(err)
	}

	u.mu.Lock()
	u.stagingDir = stageDir
	u.resolved = payload
	u.pending = &Release{Version: "2.0.0"}
	u.state = StateReady
	u.restarting = true
	u.mu.Unlock()

	if err := u.DiscardStaging(); err != ErrRestartPending {
		t.Fatalf("DiscardStaging during restart = %v, want ErrRestartPending", err)
	}
	if _, err := os.Stat(payload); err != nil {
		t.Fatalf("DiscardStaging removed payload owned by helper: %v", err)
	}
	if got := u.State(); got != StateReady {
		t.Fatalf("state during helper restart = %s, want %s", got, StateReady)
	}

	u.reclaimStaging(stageDir)

	// Make removal fail on Unix (non-root) by removing write permission on
	// stageDir so os.RemoveAll cannot unlink payload; verify error is returned,
	// Restart is disabled, state leaves Ready, and stagingDir is retained for retry.
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		if err := os.Chmod(stageDir, 0o500); err == nil {
			t.Cleanup(func() { _ = os.Chmod(stageDir, 0o700) })
			if err := u.DiscardStaging(); err == nil {
				t.Fatal("DiscardStaging succeeded despite unwritable staging dir")
			}
			if got := u.DownloadedPath(); got != "" {
				t.Fatalf("DownloadedPath after failed discard = %q, want empty", got)
			}
			if got := u.State(); got != StateAvailable {
				t.Fatalf("state after failed discard = %s, want %s", got, StateAvailable)
			}
			if err := os.Chmod(stageDir, 0o700); err != nil {
				t.Fatal(err)
			}
		}
	}

	// Retry succeeds, removes the directory, and leaves StateAvailable (not Ready).
	if err := u.DiscardStaging(); err != nil {
		t.Fatalf("DiscardStaging retry = %v, want nil", err)
	}
	if _, err := os.Stat(stageDir); !os.IsNotExist(err) {
		t.Fatalf("staging dir still exists after DiscardStaging: err=%v", err)
	}
	if got := u.DownloadedPath(); got != "" {
		t.Fatalf("DownloadedPath after DiscardStaging = %q, want empty", got)
	}
	if got := u.State(); got != StateAvailable {
		t.Fatalf("state after DiscardStaging = %s, want %s", got, StateAvailable)
	}
}

type sizingStubWindow struct {
	w, h int
}

func (s *sizingStubWindow) EmitEvent(string, ...any) bool { return true }
func (s *sizingStubWindow) Show()                         {}
func (s *sizingStubWindow) Close()                        {}
func (s *sizingStubWindow) SetSize(w, h int)              { s.w, s.h = w, h }

func TestFailWithCleanupRetainsUnremovableStagingDirWithoutExposingPayload(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("directory chmod 0500 read-only guard requires non-root Unix")
	}
	stageDir := t.TempDir()
	payload := filepath.Join(stageDir, "app.bin")
	if err := os.WriteFile(payload, []byte("payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(stageDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(stageDir, 0o700) })

	u := New(nil)
	win := &sizingStubWindow{w: availableWidth, h: availableHeight}
	u.sessMu.Lock()
	u.session = &windowSession{handle: win}
	u.sessMu.Unlock()

	err := u.failWithCleanup(StageInstall, "github", stageDir, context.Canceled)
	if !errors.Is(err, context.Canceled) || !errors.Is(err, os.ErrPermission) {
		t.Fatalf("failWithCleanup error = %v, want errors.Is(context.Canceled) and errors.Is(os.ErrPermission)", err)
	}
	if win.w != upToDateWidth || win.h != upToDateHeight {
		t.Fatalf("error window size = %dx%d, want compact %dx%d", win.w, win.h, upToDateWidth, upToDateHeight)
	}
	if got := u.DownloadedPath(); got != "" {
		t.Fatalf("DownloadedPath after failed cleanup = %q, want empty", got)
	}
	if got := u.State(); got != StateError {
		t.Fatalf("state after failed cleanup = %s, want %s", got, StateError)
	}
	if err := u.DiscardStaging(); err == nil {
		t.Fatal("DiscardStaging succeeded while staging dir was still read-only")
	}

	if err := os.Chmod(stageDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := u.DiscardStaging(); err != nil {
		t.Fatalf("DiscardStaging retry after unlock = %v, want nil", err)
	}
	if _, err := os.Stat(stageDir); !os.IsNotExist(err) {
		t.Fatalf("staging dir still exists after DiscardStaging retry: err=%v", err)
	}
}
