package application

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestRenderForensicsClaimCapture(t *testing.T) {
	base := time.Date(2026, 8, 18, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name    string
		dir     string
		before  renderForensicsState
		episode uint64
		want    bool
	}{
		{
			name:    "disabled when no directory is configured",
			dir:     "",
			episode: 1,
			want:    false,
		},
		{
			name:    "first episode is claimed",
			dir:     `C:\forensics`,
			episode: 1,
			want:    true,
		},
		{
			name:    "episode zero is never claimed",
			dir:     `C:\forensics`,
			episode: 0,
			want:    false,
		},
		{
			name:    "the same episode is not claimed twice",
			dir:     `C:\forensics`,
			before:  renderForensicsState{lastEpisode: 4, open: true},
			episode: 4,
			want:    false,
		},
		{
			name:    "a stale episode number is refused",
			dir:     `C:\forensics`,
			before:  renderForensicsState{lastEpisode: 7},
			episode: 3,
			want:    false,
		},
		{
			name:    "the next episode is claimed after the previous closed",
			dir:     `C:\forensics`,
			before:  renderForensicsState{lastEpisode: 4},
			episode: 5,
			want:    true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			state := test.before
			if got := state.claimCapture(test.dir, test.episode, base); got != test.want {
				t.Fatalf("claimCapture = %v, want %v", got, test.want)
			}
			if test.want && state.lastEpisode != test.episode {
				t.Fatalf("lastEpisode = %d, want %d", state.lastEpisode, test.episode)
			}
			if test.want && !state.open {
				t.Fatal("a claimed capture must leave the episode open")
			}
		})
	}
}

func TestRenderForensicsCloseCapture(t *testing.T) {
	base := time.Date(2026, 8, 18, 12, 0, 0, 0, time.UTC)

	t.Run("reports the episode duration once", func(t *testing.T) {
		var state renderForensicsState
		if !state.claimCapture(`C:\forensics`, 2, base) {
			t.Fatal("claimCapture refused a fresh episode")
		}
		duration, ok := state.closeCapture(2, base.Add(7*time.Second))
		if !ok {
			t.Fatal("closeCapture refused the open episode")
		}
		if duration != 7*time.Second {
			t.Fatalf("duration = %v, want 7s", duration)
		}
		// endRenderRecovery is called by several unrelated paths; only the
		// first may produce a record.
		if _, ok := state.closeCapture(2, base.Add(9*time.Second)); ok {
			t.Fatal("closeCapture reported the same episode twice")
		}
	})

	t.Run("refuses an episode that was never captured", func(t *testing.T) {
		var state renderForensicsState
		if _, ok := state.closeCapture(1, base); ok {
			t.Fatal("closeCapture accepted an uncaptured episode")
		}
	})

	t.Run("refuses a different episode", func(t *testing.T) {
		var state renderForensicsState
		state.claimCapture(`C:\forensics`, 3, base)
		if _, ok := state.closeCapture(2, base.Add(time.Second)); ok {
			t.Fatal("closeCapture accepted a mismatched episode")
		}
	})

	t.Run("clamps a backwards clock step to zero", func(t *testing.T) {
		var state renderForensicsState
		state.claimCapture(`C:\forensics`, 1, base)
		duration, ok := state.closeCapture(1, base.Add(-time.Minute))
		if !ok {
			t.Fatal("closeCapture refused the open episode")
		}
		if duration != 0 {
			t.Fatalf("duration = %v, want 0", duration)
		}
	})
}

func TestRenderDumpTargets(t *testing.T) {
	processes := []renderForensicsProcess{
		{PID: 100, Kind: "browser", Role: renderProcessBrowser},
		{PID: 200, Kind: "renderer", Role: renderProcessRenderer},
		{PID: 300, Kind: "gpu", Role: renderProcessGPU},
		{PID: 400, Kind: "renderer", Role: renderProcessRenderer},
		{PID: 500, Kind: "utility"},
	}
	pids := func(targets []renderForensicsProcess) string {
		return renderPIDList(targets)
	}
	// Renderers first, then the browser, then the GPU; utility left out. The
	// controller-reported browser id is not added when enumeration already
	// listed a browser.
	if got, want := pids(renderDumpTargets(processes, 100)), "200 400 100 300"; got != want {
		t.Fatalf("renderDumpTargets = %q, want %q", got, want)
	}
	if got := renderDumpTargets(nil, 0); got != nil {
		t.Fatalf("renderDumpTargets(nil, 0) = %+v, want nil", got)
	}
	// Enumeration unavailable: the controller-reported browser id is still
	// dumped, under the browser kind.
	fallback := renderDumpTargets(nil, 77)
	if len(fallback) != 1 || fallback[0].PID != 77 || fallback[0].Kind != "browser" || fallback[0].Role != renderProcessBrowser {
		t.Fatalf("renderDumpTargets(nil, 77) = %+v, want the browser fallback", fallback)
	}
	if got := renderDumpTargets([]renderForensicsProcess{{PID: 1, Kind: "utility"}}, 0); got != nil {
		t.Fatalf("renderDumpTargets with only a utility process = %+v, want nil", got)
	}
}

