//go:build windows && !server && webview2_recovery_test

package application

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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

// liveLogLine is one log record: its message and its attributes as text.
type liveLogLine struct {
	msg   string
	attrs map[string]string
}

// liveLogRecorder writes every record to stderr, as the application logger
// would, and keeps it so the test can assert on the watchdog's log lines.
// The application logs from goroutines, so a line can arrive a little after
// the work it describes. Attributes added with With are written but not kept.
type liveLogRecorder struct {
	slog.Handler
	mu    sync.Mutex
	kept  []liveLogLine
	hooks map[string]func()
}

func newLiveLogRecorder() *liveLogRecorder {
	return &liveLogRecorder{
		Handler: slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}),
		hooks:   map[string]func(){},
	}
}

func (h *liveLogRecorder) Handle(ctx context.Context, record slog.Record) error {
	line := liveLogLine{msg: record.Message, attrs: map[string]string{}}
	record.Attrs(func(a slog.Attr) bool {
		line.attrs[a.Key] = a.Value.String()
		return true
	})
	h.mu.Lock()
	h.kept = append(h.kept, line)
	hook := h.hooks[record.Message]
	h.mu.Unlock()
	if hook != nil {
		hook()
	}
	return h.Handler.Handle(ctx, record)
}

// onMessage runs fn each time a record with this message is logged.
func (h *liveLogRecorder) onMessage(msg string, fn func()) {
	h.mu.Lock()
	h.hooks[msg] = fn
	h.mu.Unlock()
}

// lines returns every kept record with this message, oldest first.
func (h *liveLogRecorder) lines(msg string) []liveLogLine {
	h.mu.Lock()
	defer h.mu.Unlock()
	var found []liveLogLine
	for _, line := range h.kept {
		if line.msg == msg {
			found = append(found, line)
		}
	}
	return found
}

// liveWebview is a real WebView2 controller in a hidden window that is never
// shown, with the render watchdog running and the renderer proven to answer it.
type liveWebview struct {
	w         *windowsWebviewWindow
	main      *liveMainThread
	logs      *liveLogRecorder
	dir       string // the forensics folder
	suspended []windows.Handle
}

func startLiveWebview(t *testing.T) *liveWebview {
	t.Helper()
	w := newTestMenuWindow(t) // locks this goroutine to its OS thread
	if err := windows.CoInitializeEx(0, windows.COINIT_APARTMENTTHREADED); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(windows.CoUninitialize)

	forensicsDir := t.TempDir()
	keepRenderBreadcrumbsOnFailure(t, forensicsDir)
	userData, err := os.MkdirTemp("", "wails-render-hang-live-")
	if err != nil {
		t.Fatal(err)
	}
	// The browser can hold the folder briefly after Close; removal is best effort.
	t.Cleanup(func() { _ = os.RemoveAll(userData) })

	l := &liveWebview{
		w:    w,
		main: &liveMainThread{platformApp: &windowsApp{}, threadID: windows.GetCurrentThreadId()},
		logs: newLiveLogRecorder(),
		dir:  forensicsDir,
	}
	previous := globalApplication
	globalApplication = &App{
		Logger: slog.New(l.logs),
		impl:   l.main,
		options: Options{Windows: WindowsOptions{
			WebviewUserDataPath: userData,
			RenderForensicsDir:  forensicsDir,
		}},
	}
	t.Cleanup(func() { globalApplication = previous })
	resetRenderForensicsPIDs()

	// navigationCompleted posts to windowEvents, which nothing else reads here.
	stopDraining := make(chan struct{})
	t.Cleanup(func() { close(stopDraining) })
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
	t.Cleanup(func() {
		w.stopRenderWatchdog()
		resumeThreads(l.suspended)
		if w.chromium != nil {
			w.chromium.Close()
		}
		l.main.runPending()
	})
	w.startRenderWatchdog()

	r := &w.renderRecovery
	if !l.main.pumpUntil(30*time.Second, func() bool { return r.firstNavigationDone }) {
		t.Fatal("the first navigation never committed, so the watchdog never armed")
	}
	// The watchdog must see the renderer answer before the hang, or a hang
	// declared later proves nothing about the suspension.
	l.showAndAwaitPong(t, time.Time{}, "the healthy renderer")
	return l
}

