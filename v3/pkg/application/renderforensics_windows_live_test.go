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
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/coder/websocket"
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
			return fail(fmt.Errorf("OpenThread(THREAD_SUSPEND_RESUME) refused for thread %d of process %d: %w", entry.ThreadID, pid, err))
		}
		if count, _, callErr := procSuspendThread.Call(uintptr(thread)); count == 0xFFFFFFFF {
			windows.CloseHandle(thread)
			return fail(fmt.Errorf("SuspendThread refused for thread %d of process %d: %w", entry.ThreadID, pid, callErr))
		}
		handles = append(handles, thread)
	}
	if len(handles) == 0 {
		return nil, fmt.Errorf("process %d has no threads to suspend", pid)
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
	at    time.Time
	level slog.Level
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
	line := liveLogLine{at: record.Time, level: record.Level, msg: record.Message, attrs: map[string]string{}}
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
	return h.matching(func(line liveLogLine) bool { return line.msg == msg })
}

// matching returns every kept record that match accepts, in the order logged.
func (h *liveLogRecorder) matching(match func(liveLogLine) bool) []liveLogLine {
	h.mu.Lock()
	defer h.mu.Unlock()
	var found []liveLogLine
	for _, line := range h.kept {
		if match(line) {
			found = append(found, line)
		}
	}
	return found
}

// liveWebview is a real WebView2 controller in a hidden window that is never
// shown, with the render watchdog running and the renderer proven to answer it.
type liveWebview struct {
	w    *windowsWebviewWindow
	main *liveMainThread
	logs *liveLogRecorder
	dir  string // the forensics folder
	// afterClose runs at the end of the test, after the controller closed.
	afterClose []func()

	mu        sync.Mutex
	suspended []windows.Handle // threads this test suspended; resumeAll empties it
}

func (l *liveWebview) addSuspended(handles []windows.Handle) {
	l.mu.Lock()
	l.suspended = append(l.suspended, handles...)
	l.mu.Unlock()
}

// resumeAll resumes and closes every thread this test suspended. Safe to
// call from any goroutine, and more than once.
func (l *liveWebview) resumeAll() int {
	l.mu.Lock()
	handles := l.suspended
	l.suspended = nil
	l.mu.Unlock()
	resumeThreads(handles)
	return len(handles)
}

// liveProbePage is the first page of the tests that need no server.
const liveProbePage = "data:text/html,<p>render hang probe</p>"

// liveOptions configures startLiveWebviewWith.
type liveOptions struct {
	firstURL         string
	browserArgs      []string // WindowsOptions.AdditionalBrowserArgs
	disabledFeatures []string // WindowsOptions.DisabledFeatures
	// noWatchdog leaves the render watchdog off; the controller is shown and
	// proven healthy by one script completion instead of a watchdog pong.
	noWatchdog bool
}

func startLiveWebview(t *testing.T, firstURL string) *liveWebview {
	t.Helper()
	return startLiveWebviewWith(t, liveOptions{firstURL: firstURL})
}