func TestRenderProcessSummary(t *testing.T) {
	processes := []renderForensicsProcess{
		{PID: 100, Kind: "browser", Role: renderProcessBrowser},
		{PID: 200, Kind: "renderer", Role: renderProcessRenderer},
		{PID: 300, Kind: "gpu", Role: renderProcessGPU},
	}
	if got, want := renderProcessSummary(processes), "browser:100 renderer:200 gpu:300"; got != want {
		t.Fatalf("renderProcessSummary = %q, want %q", got, want)
	}
	if got := renderProcessSummary(nil); got != "" {
		t.Fatalf("renderProcessSummary(nil) = %q, want empty", got)
	}
	if got, want := renderPIDList(processes), "100 200 300"; got != want {
		t.Fatalf("renderPIDList = %q, want %q", got, want)
	}
	if got := renderPIDList(nil); got != "" {
		t.Fatalf("renderPIDList(nil) = %q, want empty", got)
	}
}

func TestRenderDumpFileNameAndRecognition(t *testing.T) {
	stamp := time.Date(2026, 8, 18, 17, 4, 5, 123000000, time.UTC)
	name := renderDumpFileName(stamp, "browser", 4242)
	if want := "renderer-hang-20260818T170405.123Z-browser-pid4242.dmp"; name != want {
		t.Fatalf("renderDumpFileName = %q, want %q", name, want)
	}
	if !isRenderDumpFile(name) {
		t.Fatalf("isRenderDumpFile(%q) = false, want true", name)
	}
	// Retention must never touch anything this package did not write.
	for _, other := range []string{
		"render-hang-breadcrumbs.jsonl",
		"renderer-hang-.dmp",
		"crash.dmp",
		"renderer-hang-20260818T170405.123Z-pid1.dmp.tmp",
		"",
	} {
		if isRenderDumpFile(other) {
			t.Fatalf("isRenderDumpFile(%q) = true, want false", other)
		}
	}
	// A local-zone timestamp must still produce a UTC name.
	local := stamp.In(time.FixedZone("UTC+5", 5*3600))
	if got := renderDumpFileName(local, "browser", 4242); got != name {
		t.Fatalf("renderDumpFileName is not UTC-normalised: %q vs %q", got, name)
	}
}