// showAndAwaitPong shows the current controller and pumps until the renderer
// answers a liveness ping sent after since. A shown window's controller is
// visible; this one's host window stays hidden, and the first navigation of
// every controller hides it again.
func (l *liveWebview) showAndAwaitPong(t *testing.T, since time.Time, who string) {
	t.Helper()
	if err := l.w.chromium.Show(); err != nil {
		t.Fatalf("controller Show: %v", err)
	}
	r := &l.w.renderRecovery
	answered := func() bool {
		return r.pingSerial >= 2 && r.lastPongSerial == r.pingSerial &&
			r.lastPingAt.After(since) && r.lastPongAt.After(r.lastPingAt)
	}
	if !l.main.pumpUntil(30*time.Second, answered) {
		t.Fatalf("%s never answered a liveness ping: pingSerial=%d lastPongSerial=%d nonPongStreak=%d standDown=%q",
			who, r.pingSerial, r.lastPongSerial, r.nonPongStreak, r.standDownReason)
	}
}

// suspendRenderers suspends every thread of every renderer process the
// controller lists, and returns the listed processes as "kind:pid" text.
func (l *liveWebview) suspendRenderers(t *testing.T) string {
	t.Helper()
	infos, err := l.w.chromium.ProcessInfos()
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
		l.suspended = append(l.suspended, handles...)
	}
	if len(l.suspended) == 0 {
		t.Fatalf("no renderer process is listed to suspend; processes: %s", strings.Join(listed, " "))
	}
	return strings.Join(listed, " ")
}

// readLiveBreadcrumb reads the breadcrumb log while the capture may still be
// appending to it from other goroutines: a line still being written ends the
// read instead of failing it.
func readLiveBreadcrumb(dir string) (lines []string, records []map[string]any) {
	content, err := os.ReadFile(filepath.Join(dir, renderForensicsBreadcrumbFile))
	if err != nil {
		return nil, nil
	}
	for _, line := range strings.Split(string(content), "\n") {
		var record map[string]any
		if json.Unmarshal([]byte(line), &record) != nil {
			break
		}
		lines, records = append(lines, line), append(records, record)
	}
	return lines, records
}

// firstRenderRecord returns the first record of this event, or nil.
func firstRenderRecord(records []map[string]any, event string) map[string]any {
	for _, record := range records {
		if record["event"] == event {
			return record
		}
	}
	return nil
}

// recordNumber renders a JSON number from the breadcrumb the way slog
// renders the same unsigned integer, so the two can be compared as text.
func recordNumber(v any) string {
	if f, ok := v.(float64); ok {
		return strconv.FormatUint(uint64(f), 10)
	}
	return fmt.Sprint(v)
}

// TestLiveRenderHangCapture wedges a real WebView2 renderer by suspending its
// threads and checks that the watchdog declares the hang and that the capture
// dumps the browser, renderer and GPU processes, browser first, before the
// recovery closes the episode. The window is never shown.
func TestLiveRenderHangCapture(t *testing.T) {
	l := startLiveWebview(t)
	r := &l.w.renderRecovery
	listed := l.suspendRenderers(t)
	suspendedAt := time.Now()
	t.Logf("suspended every renderer thread; processes: %s", listed)

	// Wait for the hang record, every dump it announced, and the episode's close.
	var lines []string
	var records []map[string]any
	var hang map[string]any
	complete := func() bool {
		lines, records = readLiveBreadcrumb(l.dir)
		hang = firstRenderRecord(records, renderForensicsEventHang)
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
	if !l.main.pumpUntil(90*time.Second, complete) {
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

// holdingServer is a loopback HTTP server. It never answers a request it read
// before release, and keeps that connection open until the test ends; it
// answers every request read after release with a small page.
type holdingServer struct {
	url      string
	listener net.Listener
	released chan struct{}
	once     sync.Once
	held     atomic.Int32
	answered atomic.Int32
	mu       sync.Mutex
	conns    []net.Conn
}

func startHoldingServer(t *testing.T) *holdingServer {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("loopback listener: %v", err)
	}
	s := &holdingServer{url: "http://" + listener.Addr().String() + "/", listener: listener, released: make(chan struct{})}
	t.Cleanup(s.close)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			s.mu.Lock()
			s.conns = append(s.conns, conn)
			s.mu.Unlock()
			go s.serve(conn)
		}
	}()
	return s
}

