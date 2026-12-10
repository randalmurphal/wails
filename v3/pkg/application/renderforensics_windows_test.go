//go:build windows && !server

package application

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// renderCaptureChildEnv marks the test binary as a stand-in WebView2 process
// for TestRenderHangCaptureAgainstChildProcesses: it opens no window and waits
// until its stdin closes.
const renderCaptureChildEnv = "WAILS_RENDER_CAPTURE_CHILD"

// renderForensicsArtifactEnv names a folder that a failing forensics test
// copies its breadcrumb file into, so CI can upload it. Dumps are not copied.
const renderForensicsArtifactEnv = "WAILS_RENDER_FORENSICS_ARTIFACTS"

func TestRenderCaptureChildProcess(t *testing.T) {
	if os.Getenv(renderCaptureChildEnv) != "1" {
		t.Skip("helper process for TestRenderHangCaptureAgainstChildProcesses")
	}
	_, _ = io.Copy(io.Discard, os.Stdin)
}

// startRenderCaptureChild starts the test binary as a windowless child that
// lives until the test ends.
func startRenderCaptureChild(t *testing.T) uint32 {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestRenderCaptureChildProcess$")
	cmd.Env = append(os.Environ(), renderCaptureChildEnv+"=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting a child process to dump: %v", err)
	}
	t.Cleanup(func() {
		_ = stdin.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	return uint32(cmd.Process.Pid)
}

// withRenderForensicsTestApp gives the capture code an application to log
// through, and resets the same-pid skip so each capture dumps again.
func withRenderForensicsTestApp(t *testing.T) {
	t.Helper()
	previous := globalApplication
	globalApplication = &App{Logger: slog.New(slog.NewTextHandler(os.Stderr, nil))}
	t.Cleanup(func() { globalApplication = previous })
	resetRenderForensicsPIDs()
	t.Cleanup(resetRenderForensicsPIDs)
}

func resetRenderForensicsPIDs() {
	renderForensicsPIDs.mu.Lock()
	renderForensicsPIDs.lastDump = nil
	renderForensicsPIDs.mu.Unlock()
}

// readRenderBreadcrumbs returns the breadcrumb log's raw lines and their
// decoded records.
func readRenderBreadcrumbs(t *testing.T, dir string) ([]string, []map[string]any) {
	t.Helper()
	file, err := os.Open(filepath.Join(dir, renderForensicsBreadcrumbFile))
	if err != nil {
		t.Fatalf("breadcrumb log missing: %v", err)
	}
	defer file.Close()
	var lines []string
	var records []map[string]any
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, 64*1024), renderForensicsBreadcrumbMaxBytes)
	for scanner.Scan() {
		var record map[string]any
		if err := json.Unmarshal(scanner.Bytes(), &record); err != nil {
			t.Fatalf("breadcrumb line is not JSON (%v): %s", err, scanner.Text())
		}
		lines = append(lines, scanner.Text())
		records = append(records, record)
	}
	return lines, records
}

// keepRenderBreadcrumbsOnFailure prints the breadcrumb log when the test fails
// and copies it to the folder renderForensicsArtifactEnv names, if any.
func keepRenderBreadcrumbsOnFailure(t *testing.T, dir string) {
	t.Helper()
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		content, err := os.ReadFile(filepath.Join(dir, renderForensicsBreadcrumbFile))
		if err != nil {
			t.Logf("no breadcrumb log to keep: %v", err)
			return
		}
		t.Logf("breadcrumb log:\n%s", content)
		if target := os.Getenv(renderForensicsArtifactEnv); target != "" {
			name := strings.NewReplacer("/", "_", "\\", "_").Replace(t.Name()) + ".jsonl"
			if err := os.MkdirAll(target, 0o755); err == nil {
				_ = os.WriteFile(filepath.Join(target, name), content, 0o600)
			}
		}
	})
}

// requireRenderFields fails, naming the field and printing the record, when a
// record lacks one of keys.
func requireRenderFields(t *testing.T, line string, record map[string]any, keys ...string) {
	t.Helper()
	for _, key := range keys {
		if _, ok := record[key]; !ok {
			t.Errorf("%s record has no %q field: %s", record["event"], key, line)
		}
	}
}