func startLiveWebviewWith(t *testing.T, opts liveOptions) *liveWebview {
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
			WebviewUserDataPath:   userData,
			RenderForensicsDir:    forensicsDir,
			AdditionalBrowserArgs: opts.browserArgs,
			DisabledFeatures:      opts.disabledFeatures,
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

	w.lastNavigatedURL = opts.firstURL
	w.chromium = w.newChromium()
	if !w.setupChromium(true) {
		t.Fatal("WebView2 controller setup failed; is a WebView2 Runtime installed on this machine?")
	}
	t.Cleanup(func() {
		w.stopRenderWatchdog()
		l.resumeAll()
		if w.chromium != nil {
			w.chromium.Close()
		}
		l.main.runPending()
		for _, fn := range l.afterClose {
			fn()
		}
	})
	if !opts.noWatchdog {
		w.startRenderWatchdog()
	}

	r := &w.renderRecovery
	if !l.main.pumpUntil(30*time.Second, func() bool { return r.firstNavigationDone }) {
		t.Fatal("the first navigation never committed, so the watchdog never armed")
	}
	if opts.noWatchdog {
		if err := w.chromium.Show(); err != nil {
			t.Fatalf("controller Show: %v", err)
		}
		answered := false
		if err := w.chromium.EvalWithCompletion("1", func(errorCode uintptr, result string) {
			answered = errorCode == 0 && result == "1"
		}); err != nil {
			t.Fatalf("ExecuteScript: %v", err)
		}
		if !l.main.pumpUntil(30*time.Second, func() bool { return answered }) {
			t.Fatal("the healthy page never completed a script")
		}
		return l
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
		l.addSuspended(handles)
	}
	l.mu.Lock()
	none := len(l.suspended) == 0
	l.mu.Unlock()
	if none {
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
	l := startLiveWebview(t, liveProbePage)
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
	l := startLiveWebview(t, liveProbePage)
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

// The main thread's heartbeat: a thread timer whose callback any message pump
// on the main thread runs, the test's own or a nested one inside WebView2
// setup. A stale heartbeat means the main thread is not pumping at all.
var (
	testUser32       = windows.NewLazySystemDLL("user32.dll")
	procSetTimer     = testUser32.NewProc("SetTimer")
	procKillTimer    = testUser32.NewProc("KillTimer")
	procFindWindowEx = testUser32.NewProc("FindWindowExW")
	heartbeatOnce    sync.Once
	heartbeatTimerFn uintptr
	heartbeatAt      atomic.Int64 // unix nanoseconds of the last tick
)

func startMainThreadHeartbeat(t *testing.T) {
	t.Helper()
	heartbeatOnce.Do(func() {
		heartbeatTimerFn = windows.NewCallback(func(hwnd, msg, id, tick uintptr) uintptr {
			heartbeatAt.Store(time.Now().UnixNano())
			return 0
		})
	})
	heartbeatAt.Store(time.Now().UnixNano())
	id, _, err := procSetTimer.Call(0, 0, 100, heartbeatTimerFn)
	if id == 0 {
		t.Fatalf("SetTimer: %v", err)
	}
	t.Cleanup(func() { _, _, _ = procKillTimer.Call(0, id) })
}

// currentGoroutineID returns the id of the calling goroutine, as the
// goroutine dump prints it.
func currentGoroutineID() string {
	buf := make([]byte, 64)
	return strings.Fields(string(buf[:runtime.Stack(buf, false)]))[1]
}

// goroutineStackOf returns the stack of the goroutine with this id.
func goroutineStackOf(id string) string {
	buf := make([]byte, 1<<20)
	prefix := "goroutine " + id + " ["
	for _, g := range strings.Split(string(buf[:runtime.Stack(buf, true)]), "\n\n") {
		if strings.HasPrefix(g, prefix) {
			return g
		}
	}
	return "goroutine " + id + " is not in the dump"
}

// Window enumeration runs on the calling thread; the callback appends here.
var (
	windowCollectOnce sync.Once
	windowCollectFn   uintptr
	collectedWindows  []windows.HWND
)

func collectWindows(enumerate func(fn uintptr)) []windows.HWND {
	windowCollectOnce.Do(func() {
		windowCollectFn = windows.NewCallback(func(hwnd, _ uintptr) uintptr {
			collectedWindows = append(collectedWindows, windows.HWND(hwnd))
			return 1
		})
	})
	collectedWindows = nil
	enumerate(windowCollectFn)
	found := collectedWindows
	collectedWindows = nil
	return found
}

// processWindowThreads counts, per thread of pid, the windows that thread
// owns: top-level windows and all their descendants, and message-only
// windows. hostChildren counts the same for the windows under host.
func processWindowThreads(pid uint32, host windows.HWND) (owned, hostChildren map[uint32]int) {
	all := map[windows.HWND]bool{}
	for _, top := range collectWindows(func(fn uintptr) { _ = windows.EnumWindows(fn, nil) }) {
		all[top] = true
		for _, child := range collectWindows(func(fn uintptr) { windows.EnumChildWindows(top, fn, nil) }) {
			all[child] = true
		}
	}
	const hwndMessage = ^uintptr(2) // HWND_MESSAGE, (HWND)-3
	for prev := uintptr(0); ; {
		next, _, _ := procFindWindowEx.Call(hwndMessage, prev, 0, 0)
		if next == 0 {
			break
		}
		all[windows.HWND(next)] = true
		prev = next
	}
	count := func(hwnds map[windows.HWND]bool) map[uint32]int {
		perThread := map[uint32]int{}
		for hwnd := range hwnds {
			var owner uint32
			if tid, err := windows.GetWindowThreadProcessId(hwnd, &owner); err == nil && owner == pid {
				perThread[tid]++
			}
		}
		return perThread
	}
	under := map[windows.HWND]bool{}
	for _, child := range collectWindows(func(fn uintptr) { windows.EnumChildWindows(host, fn, nil) }) {
		under[child] = true
	}
	return count(all), count(under)
}

func formatThreadCounts(perThread map[uint32]int) string {
	var parts []string
	for tid, n := range perThread {
		parts = append(parts, fmt.Sprintf("%d:%d", tid, n))
	}
	sort.Strings(parts)
	return strings.Join(parts, ",")
}

// suspendThread suspends one thread and returns its handle.
func suspendThread(tid uint32) (windows.Handle, error) {
	thread, err := windows.OpenThread(windows.THREAD_SUSPEND_RESUME, false, tid)
	if err != nil {
		return 0, fmt.Errorf("OpenThread(THREAD_SUSPEND_RESUME) refused for thread %d: %w", tid, err)
	}
	if count, _, callErr := procSuspendThread.Call(uintptr(thread)); count == 0xFFFFFFFF {
		windows.CloseHandle(thread)
		return 0, fmt.Errorf("SuspendThread refused for thread %d: %w", tid, callErr)
	}
	return thread, nil
}

// webviewProcessTracker holds a handle to every WebView2 process this test
// process started, directly or through another WebView2 process. A handle
// pins the process's identity, so the end of the test can wait for exactly
// those processes, and terminate any that outlive their controller.
type webviewProcessTracker struct {
	mu      sync.Mutex
	handles map[uint32]windows.Handle
	seen    []trackedProcess
}

type trackedProcess struct {
	pid, parent uint32
	at          time.Time
}

func newWebviewProcessTracker() *webviewProcessTracker {
	return &webviewProcessTracker{handles: map[uint32]windows.Handle{}}
}

func (p *webviewProcessTracker) add(pid, parent uint32) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.addLocked(pid, parent)
}

func (p *webviewProcessTracker) addLocked(pid, parent uint32) {
	if _, ok := p.handles[pid]; ok || pid == 0 {
		return
	}
	h, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_TERMINATE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err == nil {
		p.handles[pid] = h
		p.seen = append(p.seen, trackedProcess{pid: pid, parent: parent, at: time.Now()})
	}
}

// sweep adds every running msedgewebview2.exe whose parent is this process or
// a process already tracked.
func (p *webviewProcessTracker) sweep() {
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return
	}
	defer windows.CloseHandle(snapshot)
	var entries []windows.ProcessEntry32
	entry := windows.ProcessEntry32{Size: uint32(unsafe.Sizeof(windows.ProcessEntry32{}))}
	for err = windows.Process32First(snapshot, &entry); err == nil; err = windows.Process32Next(snapshot, &entry) {
		if strings.EqualFold(windows.UTF16ToString(entry.ExeFile[:]), "msedgewebview2.exe") {
			entries = append(entries, entry)
		}
	}
	self := uint32(os.Getpid())
	p.mu.Lock()
	defer p.mu.Unlock()
	for added := true; added; {
		added = false
		for _, e := range entries {
			_, known := p.handles[e.ProcessID]
			_, parentKnown := p.handles[e.ParentProcessID]
			if !known && (e.ParentProcessID == self || parentKnown) {
				p.addLocked(e.ProcessID, e.ParentProcessID)
				_, added = p.handles[e.ProcessID]
			}
		}
	}
}