func TestRenderDumpsToEvict(t *testing.T) {
	at := func(minute int) time.Time {
		return time.Date(2026, 8, 18, 12, minute, 0, 0, time.UTC)
	}

	tests := []struct {
		name  string
		files []renderDumpFile
		keep  int
		want  []string
	}{
		{
			name: "nothing to do under the bound",
			files: []renderDumpFile{
				{Name: "b.dmp", ModTime: at(2)},
				{Name: "a.dmp", ModTime: at(1)},
			},
			keep: 3,
		},
		{
			name: "nothing to do exactly at the bound",
			files: []renderDumpFile{
				{Name: "a.dmp", ModTime: at(1)},
				{Name: "b.dmp", ModTime: at(2)},
				{Name: "c.dmp", ModTime: at(3)},
			},
			keep: 3,
		},
		{
			name: "oldest first, newest kept",
			files: []renderDumpFile{
				{Name: "c.dmp", ModTime: at(3)},
				{Name: "a.dmp", ModTime: at(1)},
				{Name: "e.dmp", ModTime: at(5)},
				{Name: "b.dmp", ModTime: at(2)},
				{Name: "d.dmp", ModTime: at(4)},
			},
			keep: 3,
			want: []string{"a.dmp", "b.dmp"},
		},
		{
			name: "equal mtimes break on name for determinism",
			files: []renderDumpFile{
				{Name: "z.dmp", ModTime: at(1)},
				{Name: "a.dmp", ModTime: at(1)},
				{Name: "m.dmp", ModTime: at(1)},
			},
			keep: 1,
			want: []string{"a.dmp", "m.dmp"},
		},
		{
			name: "keep zero evicts everything",
			files: []renderDumpFile{
				{Name: "a.dmp", ModTime: at(1)},
			},
			keep: 0,
			want: []string{"a.dmp"},
		},
		{
			name: "a negative bound is treated as zero",
			files: []renderDumpFile{
				{Name: "a.dmp", ModTime: at(1)},
			},
			keep: -2,
			want: []string{"a.dmp"},
		},
		{
			name: "empty directory",
			keep: 3,
		},
		{
			// One capture writes several dumps. Counting files would let the
			// newest capture's three dumps evict the whole previous capture.
			name: "retention counts captures, not files",
			files: []renderDumpFile{
				{Name: "renderer-hang-20260818T120100.000Z-renderer-pid2.dmp", ModTime: at(1)},
				{Name: "renderer-hang-20260818T120100.000Z-browser-pid1.dmp", ModTime: at(1)},
				{Name: "renderer-hang-20260818T120100.000Z-gpu-pid3.dmp", ModTime: at(1)},
				{Name: "renderer-hang-20260818T120200.000Z-renderer-pid5.dmp", ModTime: at(2)},
				{Name: "renderer-hang-20260818T120200.000Z-browser-pid4.dmp", ModTime: at(2)},
				{Name: "renderer-hang-20260818T120200.000Z-gpu-pid6.dmp", ModTime: at(2)},
			},
			keep: 2,
		},
		{
			name: "the oldest capture goes whole, including an older-format name",
			files: []renderDumpFile{
				{Name: "renderer-hang-20260818T120300.000Z-browser-pid7.dmp", ModTime: at(3)},
				{Name: "renderer-hang-20260818T120100.000Z-pid2.dmp", ModTime: at(1)},
				{Name: "renderer-hang-20260818T120200.000Z-renderer-pid5.dmp", ModTime: at(2)},
				{Name: "renderer-hang-20260818T120200.000Z-browser-pid4-2.dmp", ModTime: at(2)},
				{Name: "renderer-hang-20260818T120100.000Z-gpu-pid3.dmp", ModTime: at(1)},
			},
			keep: 2,
			want: []string{
				"renderer-hang-20260818T120100.000Z-gpu-pid3.dmp",
				"renderer-hang-20260818T120100.000Z-pid2.dmp",
			},
		},
		{
			// A capture whose last dump landed late is as new as that dump.
			name: "a capture's age is its newest file",
			files: []renderDumpFile{
				{Name: "renderer-hang-20260818T120100.000Z-renderer-pid2.dmp", ModTime: at(1)},
				{Name: "renderer-hang-20260818T120100.000Z-browser-pid1.dmp", ModTime: at(9)},
				{Name: "renderer-hang-20260818T120200.000Z-renderer-pid5.dmp", ModTime: at(2)},
			},
			keep: 1,
			want: []string{"renderer-hang-20260818T120200.000Z-renderer-pid5.dmp"},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			input := make([]renderDumpFile, len(test.files))
			copy(input, test.files)
			got := renderDumpsToEvict(input, test.keep)
			if strings.Join(got, ",") != strings.Join(test.want, ",") {
				t.Fatalf("renderDumpsToEvict = %v, want %v", got, test.want)
			}
			for i := range input {
				if input[i] != test.files[i] {
					t.Fatal("renderDumpsToEvict reordered its input")
				}
			}
		})
	}
}