func (s *holdingServer) serve(conn net.Conn) {
	request, err := http.ReadRequest(bufio.NewReader(conn))
	if err != nil {
		return
	}
	select {
	case <-s.released:
	default:
		s.held.Add(1)
		return
	}
	_, _ = io.Copy(io.Discard, request.Body)
	s.answered.Add(1)
	const page = "<!doctype html><p>rebuilt</p>"
	_, _ = fmt.Fprintf(conn, "HTTP/1.1 200 OK\r\nContent-Type: text/html\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(page), page)
	_ = conn.Close()
}

func (s *holdingServer) release() { s.once.Do(func() { close(s.released) }) }

func (s *holdingServer) close() {
	_ = s.listener.Close()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, conn := range s.conns {
		_ = conn.Close()
	}
}

// The watchdog's log lines this test asserts on.
const (
	logRenavRequested  = "webview2: render recovery re-navigation requested"
	logProbeDispatch   = "webview2: render recovery probe dispatch"
	logProbeCompleted  = "webview2: render recovery probe completed"
	logDeadlineMissed  = "webview2: render recovery re-navigation did not commit before the deadline"
	logRebuilding      = "webview2: rebuilding controller"
	logAttemptFinished = "webview2: controller rebuild attempt finished"
	logRebuildDone     = "webview2: controller rebuild completed"
)

// observedProcessState matches what the rebuild reports for a browser process
// it opened a handle to; "not observed" means it had no pid to open.
var observedProcessState = regexp.MustCompile(`^(running|exited 0x[0-9a-f]{8}|unknown \S.*)$`)

// TestLiveRenderHangRebuild wedges a real WebView2 renderer after pointing the
// recovery re-navigation at a loopback server that never answers it, so the
// re-navigation cannot commit and the watchdog escalates to a controller
// rebuild. It checks the probe and deadline lines, that the rebuild reports
// the browser process the hang capture recorded and observed its state, and
// that the rebuilt controller loads the page and answers the watchdog. The
// window is never shown.
func TestLiveRenderHangRebuild(t *testing.T) {
	l := startLiveWebview(t)
	w, r := l.w, &l.w.renderRecovery
	server := startHoldingServer(t)
	// Requests read before the rebuild starts are the re-navigation's and are
	// never answered; the rebuilt controller's boot navigation is answered.
	l.logs.onMessage(logRebuilding, server.release)
	// Without assets the resource filter is "*", and processRequest then only
	// adds request headers and returns, so this request goes to the network
	// like any other.
	w.lastNavigatedURL = server.url
	t.Logf("suspended every renderer thread; processes: %s", l.suspendRenderers(t))

	required := []string{logRenavRequested, logProbeDispatch, logDeadlineMissed, logRebuilding, logAttemptFinished, logRebuildDone}
	var lines []string
	var records []map[string]any
	var hang, closed map[string]any
	complete := func() bool {
		lines, records = readLiveBreadcrumb(l.dir)
		hang = firstRenderRecord(records, renderForensicsEventHang)
		closed = firstRenderRecord(records, renderForensicsEventEpisodeEnded)
		if hang == nil || closed == nil || r.rebuildInFlight || !r.firstNavigationDone {
			return false
		}
		for _, msg := range required {
			if len(l.logs.lines(msg)) == 0 {
				return false
			}
		}
		return true
	}
	if !l.main.pumpUntil(150*time.Second, complete) {
		var seen []string
		for _, msg := range required {
			seen = append(seen, fmt.Sprintf("%q=%d", msg, len(l.logs.lines(msg))))
		}
		t.Fatalf("within 150s of suspending the renderer, the hang did not run through to a committed rebuild "+
			"(hang record=%v, episode-closed record=%v; log lines: %s; server held=%d answered=%d; "+
			"watchdog: active=%v episode=%d rebuildInFlight=%v firstNavigationDone=%v)",
			hang != nil, closed != nil, strings.Join(seen, " "), server.held.Load(), server.answered.Load(),
			r.active, r.episode, r.rebuildInFlight, r.firstNavigationDone)
	}
	if records[0]["event"] != renderForensicsEventHang {
		t.Errorf("the first breadcrumb record is %v, want the hang record: %s", records[0]["event"], lines[0])
	}
	episode := recordNumber(hang["episode"])
	hangBrowser := recordNumber(hang["browserPid"])
	if hangBrowser == "<nil>" || hangBrowser == "0" {
		t.Fatalf("the hang record has no browserPid, so the rebuild has no browser process to observe: %s", lines[0])
	}

	only := func(msg string) liveLogLine {
		t.Helper()
		found := l.logs.lines(msg)
		if len(found) == 0 {
			t.Fatalf("no %q line", msg)
		}
		if len(found) > 1 {
			t.Errorf("%d %q lines, want 1: %v", len(found), msg, found)
		}
		return found[0]
	}
	want := func(line liveLogLine, key, value string) {
		t.Helper()
		if got := line.attrs[key]; got != value {
			t.Errorf("%q has %s=%q, want %q: %v", line.msg, key, got, value, line.attrs)
		}
	}

	requested := only(logRenavRequested)
	want(requested, "episode", episode)
	want(requested, "result", "ok")
	if server.held.Load() == 0 {
		t.Errorf("the re-navigation never reached the loopback server, so its missed deadline is not the one this test set up")
	}

	deadline := only(logDeadlineMissed)
	want(deadline, "episode", episode)
	want(deadline, "navigationStarted", "true")
	want(deadline, "navigationFailed", "false")
	navigationID := deadline.attrs["navigationId"]
	if navigationID == "" || navigationID == "0" {
		t.Errorf("the deadline line names no navigation: %v", deadline.attrs)
	}

	probe := only(logProbeDispatch)
	want(probe, "episode", episode)
	want(probe, "dispatch", "ok")
	want(probe, "navigationStarted", "true")
	want(probe, "navigationId", navigationID)
	want(probe, "navigationFailed", "false")

	want(only(logRebuilding), "reason",
		fmt.Sprintf("renderer unresponsive; re-navigation did not commit within %s", renderRecoveryNavigateDeadline))

	attempt := only(logAttemptFinished)
	t.Logf("OLD_BROWSER pid=%s beforeSetup=%q onReturn=%q setupElapsedMs=%s ready=%s indicatorPainted=%s",
		attempt.attrs["oldBrowserPid"], attempt.attrs["oldBrowserBeforeSetup"], attempt.attrs["oldBrowserOnReturn"],
		attempt.attrs["elapsedMs"], attempt.attrs["ready"], attempt.attrs["indicatorPainted"])
	want(attempt, "ready", "true")
	want(attempt, "lastEpisode", episode)
	want(attempt, "oldBrowserPid", hangBrowser)
	for _, key := range []string{"oldBrowserBeforeSetup", "oldBrowserOnReturn"} {
		if !observedProcessState.MatchString(attempt.attrs[key]) {
			t.Errorf("%s=%q is not an observed process state", key, attempt.attrs[key])
		}
	}

	if recordNumber(closed["episode"]) != episode || closed["outcome"] != "controller rebuilt" {
		t.Errorf("the episode-closed record is not the hang episode closed by the rebuild: %v", closed)
	}
	if w.renderForensics.browserPID != 0 {
		t.Errorf("the browser pid %d the hang capture stored outlived the rebuild that closed the episode", w.renderForensics.browserPID)
	}
	if server.answered.Load() == 0 {
		t.Errorf("the rebuilt controller committed a navigation, but not to the page it restored")
	}

	l.showAndAwaitPong(t, time.Now(), "the rebuilt controller's renderer")
	if infos, err := w.chromium.ProcessInfos(); err != nil {
		t.Logf("NEW_BROWSER process enumeration failed: %v", err)
	} else {
		var listed []string
		for _, info := range infos {
			listed = append(listed, fmt.Sprintf("%s:%d", info.Kind, info.ProcessID))
			if info.Kind == edge.COREWEBVIEW2_PROCESS_KIND_BROWSER {
				t.Logf("NEW_BROWSER pid=%d sameAsOld=%v", info.ProcessID, strconv.FormatUint(uint64(info.ProcessID), 10) == hangBrowser)
			}
		}
		t.Logf("the rebuilt controller's processes: %s", strings.Join(listed, " "))
	}

	// The probe's script went to the suspended renderer, which cannot run it;
	// whether WebView2 completes it when the controller closes is not specified.
	completions := l.logs.lines(logProbeCompleted)
	if len(completions) == 0 {
		t.Logf("PROBE_COMPLETION none: the probe sent to the suspended renderer never completed")
	}
	for _, completion := range completions {
		t.Logf("PROBE_COMPLETION %v", completion.attrs)
		want(completion, "accepted", "false")
	}
	if t.Failed() {
		t.Logf("breadcrumb records:\n%s", strings.Join(lines, "\n"))
	}
}