// startedSince returns the processes first seen at or after since.
func (p *webviewProcessTracker) startedSince(since time.Time) []trackedProcess {
	p.mu.Lock()
	defer p.mu.Unlock()
	var found []trackedProcess
	for _, seen := range p.seen {
		if !seen.at.Before(since) {
			found = append(found, seen)
		}
	}
	return found
}

// terminateAll terminates every tracked process that is still running.
func (p *webviewProcessTracker) terminateAll() {
	p.sweep()
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, h := range p.handles {
		if event, _ := windows.WaitForSingleObject(h, 0); event != windows.WAIT_OBJECT_0 {
			_ = windows.TerminateProcess(h, 1)
		}
	}
}

// finish waits up to grace for every tracked process to exit, terminates any
// still running, and reports the pids that survived even that.
func (p *webviewProcessTracker) finish(t *testing.T, grace time.Duration) (survivors []uint32) {
	p.sweep()
	p.mu.Lock()
	defer p.mu.Unlock()
	deadline := time.Now().Add(grace)
	for pid, h := range p.handles {
		wait := time.Until(deadline)
		if wait < 0 {
			wait = 0
		}
		if event, _ := windows.WaitForSingleObject(h, uint32(wait.Milliseconds())); event != windows.WAIT_OBJECT_0 {
			t.Logf("LEFTOVER pid=%d still running %s after the controller closed; terminating it", pid, grace)
			_ = windows.TerminateProcess(h, 1)
			if event, _ := windows.WaitForSingleObject(h, 5000); event != windows.WAIT_OBJECT_0 {
				survivors = append(survivors, pid)
			}
		}
		_ = windows.CloseHandle(h)
	}
	t.Logf("TRACKED %d WebView2 processes; all exited or terminated except %v", len(p.handles), survivors)
	p.handles = map[uint32]windows.Handle{}
	return survivors
}