func TestTrimRenderBreadcrumbs(t *testing.T) {
	t.Run("under the cap is left alone", func(t *testing.T) {
		content := []byte("a\nb\nc\n")
		got, changed := trimRenderBreadcrumbs(content, 1024)
		if changed {
			t.Fatal("trimmed a log that was under the cap")
		}
		if string(got) != string(content) {
			t.Fatalf("content changed: %q", got)
		}
	})

	t.Run("exactly at the cap is left alone", func(t *testing.T) {
		content := []byte("abcde\n")
		if _, changed := trimRenderBreadcrumbs(content, len(content)); changed {
			t.Fatal("trimmed a log that was exactly at the cap")
		}
	})

	t.Run("keeps the newest half on a record boundary", func(t *testing.T) {
		content := []byte("one\ntwo\nthree\nfour\nfive\n")
		got, changed := trimRenderBreadcrumbs(content, 10)
		if !changed {
			t.Fatal("did not trim an over-cap log")
		}
		if len(got) >= len(content) {
			t.Fatalf("trim did not shrink the log: %q", got)
		}
		if len(got) > 0 && got[len(got)-1] != '\n' {
			t.Fatalf("trimmed log does not end on a record boundary: %q", got)
		}
		for _, record := range strings.Split(strings.TrimSuffix(string(got), "\n"), "\n") {
			if record == "" {
				t.Fatalf("trimmed log has an empty record: %q", got)
			}
		}
		if !strings.HasSuffix(string(got), "five\n") {
			t.Fatalf("trim dropped the newest records: %q", got)
		}
		if strings.Contains(string(got), "one") {
			t.Fatalf("trim kept the oldest record: %q", got)
		}
	})

	t.Run("a pathological single record is dropped rather than truncated", func(t *testing.T) {
		content := []byte(strings.Repeat("x", 100))
		got, changed := trimRenderBreadcrumbs(content, 10)
		if !changed {
			t.Fatal("did not trim an over-cap log")
		}
		if len(got) != 0 {
			t.Fatalf("kept a partial record: %q", got)
		}
	})

	t.Run("a non-positive cap disables trimming", func(t *testing.T) {
		content := []byte("one\ntwo\n")
		if _, changed := trimRenderBreadcrumbs(content, 0); changed {
			t.Fatal("trimmed with a zero cap")
		}
	})
}

func TestRenderForensicsLine(t *testing.T) {
	record := renderForensicsRecord{
		Timestamp:      "2026-08-18T17:04:05.123456789Z",
		Event:          renderForensicsEventHang,
		Episode:        2,
		Window:         1,
		Reason:         "renderer ran no script for 20s",
		RuntimeVersion: "150.0.3296.83",
		BrowserPID:     1234,
		Processes:      "browser:1234 renderer:5678",
		DumpTargets:    "5678",
		renderHangState: &renderHangState{
			PingSerial:        9,
			LastPongSerial:    6,
			LastPingSentAgeMs: -1,
			WindowStyle:       "0x16cf0000",
			WebviewSuspended:  "false",
			MemoryTargetLevel: "hr=0x80004002",
			ControllerVisible: "unavailable",
		},
	}
	line, err := renderForensicsLine(record)
	if err != nil {
		t.Fatalf("renderForensicsLine: %v", err)
	}
	if line[len(line)-1] != '\n' {
		t.Fatal("breadcrumb line is not newline terminated")
	}
	// One flat object per line: a support engineer greps this.
	var decoded map[string]any
	if err := json.Unmarshal(line, &decoded); err != nil {
		t.Fatalf("breadcrumb line is not valid JSON: %v", err)
	}
	for key, value := range decoded {
		switch value.(type) {
		case map[string]any, []any:
			t.Fatalf("breadcrumb field %q is nested; the schema must stay flat", key)
		}
	}
	for _, key := range []string{"ts", "event", "episode", "window", "reason", "runtimeVersion", "browserPid", "processes", "dumpTargets",
		"pingSerial", "lastPongSerial", "lastPongAgeMs", "lastPingSentAgeMs", "nonPongStreak", "hostSuspended",
		"rebuildInFlight", "recoveryPending", "attempts", "windowStyle", "minimized", "maximized", "visible",
		"focused", "clientWidth", "clientHeight", "webviewSuspended", "memoryTargetLevel", "controllerVisible"} {
		if _, ok := decoded[key]; !ok {
			t.Fatalf("breadcrumb is missing %q: %s", key, line)
		}
	}
	// Fields belonging to other event shapes must not appear.
	for _, key := range []string{"pid", "file", "result", "bytes", "outcome", "durationMs", "error"} {
		if _, ok := decoded[key]; ok {
			t.Fatalf("hang breadcrumb carries %q, which belongs to another event: %s", key, line)
		}
	}

	// Without a snapshot (every event but the hang) none of its fields appear.
	dumpLine, err := renderForensicsLine(renderForensicsRecord{Event: renderForensicsEventDump, PID: 5678, File: "x.dmp"})
	if err != nil {
		t.Fatalf("renderForensicsLine: %v", err)
	}
	var dump map[string]any
	if err := json.Unmarshal(dumpLine, &dump); err != nil {
		t.Fatalf("dump line is not valid JSON: %v", err)
	}
	for _, key := range []string{"pingSerial", "windowStyle", "attempts", "webviewSuspended"} {
		if _, ok := dump[key]; ok {
			t.Fatalf("dump breadcrumb carries snapshot field %q: %s", key, dumpLine)
		}
	}
}

