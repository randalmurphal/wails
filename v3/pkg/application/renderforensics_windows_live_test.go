//go:build windows && !server && webview2_recovery_test

package application

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/wailsapp/wails/v3/internal/webview2/pkg/edge"
	"github.com/wailsapp/wails/v3/pkg/w32"
	"golang.org/x/sys/windows"
)

// liveMainThread is the platform layer for the live test. The test's locked OS
// thread is the main thread; work dispatched to it from timers and callbacks
// waits in a queue that the test drains while it pumps window messages. The
// embedded windowsApp supplies GetFlags for navigationCompleted.
type liveMainThread struct {
	platformApp
	threadID uint32
	mu       sync.Mutex
	pending  []uint
}

func (m *liveMainThread) isOnMainThread() bool { return windows.GetCurrentThreadId() == m.threadID }

func (m *liveMainThread) dispatchOnMainThread(id uint) {
	m.mu.Lock()
	m.pending = append(m.pending, id)
	m.mu.Unlock()
}

func (m *liveMainThread) runPending() {
	for {
		m.mu.Lock()
		if len(m.pending) == 0 {
			m.mu.Unlock()
			return
		}
		id := m.pending[0]
		m.pending = m.pending[1:]
		m.mu.Unlock()
		mainThreadFunctionStoreLock.Lock()
		fn := mainThreadFunctionStore[id]
		delete(mainThreadFunctionStore, id)
		mainThreadFunctionStoreLock.Unlock()
		if fn != nil {
			fn()
		}
	}
}

// pumpUntil runs the message loop and the dispatched work until done reports
// true or limit passes, and reports whether done did.
func (m *liveMainThread) pumpUntil(limit time.Duration, done func() bool) bool {
	deadline := time.Now().Add(limit)
	for {
		var msg w32.MSG
		for w32.PeekMessage(&msg, 0, 0, 0, 1) {
			w32.TranslateMessage(&msg)
			w32.DispatchMessage(&msg)
		}
		m.runPending()
		if done() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(5 * time.Millisecond)
	}
}

var procSuspendThread = windows.NewLazySystemDLL("kernel32.dll").NewProc("SuspendThread")

// suspendProcessThreads suspends every thread of pid and returns their
// handles, or the reason it could not. On error nothing stays suspended.
func suspendProcessThreads(pid uint32) ([]windows.Handle, error) {
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPTHREAD, 0)
	if err != nil {
		return nil, fmt.Errorf("CreateToolhelp32Snapshot: %w", err)
	}
	defer windows.CloseHandle(snapshot)
	var handles []windows.Handle
	fail := func(err error) ([]windows.Handle, error) {
		resumeThreads(handles)
		return nil, err
	}
	entry := windows.ThreadEntry32{Size: uint32(unsafe.Sizeof(windows.ThreadEntry32{}))}
	for err = windows.Thread32First(snapshot, &entry); err == nil; err = windows.Thread32Next(snapshot, &entry) {
		if entry.OwnerProcessID != pid {
			continue
		}
		thread, err := windows.OpenThread(windows.THREAD_SUSPEND_RESUME, false, entry.ThreadID)
		if err != nil {
			return fail(fmt.Errorf("OpenThread(THREAD_SUSPEND_RESUME) refused for thread %d of renderer %d: %w", entry.ThreadID, pid, err))
		}
		if count, _, callErr := procSuspendThread.Call(uintptr(thread)); count == 0xFFFFFFFF {
			windows.CloseHandle(thread)
			return fail(fmt.Errorf("SuspendThread refused for thread %d of renderer %d: %w", entry.ThreadID, pid, callErr))
		}
		handles = append(handles, thread)
	}
	if len(handles) == 0 {
		return nil, fmt.Errorf("renderer %d has no threads to suspend", pid)
	}
	return handles, nil
}

func resumeThreads(handles []windows.Handle) {
	for _, thread := range handles {
		_, _ = windows.ResumeThread(thread)
		_ = windows.CloseHandle(thread)
	}
}