var renderDumpNamePattern = regexp.MustCompile(`^renderer-hang-(\d{8}T\d{6}\.\d{3}Z)-(browser|renderer|gpu)-pid(\d+)\.dmp$`)

// TestRenderHangCaptureAgainstChildProcesses runs the real capture path, the
// one the watchdog's worker goroutine runs, against three windowless child
// processes standing in for the browser, renderer and GPU processes.
func TestRenderHangCaptureAgainstChildProcesses(t *testing.T) {
	withRenderForensicsTestApp(t)
	// A directory name that no timestamp, pid or byte count can contain, so
	// the path check below cannot match by chance (a bare t.TempDir() is
	// named "001").
	const canary = "forensics-canary-dir"
	dir := filepath.Join(t.TempDir(), canary)
	keepRenderBreadcrumbsOnFailure(t, dir)

	captureOnce := func(episode uint64) (browser, renderer, gpu uint32) {
		browser, renderer, gpu = startRenderCaptureChild(t), startRenderCaptureChild(t), startRenderCaptureChild(t)
		processes := []renderForensicsProcess{
			{PID: gpu, Kind: "gpu", Role: renderProcessGPU},
			{PID: renderer, Kind: "renderer", Role: renderProcessRenderer},
			{PID: browser, Kind: "browser", Role: renderProcessBrowser},
		}
		runRenderHangCapture(renderHangCapture{
			dir:        dir,
			episode:    episode,
			window:     1,
			reason:     "test hang",
			browserPID: browser,
			processes:  processes,
			targets:    renderDumpTargets(processes, browser),
			state:      &renderHangState{PingSerial: 9, LastPongSerial: 6, LastPingSentAgeMs: 4000, WindowStyle: "0x16cf0000"},
		})
		// Each capture's stamp has millisecond resolution; keep them apart.
		time.Sleep(5 * time.Millisecond)
		return browser, renderer, gpu
	}

	browser, renderer, gpu := captureOnce(1)

	// The dumps: one per kind, all non-empty, all under the capture's stamp.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	wantPID := map[string]uint32{"browser": browser, "renderer": renderer, "gpu": gpu}
	seenKind := map[string]string{}
	stamps := map[string]bool{}
	for _, entry := range entries {
		if entry.Name() == renderForensicsBreadcrumbFile {
			continue
		}
		match := renderDumpNamePattern.FindStringSubmatch(entry.Name())
		if match == nil {
			t.Errorf("unexpected file in the forensics folder: %s", entry.Name())
			continue
		}
		stamps[match[1]] = true
		if fmt.Sprint(wantPID[match[2]]) != match[3] {
			t.Errorf("%s dump is named for pid %s, want %d", match[2], match[3], wantPID[match[2]])
		}
		info, err := entry.Info()
		if err != nil || info.Size() == 0 {
			t.Errorf("%s dump is empty or unreadable (%v)", entry.Name(), err)
		}
		seenKind[match[2]] = entry.Name()
	}
	for _, kind := range []string{"browser", "renderer", "gpu"} {
		if seenKind[kind] == "" {
			t.Errorf("no %s dump was written; files: %v", kind, entries)
		}
	}
	if len(stamps) != 1 {
		t.Errorf("one capture's dumps carry %d stamps, want 1: %v", len(stamps), stamps)
	}

	// The breadcrumb: one hang record, then a dump record per process,
	// browser first.
	lines, records := readRenderBreadcrumbs(t, dir)
	if len(records) != 4 {
		t.Fatalf("breadcrumb has %d records after one capture, want hang + 3 dumps", len(records))
	}
	hang := records[0]
	if hang["event"] != renderForensicsEventHang {
		t.Fatalf("first record is %v, want the hang record: %s", hang["event"], lines[0])
	}
	requireRenderFields(t, lines[0], hang, "ts", "event", "episode", "window", "reason", "browserPid", "processes",
		"dumpTargets", "pingSerial", "lastPongSerial", "lastPongAgeMs", "lastPingSentAgeMs", "nonPongStreak",
		"hostSuspended", "rebuildInFlight", "attempts", "windowStyle", "minimized", "maximized", "visible", "focused")
	if want := fmt.Sprintf("%d %d %d", browser, renderer, gpu); hang["dumpTargets"] != want {
		t.Errorf("dumpTargets = %v, want %q (browser first, then renderer, then GPU)", hang["dumpTargets"], want)
	}
	for i, kind := range []string{"browser", "renderer", "gpu"} {
		line, record := lines[i+1], records[i+1]
		requireRenderFields(t, line, record, "ts", "event", "episode", "window", "pid", "kind", "file", "result", "bytes")
		if record["event"] != renderForensicsEventDump || record["kind"] != kind {
			t.Errorf("dump record %d is %v/%v, want dump/%s: %s", i+1, record["event"], record["kind"], kind, line)
		}
		if record["result"] != renderForensicsResultOK {
			t.Errorf("%s dump result is %v, want ok: %s", kind, record["result"], line)
		}
		if record["file"] != seenKind[kind] {
			t.Errorf("%s dump record names %v, want the file on disk %q", kind, record["file"], seenKind[kind])
		}
		if info, err := os.Stat(filepath.Join(dir, seenKind[kind])); err == nil && record["bytes"] != float64(info.Size()) {
			t.Errorf("%s dump record says %v bytes, the file has %d", kind, record["bytes"], info.Size())
		}
	}

	// Three more captures: retention keeps the newest three, each whole.
	for episode := uint64(2); episode <= 4; episode++ {
		resetRenderForensicsPIDs()
		captureOnce(episode)
	}
	entries, err = os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	stamps = map[string]bool{}
	dumps := 0
	for _, entry := range entries {
		if match := renderDumpNamePattern.FindStringSubmatch(entry.Name()); match != nil {
			stamps[match[1]] = true
			dumps++
			if entry.Name() == seenKind["browser"] || entry.Name() == seenKind["renderer"] || entry.Name() == seenKind["gpu"] {
				t.Errorf("the first capture's dump %s survived a fourth capture", entry.Name())
			}
		}
	}
	if len(stamps) != renderForensicsDumpKeep || dumps != 3*renderForensicsDumpKeep {
		t.Errorf("after 4 captures: %d dumps under %d stamps, want %d under %d",
			dumps, len(stamps), 3*renderForensicsDumpKeep, renderForensicsDumpKeep)
	}

	// Nothing in the breadcrumb may name a path.
	lines, _ = readRenderBreadcrumbs(t, dir)
	for _, line := range lines {
		for _, forbidden := range []string{dir, canary, `\\`, "/"} {
			if strings.Contains(line, forbidden) {
				t.Errorf("breadcrumb line contains %q: %s", forbidden, line)
			}
		}
	}
}

// A second capture of the same processes within the cooldown writes no dump:
// two windows declaring a hang at once must not dump one process twice.
func TestRenderHangCaptureSkipsARecentlyDumpedProcess(t *testing.T) {
	withRenderForensicsTestApp(t)
	dir := t.TempDir()
	keepRenderBreadcrumbsOnFailure(t, dir)
	pid := startRenderCaptureChild(t)
	processes := []renderForensicsProcess{{PID: pid, Kind: "renderer", Role: renderProcessRenderer}}
	capture := renderHangCapture{dir: dir, window: 1, reason: "test hang", processes: processes, targets: processes}
	for episode := uint64(1); episode <= 2; episode++ {
		capture.episode = episode
		runRenderHangCapture(capture)
		time.Sleep(5 * time.Millisecond)
	}
	lines, records := readRenderBreadcrumbs(t, dir)
	dumps := 0
	for _, record := range records {
		if record["event"] == renderForensicsEventDump {
			dumps++
		}
	}
	if dumps != 1 {
		t.Errorf("two captures of one pid within the cooldown wrote %d dump records, want 1:\n%s", dumps, strings.Join(lines, "\n"))
	}
}