func TestRenderErrorCodeAndProbeResult(t *testing.T) {
	if got := renderErrorCode(nil); got != "" {
		t.Fatalf("renderErrorCode(nil) = %q, want empty", got)
	}
	// An HRESULT survives wrapping and is rendered as a number.
	wrapped := fmt.Errorf("OpenProcess(1): %w", syscall.Errno(0x80070005))
	if got, want := renderErrorCode(wrapped), "0x80070005"; got != want {
		t.Fatalf("renderErrorCode(HRESULT) = %q, want %q", got, want)
	}
	// Anything else is reduced to a fixed word: an os error carries a path,
	// and the text of an error must never reach the record.
	pathErr := errors.New("open C:\\some\\dir\\file.dmp: denied")
	if got := renderErrorCode(pathErr); got != "unavailable" {
		t.Fatalf("renderErrorCode(text error) = %q, want unavailable", got)
	}
	if got := renderResultCode(nil); got != "ok" {
		t.Fatalf("renderResultCode(nil) = %q, want ok", got)
	}
	if got, want := renderResultCode(syscall.Errno(0x80004004)), "0x80004004"; got != want {
		t.Fatalf("renderResultCode(HRESULT) = %q, want %q", got, want)
	}
	if got := renderProbeResult("true", nil); got != "true" {
		t.Fatalf("renderProbeResult(ok) = %q, want the value", got)
	}
	if got, want := renderProbeResult("ignored", syscall.Errno(0x8007139f)), "hr=0x8007139f"; got != want {
		t.Fatalf("renderProbeResult(HRESULT) = %q, want %q", got, want)
	}
	if got := renderProbeResult("ignored", errors.New("webview not ready")); got != "unavailable" {
		t.Fatalf("renderProbeResult(not ready) = %q, want unavailable", got)
	}
}

func TestRenderForensicsPIDLimiterCoalescesConcurrentWindows(t *testing.T) {
	limiter := renderForensicsPIDLimiter{cooldown: 10 * time.Second}
	t0 := time.Date(2026, 8, 18, 12, 0, 0, 0, time.UTC)

	if limiter.claim(0, t0) {
		t.Fatal("pid 0 was claimed")
	}
	if !limiter.claim(4242, t0) {
		t.Fatal("first claim for pid 4242 was refused")
	}
	if limiter.claim(4242, t0.Add(5*time.Second)) {
		t.Fatal("duplicate claim within cooldown was allowed")
	}
	if !limiter.claim(9999, t0.Add(5*time.Second)) {
		t.Fatal("distinct pid 9999 was refused during pid 4242 cooldown")
	}
	if !limiter.claim(4242, t0.Add(10*time.Second)) {
		t.Fatal("claim after cooldown expired was refused")
	}
}

func TestCreateUniqueRenderDumpFileNeverTruncatesOnCollision(t *testing.T) {
	dir := t.TempDir()
	stamp := time.Date(2026, 8, 18, 17, 4, 5, 123000000, time.UTC)

	const workers = 6
	paths := make([]string, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			f, path, err := createUniqueRenderDumpFile(dir, stamp, "renderer", 4242)
			if err != nil {
				errs[idx] = err
				return
			}
			_, _ = f.Write([]byte("dump"))
			errs[idx] = f.Close()
			paths[idx] = path
		}(i)
	}
	wg.Wait()

	seen := make(map[string]bool, workers)
	for i, err := range errs {
		if err != nil {
			t.Fatalf("worker %d failed: %v", i, err)
		}
		if seen[paths[i]] {
			t.Fatalf("duplicate path allocated: %s", paths[i])
		}
		seen[paths[i]] = true
		if !isRenderDumpFile(filepath.Base(paths[i])) {
			t.Fatalf("allocated name %q is not recognized by retention", filepath.Base(paths[i]))
		}
	}
}