// socketPageServer serves a page that opens a websocket back to the server,
// and records when each websocket opens and how it ends.
type socketPageServer struct {
	url    string
	server *http.Server
	mu     sync.Mutex
	conns  []*websocket.Conn
	events []socketEvent
}

type socketEvent struct {
	conn int
	at   time.Time
	what string
}

const socketPage = `<!doctype html><p>browser stall probe</p><script>window.probeSocket = new WebSocket("ws://" + location.host + "/ws")</script>`

func startSocketPageServer(t *testing.T) *socketPageServer {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("loopback listener: %v", err)
	}
	s := &socketPageServer{url: "http://" + listener.Addr().String() + "/"}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, socketPage)
	})
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		s.mu.Lock()
		s.conns = append(s.conns, c)
		id := len(s.conns)
		s.events = append(s.events, socketEvent{id, time.Now(), "opened"})
		s.mu.Unlock()
		for {
			if _, _, err := c.Read(context.Background()); err != nil {
				what := fmt.Sprintf("ended without a close frame: %v", err)
				if code := websocket.CloseStatus(err); code != -1 {
					what = fmt.Sprintf("closed by the page with close frame code=%d", code)
				}
				s.mu.Lock()
				s.events = append(s.events, socketEvent{id, time.Now(), what})
				s.mu.Unlock()
				return
			}
		}
	})
	s.server = &http.Server{Handler: mux}
	go func() { _ = s.server.Serve(listener) }()
	t.Cleanup(func() {
		_ = s.server.Close()
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, c := range s.conns {
			_ = c.CloseNow()
		}
	})
	return s
}

func (s *socketPageServer) snapshot() []socketEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]socketEvent(nil), s.events...)
}

// The log lines the browser-stall test reports, by label.
var browserStallMarks = []struct {
	label string
	match *regexp.Regexp
}{
	{"HANG_DECLARED", regexp.MustCompile(`render recovery episode \d+ started`)},
	{"CAPTURE", regexp.MustCompile(`capturing render-hang forensics|found no process to dump`)},
	{"NAVIGATE", regexp.MustCompile(`re-navigation requested`)},
	{"PROBE", regexp.MustCompile(`recovery probe (dispatch|completed)`)},
	{"DEADLINE", regexp.MustCompile(`did not commit before the deadline`)},
	{"REBUILD", regexp.MustCompile(`rebuilding controller|rebuild attempt finished|recovery configuration failed|controller rebuild failed|consecutive recovery attempts|controller rebuild completed`)},
	{"PROCESS_FAILED", regexp.MustCompile(`process failed`)},
	{"EPISODE", regexp.MustCompile(`episode closed`)},
}

const giveUpText = "consecutive recovery attempts have not restored the webview"

// browserStallCase is one way of stalling the browser process, and one point
// at which the old browser process is terminated.
type browserStallCase struct {
	name string
	// uiThreadOnly suspends only the browser thread that owns its windows;
	// otherwise every browser thread is suspended.
	uiThreadOnly bool
	// terminateBeforeDeadline terminates the old browser once the hang
	// capture has written its dumps, before the re-navigation deadline can
	// start a rebuild; otherwise it is terminated once a rebuild is stuck.
	terminateBeforeDeadline bool
}