// TestLiveRenderHangCapture wedges a real WebView2 renderer by suspending its
// threads and checks that the watchdog declares the hang and that the capture
// dumps the browser, renderer and GPU processes, browser first, before the
// recovery closes the episode. The window is never shown.
func TestLiveRenderHangCapture(t *testing.T) {
	w := newTestMenuWindow(t) // locks this goroutine to its OS thread
	if err := windows.CoInitializeEx(0, windows.COINIT_APARTMENTTHREADED); err != nil {
		t.Fatal(err)
	}
	defer windows.CoUninitialize()

	forensicsDir := t.TempDir()
	keepRenderBreadcrumbsOnFailure(t, forensicsDir)
	userData, err := os.MkdirTemp("", "wails-render-hang-live-")
	if err != nil {
		t.Fatal(err)
	}
	// The browser can hold the folder briefly after Close; removal is best effort.
	defer os.RemoveAll(userData)

	main := &liveMainThread{platformApp: &windowsApp{}, threadID: windows.GetCurrentThreadId()}
	previous := globalApplication
	globalApplication = &App{
		Logger: slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug})),
		impl:   main,
		options: Options{Windows: WindowsOptions{
			WebviewUserDataPath: userData,
			RenderForensicsDir:  forensicsDir,
		}},
	}
	defer func() { globalApplication = previous }()
	resetRenderForensicsPIDs()

	// navigationCompleted posts to windowEvents, which nothing else reads here.
	stopDraining := make(chan struct{})
	defer close(stopDraining)
	go func() {
		for {
			select {
			case <-windowEvents:
			case <-stopDraining:
				return
			}
		}
	}()

	w.lastNavigatedURL = "data:text/html,<p>render hang probe</p>"
	w.chromium = w.newChromium()
	if !w.setupChromium(true) {
		t.Fatal("WebView2 controller setup failed; is a WebView2 Runtime installed on this machine?")
	}
	var suspended []windows.Handle
	defer func() {
		w.stopRenderWatchdog()
		resumeThreads(suspended)
		if w.chromium != nil {
			w.chromium.Close()
		}
		main.runPending()
	}()
	w.startRenderWatchdog()

	r := &w.renderRecovery
	if !main.pumpUntil(30*time.Second, func() bool { return r.firstNavigationDone }) {
		t.Fatal("the first navigation never committed, so the watchdog never armed")
	}
	// A shown window's controller is visible; this one's host window stays hidden.
	if err := w.chromium.Show(); err != nil {
		t.Fatalf("controller Show: %v", err)
	}
	// The watchdog must see the renderer answer before the hang, or a hang
	// declared later proves nothing about the suspension.
	healthy := func() bool {
		return r.pingSerial >= 2 && r.lastPongSerial == r.pingSerial && r.lastPongAt.After(r.lastPingAt)
	}
	if !main.pumpUntil(30*time.Second, healthy) {
		t.Fatalf("the healthy renderer never answered a liveness ping: pingSerial=%d lastPongSerial=%d nonPongStreak=%d standDown=%q",
			r.pingSerial, r.lastPongSerial, r.nonPongStreak, r.standDownReason)
	}

	infos, err := w.chromium.ProcessInfos()
	if err != nil {
		t.Fatalf("process enumeration failed, so no renderer can be found to suspend: %v", err)
	}
	var listed []string
	for _, info := range infos {
		listed = append(listed, fmt.Sprintf("%s:%d", info.Kind, info.ProcessID))
		if info.Kind != edge.COREWEBVIEW2_PROCESS_KIND_RENDERER {
			continue
		}
		handles, err := suspendProcessThreads(info.ProcessID)
		if err != nil {
			t.Fatalf("cannot wedge the renderer this way: %v", err)
		}
		suspended = append(suspended, handles...)
	}
	if len(suspended) == 0 {
		t.Fatalf("no renderer process is listed to suspend; processes: %s", strings.Join(listed, " "))
	}
	suspendedAt := time.Now()
	t.Logf("suspended every renderer thread; processes: %s", strings.Join(listed, " "))

	// Wait for the hang record, every dump it announced, and the episode's close.
	var lines []string
	var records []map[string]any
	var hang map[string]any
	complete := func() bool {
		// The capture appends from other goroutines while this reads; a line
		// still being written ends the read instead of failing it.
		content, err := os.ReadFile(filepath.Join(forensicsDir, renderForensicsBreadcrumbFile))
		if err != nil {
			return false
		}
		lines, records, hang = nil, nil, nil
		for _, line := range strings.Split(string(content), "\n") {
			var record map[string]any
			if json.Unmarshal([]byte(line), &record) != nil {
				break
			}
			lines, records = append(lines, line), append(records, record)
			if record["event"] == renderForensicsEventHang && hang == nil {
				hang = record
			}
		}
		if hang == nil {
			return false
		}
		targets := len(strings.Fields(fmt.Sprint(hang["dumpTargets"])))
		dumps, closed := 0, false
		for _, record := range records {
			switch record["event"] {
			case renderForensicsEventDump:
				dumps++
			case renderForensicsEventEpisodeEnded:
				closed = closed || record["episode"] == hang["episode"]
			}
		}
		return dumps == targets && closed
	}
	if !main.pumpUntil(90*time.Second, complete) {
		t.Fatalf("within 90s of suspending the renderer, the breadcrumb did not reach hang, all dumps, and episode-closed "+
			"(%d records; watchdog: active=%v episode=%d pingSerial=%d lastPongSerial=%d)",
			len(records), r.active, r.episode, r.pingSerial, r.lastPongSerial)
	}

	if records[0]["event"] != renderForensicsEventHang {
		t.Errorf("the first breadcrumb record is %v, want the hang record: %s", records[0]["event"], lines[0])
	}
	if declared, err := time.Parse(time.RFC3339Nano, fmt.Sprint(hang["ts"])); err == nil {
		t.Logf("hang declared %s after the suspension: %s", declared.Sub(suspendedAt).Round(time.Millisecond), hang["reason"])
	}
	processes := fmt.Sprint(hang["processes"])
	hasGPU := strings.Contains(processes, "gpu:")
	if !hasGPU {
		t.Logf("NO_GPU_PROCESS: this runner started no WebView2 GPU process (processes: %s); asserting the browser and renderer dumps only", processes)
	}

	var kinds []string
	for i, record := range records {
		if record["event"] != renderForensicsEventDump {
			continue
		}
		kind := fmt.Sprint(record["kind"])
		kinds = append(kinds, kind)
		duration, _ := record["durationMs"].(float64) // absent means 0 ms
		t.Logf("%s dump of pid %v took %.0f ms: %s", kind, record["pid"], duration, record["result"])
		if record["result"] != renderForensicsResultOK {
			t.Errorf("%s dump did not succeed: %s", kind, lines[i])
		}
		if kind == "browser" && duration > 2000 {
			t.Errorf("the browser dump took %.0f ms, more than 2 s of the 5 s re-navigation window: %s", duration, lines[i])
		}
	}
	if len(kinds) == 0 || kinds[0] != "browser" {
		t.Errorf("dump order is %v, want the browser first", kinds)
	}
	for _, want := range []string{"browser", "renderer", "gpu"} {
		if want == "gpu" && !hasGPU {
			continue
		}
		found := false
		for _, kind := range kinds {
			found = found || kind == want
		}
		if !found {
			t.Errorf("no %s dump record; dump order %v; processes %s", want, kinds, processes)
		}
	}
	for i, record := range records {
		if record["event"] == renderForensicsEventEpisodeEnded {
			t.Logf("episode closed: %s", lines[i])
		}
	}
	if t.Failed() {
		t.Logf("breadcrumb records:\n%s", strings.Join(lines, "\n"))
	}
}