// browserStallObserver runs off the main thread while the browser process is
// stalled. It records main-thread stalls, and terminates the old browser at
// the case's point. If the main thread stops pumping for 30s it terminates
// the browser then; if that does not free it within another 30s, it resumes
// the suspended threads so the test can end.
type browserStallObserver struct {
	t         *testing.T
	c         browserStallCase
	l         *liveWebview
	tracker   *webviewProcessTracker
	mainID    string // the test goroutine, locked to the main thread
	start     time.Time
	browser   windows.Handle
	browserID uint32
	stop      chan struct{}
	done      sync.WaitGroup

	mu       sync.Mutex
	action   string // what ended the stall, once something did
	actionAt time.Time
	stalls   []string
}

func (o *browserStallObserver) since(at time.Time) string {
	return fmt.Sprintf("+%.3fs", at.Sub(o.start).Seconds())
}

func (o *browserStallObserver) taken() (string, time.Time) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.action, o.actionAt
}

func (o *browserStallObserver) take(action string) {
	o.mu.Lock()
	o.action, o.actionAt = action, time.Now()
	o.mu.Unlock()
}

func (o *browserStallObserver) terminate(why string) {
	o.t.Logf("TERMINATING %s: %s; main thread stack:\n%s", o.since(time.Now()), why, goroutineStackOf(o.mainID))
	o.take("terminated")
	err := windows.TerminateProcess(o.browser, 1)
	event, _ := windows.WaitForSingleObject(o.browser, 5000)
	o.t.Logf("BROWSER_TERMINATED %s pid=%d terminateResult=%s exitedWithin5s=%v",
		o.since(time.Now()), o.browserID, renderErrorCode(err), event == windows.WAIT_OBJECT_0)
}

// trigger reports why the old browser should be terminated now, or "".
func (o *browserStallObserver) trigger(now time.Time) string {
	logs := o.l.logs
	if now.Sub(o.start) > 200*time.Second {
		return "200s passed since the stall began"
	}
	if o.c.terminateBeforeDeadline {
		hang := logs.matching(func(line liveLogLine) bool { return browserStallMarks[0].match.MatchString(line.msg) })
		if len(hang) == 0 {
			return ""
		}
		_, records := readLiveBreadcrumb(o.l.dir)
		if record := firstRenderRecord(records, renderForensicsEventHang); record != nil {
			targets, dumps := len(strings.Fields(fmt.Sprint(record["dumpTargets"]))), 0
			for _, r := range records {
				if r["event"] == renderForensicsEventDump {
					dumps++
				}
			}
			if dumps == targets {
				return "the hang capture wrote all its dumps"
			}
		}
		if now.Sub(hang[0].at) > 3*time.Second {
			return "3s passed since the hang was declared"
		}
		return ""
	}
	rebuilds := logs.lines(logRebuilding)
	attempts := logs.lines(logAttemptFinished)
	for _, attempt := range attempts {
		if attempt.attrs["ready"] == "true" {
			return "a rebuild attempt finished with a ready controller"
		}
	}
	if len(logs.matching(func(line liveLogLine) bool { return strings.Contains(line.msg, giveUpText) })) > 0 {
		return "recovery gave up"
	}
	if n := len(rebuilds); n >= 2 && len(attempts) < n && now.Sub(rebuilds[n-1].at) > 15*time.Second {
		return fmt.Sprintf("rebuild attempt %d has not finished %s after it started", n, now.Sub(rebuilds[n-1].at).Round(time.Second))
	}
	return ""
}

func (o *browserStallObserver) run() {
	defer o.done.Done()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	var stalledSince time.Time
	for i := 0; ; i++ {
		select {
		case <-o.stop:
			if !stalledSince.IsZero() {
				o.mu.Lock()
				o.stalls = append(o.stalls, fmt.Sprintf("%s..(still stalled)", o.since(stalledSince)))
				o.mu.Unlock()
			}
			return
		case <-tick.C:
		}
		now := time.Now()
		if i%10 == 0 {
			o.tracker.sweep()
		}
		last := time.Unix(0, heartbeatAt.Load())
		stale := now.Sub(last)
		switch {
		case stale > 3*time.Second && stalledSince.IsZero():
			stalledSince = last
			o.t.Logf("MAIN_THREAD_STALL %s: the main thread has not pumped since %s; its stack:\n%s",
				o.since(now), o.since(last), goroutineStackOf(o.mainID))
		case stale < time.Second && !stalledSince.IsZero():
			o.mu.Lock()
			o.stalls = append(o.stalls, fmt.Sprintf("%s..%s", o.since(stalledSince), o.since(now)))
			o.mu.Unlock()
			stalledSince = time.Time{}
			o.t.Logf("MAIN_THREAD_PUMPING %s again", o.since(now))
		}
		action, actionAt := o.taken()
		switch {
		case action == "" && stale > 30*time.Second:
			o.terminate(fmt.Sprintf("the main thread has not pumped for %s", stale.Round(time.Second)))
		case action == "":
			if why := o.trigger(now); why != "" {
				o.terminate(why)
			}
		case action == "terminated" && stale > 30*time.Second && now.Sub(actionAt) > 30*time.Second:
			o.take("resumed")
			o.t.Logf("BROWSER_RESUMED %s threads=%d: the main thread stayed blocked 30s after the termination",
				o.since(time.Now()), o.l.resumeAll())
		}
	}
}

// TestLiveBrowserStall is an experiment that reports what the current code
// does when the WebView2 browser process stops servicing its controller. Each
// case stalls the browser process, fully or only its window-owning thread,
// and terminates it at one point: before the re-navigation deadline, or once
// the rebuild is stuck. It asserts only what makes a run meaningful and that
// nothing is left behind; everything else is printed as single lines, with
// times relative to the start of the stall. The window is never shown.
func TestLiveBrowserStall(t *testing.T) {
	for _, c := range []browserStallCase{
		{name: "all-threads/terminate-when-rebuild-stuck"},
		{name: "ui-thread/terminate-when-rebuild-stuck", uiThreadOnly: true},
		{name: "all-threads/terminate-before-deadline", terminateBeforeDeadline: true},
		{name: "ui-thread/terminate-before-deadline", uiThreadOnly: true, terminateBeforeDeadline: true},
	} {
		t.Run(c.name, func(t *testing.T) { runBrowserStallCase(t, c) })
	}
}

func runBrowserStallCase(t *testing.T, c browserStallCase) {
	pages := startSocketPageServer(t) // registered first, so it outlives the controller
	l := startLiveWebview(t, pages.url)
	w, r := l.w, &l.w.renderRecovery
	tracker := newWebviewProcessTracker()
	// Runs after the controller closed and every suspended thread resumed.
	l.afterClose = append(l.afterClose, func() {
		if survivors := tracker.finish(t, 15*time.Second); len(survivors) > 0 {
			t.Errorf("WebView2 processes %v survived TerminateProcess", survivors)
		}
	})
	startMainThreadHeartbeat(t)
	if !l.main.pumpUntil(10*time.Second, func() bool { return len(pages.snapshot()) > 0 }) {
		t.Fatalf("the page never opened its websocket")
	}

	infos, err := w.chromium.ProcessInfos()
	if err != nil {
		t.Fatalf("process enumeration failed, so the browser process cannot be found: %v", err)
	}
	var browserID uint32
	var listed []string
	for _, info := range infos {
		tracker.add(info.ProcessID, 0)
		listed = append(listed, fmt.Sprintf("%s:%d", info.Kind, info.ProcessID))
		if info.Kind == edge.COREWEBVIEW2_PROCESS_KIND_BROWSER {
			browserID = info.ProcessID
		}
	}
	if browserID == 0 {
		t.Fatalf("no browser process is listed; processes: %s", strings.Join(listed, " "))
	}
	tracker.sweep()
	browser, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_TERMINATE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, browserID)
	if err != nil {
		t.Fatalf("cannot open the browser process to terminate it later: %v", err)
	}
	defer windows.CloseHandle(browser)

	var start time.Time
	if c.uiThreadOnly {
		owned, hostChildren := processWindowThreads(browserID, windows.HWND(w.hwnd))
		t.Logf("BROWSER_WINDOW_THREADS pid=%d owned(tid:windows)=%s underHostWindow(tid:windows)=%s",
			browserID, formatThreadCounts(owned), formatThreadCounts(hostChildren))
		// The thread that owns the controller's window under the host window
		// is the one the host talks to; without one, the thread owning the
		// most windows.
		var ui uint32
		for _, counts := range []map[uint32]int{hostChildren, owned} {
			for tid, n := range counts {
				if ui == 0 || n > counts[ui] {
					ui = tid
				}
			}
			if ui != 0 {
				break
			}
		}
		if ui == 0 {
			t.Fatalf("no thread of browser process %d owns a window, so there is no UI thread to suspend", browserID)
		}
		handle, err := suspendThread(ui)
		if err != nil {
			t.Fatalf("cannot suspend the browser's UI thread: %v", err)
		}
		l.addSuspended([]windows.Handle{handle})
		start = time.Now()
		t.Logf("BROWSER_UI_THREAD_SUSPENDED +0.000s pid=%d tid=%d ownsWindows=%d underHostWindow=%d processes: %s",
			browserID, ui, owned[ui], hostChildren[ui], strings.Join(listed, " "))
	} else {
		handles, err := suspendProcessThreads(browserID)
		if err != nil {
			t.Fatalf("cannot suspend the browser process: %v", err)
		}
		l.addSuspended(handles)
		start = time.Now()
		t.Logf("BROWSER_SUSPENDED +0.000s pid=%d threads=%d processes: %s", browserID, len(handles), strings.Join(listed, " "))
	}
	since := func(at time.Time) string { return fmt.Sprintf("+%.3fs", at.Sub(start).Seconds()) }

	o := &browserStallObserver{t: t, c: c, l: l, tracker: tracker, mainID: currentGoroutineID(), start: start,
		browser: browser, browserID: browserID, stop: make(chan struct{})}
	o.done.Add(1)
	go o.run()
	stopObserver := func() {
		select {
		case <-o.stop:
		default:
			close(o.stop)
			o.done.Wait()
		}
	}
	defer stopObserver()

	// Everything the main thread can see between pumps.
	pingSerial, pongSerial, navID := r.pingSerial, r.lastPongSerial, r.recoveryNavID
	shown := w.chromium
	finished := func() bool {
		if r.pingSerial != pingSerial {
			pingSerial = r.pingSerial
			t.Logf("PING serial=%d sent %s", pingSerial, since(r.lastPingAt))
		}
		if r.lastPongSerial != pongSerial {
			pongSerial = r.lastPongSerial
			t.Logf("PONG serial=%d %s", pongSerial, since(r.lastPongAt))
		}
		if r.recoveryNavID != navID {
			navID = r.recoveryNavID
			t.Logf("NAVIGATION_STARTED id=%d seen %s", navID, since(time.Now()))
		}
		// Every controller's first navigation hides it in a window that is
		// not shown; show each new one so its renderer gets pinged as before.
		if w.chromium != nil && w.chromium != shown && r.firstNavigationDone && !r.rebuildInFlight {
			shown = w.chromium
			t.Logf("NEW_CONTROLLER committed its first navigation; shown %s (result %s)", since(time.Now()), renderErrorCode(w.chromium.Show()))
		}
		action, at := o.taken()
		if action == "" {
			return false
		}
		if r.lastPongAt.After(at) && r.lastPongSerial == r.pingSerial && !r.rebuildInFlight {
			return true
		}
		gaveUp := len(l.logs.matching(func(line liveLogLine) bool { return strings.Contains(line.msg, giveUpText) })) > 0
		return gaveUp && time.Since(at) > 30*time.Second
	}
	recovered := l.main.pumpUntil(330*time.Second, finished)
	stopObserver()

	action, actionAt := o.taken()
	if action == "" {
		t.Errorf("the observer took no action within the test's bound, so the stall never ended")
	}
	if recovered && r.lastPongAt.After(actionAt) {
		t.Logf("RECOVERED %s: pong serial=%d, %s after the browser was %s",
			since(r.lastPongAt), r.lastPongSerial, r.lastPongAt.Sub(actionAt).Round(time.Millisecond), action)
		if infos, err := w.chromium.ProcessInfos(); err != nil {
			t.Logf("NEW_BROWSER process enumeration failed: %v", err)
		} else {
			listed = nil
			for _, info := range infos {
				tracker.add(info.ProcessID, 0)
				listed = append(listed, fmt.Sprintf("%s:%d", info.Kind, info.ProcessID))
				if info.Kind == edge.COREWEBVIEW2_PROCESS_KIND_BROWSER {
					t.Logf("NEW_BROWSER pid=%d sameAsOld=%v", info.ProcessID, info.ProcessID == browserID)
				}
			}
			t.Logf("NEW_BROWSER processes: %s", strings.Join(listed, " "))
		}
	} else {
		t.Logf("RECOVERED none: no pong after the browser was %s %s (watchdog: active=%v episode=%d rebuildInFlight=%v firstNavigationDone=%v pingSerial=%d lastPongSerial=%d attempts=%d)",
			action, since(actionAt), r.active, r.episode, r.rebuildInFlight, r.firstNavigationDone, r.pingSerial, r.lastPongSerial, w.webviewRecoveryAttempts)
	}

	o.mu.Lock()
	t.Logf("MAIN_THREAD_STALLS [%s] (3s or longer without pumping)", strings.Join(o.stalls, " "))
	o.mu.Unlock()
	if action != "" {
		t.Logf("STALL_ENDED_BY %s %s", action, since(actionAt))
	}
	hangLines := l.logs.matching(func(line liveLogLine) bool { return browserStallMarks[0].match.MatchString(line.msg) })
	captureLines := l.logs.matching(func(line liveLogLine) bool { return browserStallMarks[1].match.MatchString(line.msg) })
	navigateLines := l.logs.lines(logRenavRequested)
	rebuildLines := l.logs.lines(logRebuilding)
	if len(hangLines) > 0 && len(captureLines) > 0 {
		t.Logf("CAPTURE_CALLS_MS %d (BrowserProcessID and the process enumeration, between the hang line and the capture line)",
			captureLines[0].at.Sub(hangLines[0].at).Milliseconds())
	}
	if len(captureLines) > 0 && len(navigateLines) > 0 {
		t.Logf("NAVIGATE_CALL_MS %d (from the capture line to the re-navigation line)", navigateLines[0].at.Sub(captureLines[0].at).Milliseconds())
	}
	for _, event := range pages.snapshot() {
		relative := ""
		if len(rebuildLines) > 0 {
			relative += fmt.Sprintf("; %dms after the first rebuilding-controller line", event.at.Sub(rebuildLines[0].at).Milliseconds())
		}
		if action != "" {
			relative += fmt.Sprintf("; %dms after the browser was %s", event.at.Sub(actionAt).Milliseconds(), action)
		}
		t.Logf("WEBSOCKET conn=%d %s %s%s", event.conn, since(event.at), event.what, relative)
	}
	self := uint32(os.Getpid())
	for _, p := range tracker.startedSince(start) {
		kind := "child of " + strconv.FormatUint(uint64(p.parent), 10)
		switch p.parent {
		case 0:
			kind = "listed by WebView2"
		case self:
			kind = "started by this test process (a browser process)"
		}
		t.Logf("PROCESS_STARTED pid=%d first seen %s, %s (seen by a sweep every 1s)", p.pid, since(p.at), kind)
	}
	for _, mark := range browserStallMarks {
		for _, line := range l.logs.matching(func(line liveLogLine) bool { return mark.match.MatchString(line.msg) }) {
			t.Logf("%s %s %s %v", mark.label, since(line.at), line.msg, line.attrs)
		}
	}
	lines, records := readLiveBreadcrumb(l.dir)
	for i, record := range records {
		if record["event"] == renderForensicsEventHang {
			t.Logf("HANG_RECORD browserPid=%s matchesStalled=%v", recordNumber(record["browserPid"]),
				recordNumber(record["browserPid"]) == strconv.FormatUint(uint64(browserID), 10))
		}
		t.Logf("BREADCRUMB %s", lines[i])
	}
	for _, line := range l.logs.matching(func(line liveLogLine) bool { return !line.at.Before(start) }) {
		t.Logf("TIMELINE %s %s %s %v", since(line.at), line.level, line.msg, line.attrs)
	}
}
