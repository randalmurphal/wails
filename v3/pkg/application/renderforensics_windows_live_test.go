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
	// noBoot returns as soon as the watchdog is started, without waiting for
	// the first navigation.
	noBoot bool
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
	if opts.noBoot {
		return l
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

// renderRecordsOf returns every record of this event, in order.
func renderRecordsOf(records []map[string]any, event string) []map[string]any {
	var found []map[string]any
	for _, record := range records {
		if record["event"] == event {
			found = append(found, record)
		}
	}
	return found
}

// requireStallEscalated checks what a hang leaves behind once the watchdog
// noticed its stall one ping interval earlier: exactly one early dump of the
// held browser, written first, and a record saying that the
// stall escalated into the hang's episode.
func requireStallEscalated(t *testing.T, l *liveWebview, hang map[string]any) {
	t.Helper()
	var lines []string
	var records []map[string]any
	l.main.pumpUntil(10*time.Second, func() bool {
		lines, records = readLiveBreadcrumb(l.dir)
		return len(renderRecordsOf(records, renderForensicsEventStallEnded)) > 0
	})
	stalls := renderRecordsOf(records, renderForensicsEventStall)
	ended := renderRecordsOf(records, renderForensicsEventStallEnded)
	if len(stalls) != 1 || len(ended) != 1 {
		t.Errorf("%d early-stall and %d early-stall-ended records, want 1 of each:\n%s",
			len(stalls), len(ended), strings.Join(lines, "\n"))
		return
	}
	// The ended record and the hang record are written by two goroutines
	// started together, so only the early-stall record's place is fixed.
	if records[0]["event"] != renderForensicsEventStall {
		t.Errorf("the breadcrumb does not open with the early-stall record:\n%s", strings.Join(lines, "\n"))
	}
	stall := stalls[0]
	if stall["kind"] != "browser" || stall["result"] != renderForensicsResultOK ||
		recordNumber(stall["pid"]) != recordNumber(hang["browserPid"]) ||
		!strings.HasPrefix(fmt.Sprint(stall["file"]), renderForensicsStallDumpPrefix) {
		t.Errorf("the early-stall record is not a written dump of the held browser %v: %v", hang["browserPid"], stall)
	}
	if ended[0]["outcome"] != renderStallEndedEscalated || recordNumber(ended[0]["episode"]) != recordNumber(hang["episode"]) {
		t.Errorf("the early-stall-ended record does not say the stall escalated into episode %v: %v", hang["episode"], ended[0])
	}
	t.Logf("EARLY_STALL %v; ENDED %v", stall, ended[0])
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
	requireStallEscalated(t, l, hang)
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
	// The re-navigation recovered the page, so its deadline must not act.
	l.main.pumpUntil(renderRecoveryNavigateDeadline+time.Second, func() bool { return false })
	if passed := l.logs.lines(logDeadlinePassed); len(passed) > 0 {
		t.Errorf("the deadline acted although the re-navigation recovered the page: %v", passed[0].attrs)
	}
	if t.Failed() {
		t.Logf("breadcrumb records:\n%s", strings.Join(lines, "\n"))
	}
}

// holdingServer is a loopback HTTP server. It never answers the first request
// it reads, and keeps that connection open until the test ends. Every later
// request waits for release and is then answered with a small page, so a
// request that arrives before the (asynchronous) release is not lost.
type holdingServer struct {
	url      string
	listener net.Listener
	released chan struct{}
	closed   chan struct{}
	once     sync.Once
	held     atomic.Int32 // 1 once the first request is held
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
	s := &holdingServer{url: "http://" + listener.Addr().String() + "/", listener: listener,
		released: make(chan struct{}), closed: make(chan struct{})}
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
	if s.held.CompareAndSwap(0, 1) {
		return
	}
	select {
	case <-s.released:
	case <-s.closed:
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
	close(s.closed)
	_ = s.listener.Close()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, conn := range s.conns {
		_ = conn.Close()
	}
}

// The watchdog's log lines the live tests assert on.
const (
	logRenavRequested  = "webview2: render recovery re-navigation requested"
	logProbeDispatch   = "webview2: render recovery probe dispatch"
	logProbeCompleted  = "webview2: render recovery probe completed"
	logDeadlinePassed  = "webview2: render recovery deadline passed"
	logNotRecovered    = "webview2: render recovery re-navigation did not recover the page"
	logRebuilding      = "webview2: rebuilding controller"
	logAttemptFinished = "webview2: controller rebuild attempt finished"
	logRebuildDone     = "webview2: controller rebuild completed"
	logEpisodeClosed   = "webview2: render recovery episode closed"
	logStallDump       = "webview2: render stall; writing an early browser minidump"
	logSlowPong        = "webview2: slowest render liveness pong in the last minute"
)

// TestLiveRenderHangRebuild wedges a real WebView2 renderer after pointing the
// recovery re-navigation at a loopback server that never answers it, so the
// re-navigation cannot commit. The deadline must terminate the browser
// process the hang record names, and the controller must come back on a new
// browser process, load the page, and run a script only it was asked. The
// window is never shown.
func TestLiveRenderHangRebuild(t *testing.T) {
	l := startLiveWebview(t, liveProbePage)
	w, r := l.w, &l.w.renderRecovery
	server := startHoldingServer(t)
	// The first request is the re-navigation's and is never answered; the
	// rebuilt controller's boot navigation waits for the release and is
	// answered, even if it arrives before the asynchronous log hook fires.
	l.logs.onMessage(logRebuilding, server.release)
	// Without assets the resource filter is "*", and processRequest then only
	// adds request headers and returns, so this request goes to the network
	// like any other.
	w.lastNavigatedURL = server.url
	old := w.chromium
	oldBrowser := liveBrowserPID(t, w)
	t.Logf("suspended every renderer thread; processes: %s", l.suspendRenderers(t))

	required := []string{logRenavRequested, logProbeDispatch, logDeadlinePassed, logNotRecovered, logRebuilding, logAttemptFinished, logRebuildDone}
	var lines []string
	var records []map[string]any
	var hang, closed map[string]any
	complete := func() bool {
		lines, records = readLiveBreadcrumb(l.dir)
		hang = firstRenderRecord(records, renderForensicsEventHang)
		closed = firstRenderRecord(records, renderForensicsEventEpisodeEnded)
		if hang == nil || closed == nil || r.rebuildInFlight || !r.firstNavigationDone || w.chromium == old {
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
		t.Fatalf("within 150s of suspending the renderer, the hang did not run through to a rebuilt controller "+
			"(hang record=%v, episode-closed record=%v; log lines: %s; server held=%d answered=%d; "+
			"watchdog: active=%v episode=%d rebuildInFlight=%v firstNavigationDone=%v)",
			hang != nil, closed != nil, strings.Join(seen, " "), server.held.Load(), server.answered.Load(),
			r.active, r.episode, r.rebuildInFlight, r.firstNavigationDone)
	}
	requireStallEscalated(t, l, hang)
	episode := recordNumber(hang["episode"])
	if hangBrowser := recordNumber(hang["browserPid"]); hangBrowser != strconv.FormatUint(uint64(oldBrowser), 10) {
		t.Errorf("the hang record names browser %s, want the held browser %d: %s", hangBrowser, oldBrowser, lines[0])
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
	probe := only(logProbeDispatch)
	want(probe, "episode", episode)
	want(probe, "dispatch", "ok")
	want(probe, "navigationStarted", "true")

	deadline := only(logDeadlinePassed)
	want(deadline, "episode", episode)
	want(deadline, "outcome", renderTerminationDead.String())
	want(deadline, "browserPid", strconv.FormatUint(uint64(oldBrowser), 10))
	notRecovered := only(logNotRecovered)
	want(notRecovered, "navigationStarted", "true")
	// The deadline is armed just before the capture and the re-navigation
	// request, and reports after the exit wait.
	terminatedAfter := deadline.at.Sub(requested.at)
	t.Logf("TERMINATED %s after the re-navigation was requested", terminatedAfter.Round(time.Millisecond))
	if low, high := renderRecoveryNavigateDeadline-500*time.Millisecond,
		renderRecoveryNavigateDeadline+renderTerminationExitBound+time.Second; terminatedAfter < low || terminatedAfter > high {
		t.Errorf("the deadline reported %s after the re-navigation was requested, want %s to %s", terminatedAfter, low, high)
	}

	want(only(logRebuilding), "reason", renderWatchdogRebuildReason)
	attempt := only(logAttemptFinished)
	want(attempt, "ready", "true")
	want(attempt, "lastEpisode", episode)
	if recordNumber(closed["episode"]) != episode || closed["outcome"] != renderWatchdogRebuildReason {
		t.Errorf("the episode-closed record is not the hang episode closed by the claimed rebuild: %v", closed)
	}
	if terminated := firstRenderRecord(records, renderForensicsEventDeadline); terminated == nil ||
		terminated["outcome"] != renderTerminationDead.String() || recordNumber(terminated["pid"]) != strconv.FormatUint(uint64(oldBrowser), 10) {
		t.Errorf("no recovery-deadline record that terminated browser %d: %v", oldBrowser, terminated)
	}
	if server.answered.Load() == 0 {
		t.Errorf("the rebuilt controller committed a navigation, but not to the page it restored")
	}
	l.proveNewController(t, old, deadline.at.Add(10*time.Second))
	if newBrowser := liveBrowserPID(t, w); newBrowser == oldBrowser {
		t.Errorf("the rebuilt controller runs on the terminated browser's pid %d", oldBrowser)
	}
	for _, completion := range l.logs.lines(logProbeCompleted) {
		t.Logf("PROBE_COMPLETION %v", completion.attrs)
		want(completion, "accepted", "false")
	}
	if t.Failed() {
		t.Logf("breadcrumb records:\n%s", strings.Join(lines, "\n"))
	}
}

// liveBrowserPID returns the browser process id of the current controller.
func liveBrowserPID(t *testing.T, w *windowsWebviewWindow) uint32 {
	t.Helper()
	infos, err := w.chromium.ProcessInfos()
	if err != nil {
		t.Fatalf("process enumeration failed: %v", err)
	}
	for _, info := range infos {
		if info.Kind == edge.COREWEBVIEW2_PROCESS_KIND_BROWSER {
			return info.ProcessID
		}
	}
	t.Fatal("no browser process is listed for the controller")
	return 0
}

// proveNewController asks the current controller, which must not be old, to
// return a value no other controller was asked for, and fails unless the
// answer arrives by deadline.
func (l *liveWebview) proveNewController(t *testing.T, old *edge.Chromium, deadline time.Time) {
	t.Helper()
	w := l.w
	if w.chromium == old {
		t.Fatal("the controller was never replaced")
	}
	tag := fmt.Sprintf("recovered-%d", time.Now().UnixNano())
	want, got := strconv.Quote(tag), ""
	if err := w.chromium.EvalWithCompletion(strconv.Quote(tag), func(errorCode uintptr, result string) {
		if errorCode == 0 {
			got = result
		}
	}); err != nil {
		t.Fatalf("ExecuteScript on the new controller: %v", err)
	}
	l.main.pumpUntil(time.Until(deadline)+time.Second, func() bool { return got != "" })
	at := time.Now()
	if got != want || at.After(deadline) {
		t.Errorf("the new controller answered %q at %s, want %q by the deadline %s", got, at.Format(time.RFC3339Nano), want, deadline.Format(time.RFC3339Nano))
	} else {
		t.Logf("NEW_CONTROLLER answered its own script %s before the deadline", deadline.Sub(at).Round(time.Millisecond))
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

const socketPage = `<!doctype html><p>browser stall probe</p><script>window.probeSocket = new WebSocket("ws://" + location.host + "/ws");%s</script>`

// startSocketPageServer serves socketPage with extraScript added to its script.
func startSocketPageServer(t *testing.T, extraScript string) *socketPageServer {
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
		_, _ = fmt.Fprintf(w, socketPage, extraScript)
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

// Browser arguments a downstream application passes through WindowsOptions:
// a loopback remote debugging port, site isolation and back/forward cache
// off, and background services off.
var downstreamDisabledFeatures = []string{
	"Translate", "AutofillServerCommunication", "MediaRouter", "DialMediaRouteProvider",
	"OptimizationHints", "IsolateOrigins", "site-per-process", "BackForwardCache",
	"Prerender2", "OverscrollHistoryNavigation",
}

func downstreamBrowserArgs(t *testing.T) []string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("free port for remote debugging: %v", err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	return []string{
		"--disable-background-networking", "--disable-component-update", "--disable-default-apps",
		"--disable-sync", "--disable-domain-reliability", "--disable-client-side-phishing-detection",
		"--no-pings", "--no-experiments", "--no-default-browser-check", "--disk-cache-size=1048576",
		fmt.Sprintf("--remote-debugging-port=%d", port), "--remote-debugging-address=127.0.0.1",
	}
}

// mainThreadWatch records every stretch of 3s or longer in which the main
// thread did not pump. If it stops pumping for 60s, the watch terminates
// every tracked WebView2 process so the test can end.
type mainThreadWatch struct {
	mu     sync.Mutex
	spans  [][2]time.Time
	open   time.Time
	stop   chan struct{}
	done   sync.WaitGroup
	rescue bool
}

func watchMainThread(t *testing.T, tracker *webviewProcessTracker) *mainThreadWatch {
	t.Helper()
	startMainThreadHeartbeat(t)
	m := &mainThreadWatch{stop: make(chan struct{})}
	mainID := currentGoroutineID()
	m.done.Add(1)
	go func() {
		defer m.done.Done()
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		for i := 0; ; i++ {
			select {
			case <-m.stop:
				return
			case <-tick.C:
			}
			if i%10 == 0 {
				tracker.sweep()
			}
			last := time.Unix(0, heartbeatAt.Load())
			stale := time.Since(last)
			m.mu.Lock()
			switch {
			case stale >= 3*time.Second && m.open.IsZero():
				m.open = last
				t.Logf("MAIN_THREAD_STALL since %s; its stack:\n%s", last.Format(time.RFC3339Nano), goroutineStackOf(mainID))
			case stale < time.Second && !m.open.IsZero():
				m.spans = append(m.spans, [2]time.Time{m.open, last})
				m.open = time.Time{}
			}
			if stale > 60*time.Second && !m.rescue {
				m.rescue = true
				t.Logf("MAIN_THREAD_BLOCKED for 60s; terminating every tracked WebView2 process so the test can end")
				tracker.terminateAll()
			}
			m.mu.Unlock()
		}
	}()
	t.Cleanup(m.close)
	return m
}

func (m *mainThreadWatch) close() {
	select {
	case <-m.stop:
	default:
		close(m.stop)
		m.done.Wait()
	}
}

// stalls returns the stalls recorded so far that do not lie inside
// [allowFrom, allowTo], with a stall still open counted up to now.
func (m *mainThreadWatch) stalls(allowFrom, allowTo time.Time) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	spans := append([][2]time.Time(nil), m.spans...)
	if !m.open.IsZero() {
		spans = append(spans, [2]time.Time{m.open, time.Now()})
	}
	var found []string
	for _, span := range spans {
		if !allowFrom.IsZero() && !span[0].Before(allowFrom.Add(-time.Second)) && !span[1].After(allowTo.Add(time.Second)) {
			continue
		}
		found = append(found, fmt.Sprintf("%s for %s", span[0].Format("15:04:05.000"), span[1].Sub(span[0]).Round(time.Millisecond)))
	}
	if m.rescue {
		found = append(found, "blocked 60s and rescued")
	}
	return found
}

// liveRecoveryCase is one live webview whose browser the test stalls.
type liveRecoveryCase struct {
	l       *liveWebview
	pages   *socketPageServer
	tracker *webviewProcessTracker
	watch   *mainThreadWatch
	start   time.Time
}

func startLiveRecoveryCase(t *testing.T, extraScript string, opts liveOptions) *liveRecoveryCase {
	t.Helper()
	pages := startSocketPageServer(t, extraScript) // registered first, so it outlives the controller
	opts.firstURL = pages.url
	l := startLiveWebviewWith(t, opts)
	c := &liveRecoveryCase{l: l, pages: pages, tracker: newWebviewProcessTracker(), start: time.Now()}
	l.afterClose = append(l.afterClose, func() {
		if survivors := c.tracker.finish(t, 15*time.Second); len(survivors) > 0 {
			t.Errorf("WebView2 processes %v survived TerminateProcess", survivors)
		}
	})
	c.watch = watchMainThread(t, c.tracker)
	t.Cleanup(func() {
		if t.Failed() {
			for _, line := range l.logs.matching(func(line liveLogLine) bool { return !line.at.Before(c.start) }) {
				t.Logf("TIMELINE %s %s %s %v", line.at.Format("15:04:05.000"), line.level, line.msg, line.attrs)
			}
		}
	})
	if !l.main.pumpUntil(10*time.Second, func() bool { return len(pages.snapshot()) > 0 }) {
		t.Fatal("the page never opened its websocket")
	}
	return c
}

// stallBrowser suspends every thread of the current controller's browser
// process, or only the thread that owns the controller's window, and returns
// the browser's pid.
func (c *liveRecoveryCase) stallBrowser(t *testing.T, uiThreadOnly bool) uint32 {
	t.Helper()
	w := c.l.w
	pid := liveBrowserPID(t, w)
	c.tracker.add(pid, 0)
	c.tracker.sweep()
	if !uiThreadOnly {
		handles, err := suspendProcessThreads(pid)
		if err != nil {
			t.Fatalf("cannot suspend the browser process: %v", err)
		}
		c.l.addSuspended(handles)
		t.Logf("BROWSER_SUSPENDED pid=%d threads=%d", pid, len(handles))
		return pid
	}
	owned, hostChildren := processWindowThreads(pid, windows.HWND(w.hwnd))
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
		t.Fatalf("no thread of browser process %d owns a window", pid)
	}
	handle, err := suspendThread(ui)
	if err != nil {
		t.Fatalf("cannot suspend the browser's UI thread: %v", err)
	}
	c.l.addSuspended([]windows.Handle{handle})
	t.Logf("BROWSER_UI_THREAD_SUSPENDED pid=%d tid=%d owned(tid:windows)=%s underHostWindow(tid:windows)=%s",
		pid, ui, formatThreadCounts(owned), formatThreadCounts(hostChildren))
	return pid
}

// awaitDeadline pumps until the deadline reports on browser pid, calling
// during on every pump, and returns that report.
func (c *liveRecoveryCase) awaitDeadline(t *testing.T, pid uint32, during func()) liveLogLine {
	t.Helper()
	want := strconv.FormatUint(uint64(pid), 10)
	var found []liveLogLine
	if !c.l.main.pumpUntil(90*time.Second, func() bool {
		if during != nil {
			during()
		}
		found = c.l.logs.matching(func(line liveLogLine) bool {
			return line.msg == logDeadlinePassed && line.attrs["browserPid"] == want
		})
		return len(found) > 0
	}) {
		r := &c.l.w.renderRecovery
		t.Fatalf("within 90s no deadline acted on browser %d (watchdog: active=%v episode=%d pingSerial=%d lastPongSerial=%d standDown=%q)",
			pid, r.active, r.episode, r.pingSerial, r.lastPongSerial, r.standDownReason)
	}
	t.Logf("DEADLINE %v", found[0].attrs)
	return found[0]
}

// awaitRecovery checks that the deadline terminated browser pid and that the
// window came back on a new browser process: a new controller that loaded the
// page and answered its own script within 10s of the termination.
func (c *liveRecoveryCase) awaitRecovery(t *testing.T, old *edge.Chromium, pid uint32, during func()) time.Time {
	t.Helper()
	w, r := c.l.w, &c.l.w.renderRecovery
	deadline := c.awaitDeadline(t, pid, during)
	if deadline.attrs["outcome"] != renderTerminationDead.String() {
		t.Fatalf("the deadline did not terminate browser %d: %v", pid, deadline.attrs)
	}
	// The browser-exited event can reach the UI thread and start the rebuild
	// before the deadline goroutine logs, so the termination happened no
	// later than the first watchdog rebuild that started around the deadline.
	terminatedAt := deadline.at
	for _, line := range c.l.logs.lines(logRebuilding) {
		if line.attrs["reason"] == renderWatchdogRebuildReason && line.at.Before(terminatedAt) &&
			line.at.After(deadline.at.Add(-renderTerminationExitBound)) {
			terminatedAt = line.at
		}
	}
	reopened := func() bool {
		for _, e := range c.pages.snapshot() {
			if e.what == "opened" && e.at.After(terminatedAt) {
				return true
			}
		}
		return false
	}
	if !c.l.main.pumpUntil(30*time.Second, func() bool { return w.chromium != old && !r.rebuildInFlight && reopened() }) {
		t.Fatalf("within 30s of the termination the window did not come back (replaced=%v rebuildInFlight=%v pageReopened=%v)",
			w.chromium != old, r.rebuildInFlight, reopened())
	}
	c.l.proveNewController(t, old, terminatedAt.Add(10*time.Second))
	if newBrowser := liveBrowserPID(t, w); newBrowser == pid {
		t.Errorf("the new controller runs on the terminated browser's pid %d", pid)
	} else {
		c.tracker.add(newBrowser, 0)
		t.Logf("RECOVERED on browser %d, %s after the termination", newBrowser, time.Since(terminatedAt).Round(time.Millisecond))
	}
	for _, line := range c.l.logs.lines(logRebuilding) {
		if !line.at.Before(terminatedAt) && line.attrs["reason"] != renderWatchdogRebuildReason {
			t.Errorf("a rebuild after the termination gave reason %q, want %q", line.attrs["reason"], renderWatchdogRebuildReason)
		}
	}
	if gaveUp := c.l.logs.matching(func(line liveLogLine) bool {
		return strings.Contains(line.msg, "consecutive recovery attempts have not restored the webview")
	}); len(gaveUp) > 0 {
		t.Errorf("recovery gave up: %s", gaveUp[0].msg)
	}
	_, records := readLiveBreadcrumb(c.l.dir)
	found := false
	for _, record := range records {
		found = found || (record["event"] == renderForensicsEventDeadline && record["outcome"] == renderTerminationDead.String() &&
			recordNumber(record["pid"]) == strconv.FormatUint(uint64(pid), 10))
	}
	if !found && c.l.dir != "" {
		t.Errorf("no recovery-deadline record that terminated browser %d", pid)
	}
	return terminatedAt
}

// TestLiveBrowserStallRecovery stalls a real WebView2 browser process and
// checks that the watchdog's deadline terminates it and the window comes back
// on a new browser process, without the host's UI thread stalling. The window
// is never shown.
func TestLiveBrowserStallRecovery(t *testing.T) {
	for _, tc := range []struct {
		name          string
		uiThreadOnly  bool
		priorAttempts int
		blockHost     bool
	}{
		{name: "all-threads"},
		{name: "ui-thread", uiThreadOnly: true},
		// The episode spends the last attempt; the browser-exited event must
		// not charge again and refuse the rebuild.
		{name: "all-threads-two-earlier-attempts", priorAttempts: 2},
		// The host's UI thread is busy when the deadline passes; the
		// termination must not wait for it.
		{name: "all-threads-host-blocked-at-deadline", blockHost: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := startLiveRecoveryCase(t, "", liveOptions{})
			w := c.l.w
			old := w.chromium
			w.webviewRecoveryAttempts = tc.priorAttempts
			pid := c.stallBrowser(t, tc.uiThreadOnly)
			var blockedFrom, blockedTo time.Time
			during := func() {
				if tc.blockHost && blockedFrom.IsZero() && len(c.l.logs.lines(logRenavRequested)) > 0 {
					blockedFrom = time.Now()
					time.Sleep(8 * time.Second) // across the 5s deadline
					blockedTo = time.Now()
					t.Logf("HOST_BLOCKED from %s to %s", blockedFrom.Format("15:04:05.000"), blockedTo.Format("15:04:05.000"))
				}
			}
			terminatedAt := c.awaitRecovery(t, old, pid, during)
			if tc.blockHost && (terminatedAt.Before(blockedFrom) || terminatedAt.After(blockedTo)) {
				t.Errorf("the termination at %s did not happen while the host was blocked (%s to %s)",
					terminatedAt.Format("15:04:05.000"), blockedFrom.Format("15:04:05.000"), blockedTo.Format("15:04:05.000"))
			}
			if stalls := c.watch.stalls(blockedFrom, blockedTo); len(stalls) > 0 {
				t.Errorf("the host's UI thread stalled for 3s or longer: %v", stalls)
			}
		})
	}
}

// TestLiveBrowserStallCap stalls the browser three times in a row. The first
// two stalls are terminated and recovered; the third hits the cap, and the
// watchdog then leaves the stalled browser alone and stands down.
// TestLiveBrowserShortStall suspends the browser's UI thread for 12 s and
// resumes it. The watchdog notices the stall at the second unanswered ping,
// about 10 s in, and must write exactly one early dump of the browser, take
// no recovery action, record that the stall ended with a pong, and log the
// slow pong within the minute.
func TestLiveBrowserShortStall(t *testing.T) {
	c := startLiveRecoveryCase(t, "", liveOptions{})
	l, r := c.l, &c.l.w.renderRecovery
	old := l.w.chromium
	if !l.main.pumpUntil(30*time.Second, func() bool {
		return r.standDownReason == "" && r.lastPongSerial > 0 && r.termination.heldPID() != 0
	}) {
		t.Fatalf("the watchdog never armed with a held browser (standDown=%q lastPongSerial=%d heldPid=%d)",
			r.standDownReason, r.lastPongSerial, r.termination.heldPID())
	}
	// Suspend half a second before a ping is due, so the second unanswered
	// ping is counted about 10.5 s in, inside the 12 s.
	serial := r.pingSerial
	if !l.main.pumpUntil(2*renderPingInterval, func() bool { return r.pingSerial > serial }) {
		t.Fatal("no liveness ping went out within two ping intervals")
	}
	dispatched := time.Now()
	l.main.pumpUntil(renderPingInterval, func() bool { return time.Since(dispatched) >= renderPingInterval-500*time.Millisecond })
	pid := c.stallBrowser(t, true)
	suspendedAt := time.Now()
	l.main.pumpUntil(12*time.Second, func() bool { return false })
	l.resumeAll()
	t.Logf("RESUMED the browser's UI thread %s after suspending it", time.Since(suspendedAt).Round(time.Millisecond))

	var lines []string
	var records []map[string]any
	if !l.main.pumpUntil(15*time.Second, func() bool {
		lines, records = readLiveBreadcrumb(l.dir)
		return len(renderRecordsOf(records, renderForensicsEventStallEnded)) > 0
	}) {
		t.Fatalf("within 15s of the resume no early-stall-ended record (watchdog: pingSerial=%d lastPongSerial=%d):\n%s",
			r.pingSerial, r.lastPongSerial, strings.Join(lines, "\n"))
	}
	// Past the moment a hang would have been declared, had the stall gone on.
	l.main.pumpUntil(time.Until(suspendedAt.Add(renderPingHangDeadline+2*renderPingInterval)), func() bool { return false })
	lines, records = readLiveBreadcrumb(l.dir)
	t.Logf("breadcrumb records:\n%s", strings.Join(lines, "\n"))

	stalls := renderRecordsOf(records, renderForensicsEventStall)
	ended := renderRecordsOf(records, renderForensicsEventStallEnded)
	if len(stalls) != 1 {
		t.Errorf("%d early-stall records, want exactly 1", len(stalls))
	} else if stall := stalls[0]; stall["kind"] != "browser" || stall["result"] != renderForensicsResultOK ||
		recordNumber(stall["pid"]) != strconv.FormatUint(uint64(pid), 10) {
		t.Errorf("the early-stall record is not a written dump of browser %d: %v", pid, stall)
	}
	if dumps := l.logs.lines(logStallDump); len(dumps) != 1 {
		t.Errorf("%d %q lines, want 1", len(dumps), logStallDump)
	} else {
		t.Logf("EARLY_DUMP %v", dumps[0].attrs)
	}
	var onDisk []string
	if entries, err := os.ReadDir(l.dir); err == nil {
		for _, entry := range entries {
			if isRenderDumpFile(entry.Name(), renderForensicsStallDumpPrefix) {
				onDisk = append(onDisk, entry.Name())
			}
		}
	}
	if len(onDisk) != 1 {
		t.Errorf("%d early dump files on disk, want 1: %v", len(onDisk), onDisk)
	}
	if len(ended) != 1 {
		t.Errorf("%d early-stall-ended records, want exactly 1", len(ended))
	} else {
		outcome := fmt.Sprint(ended[0]["outcome"])
		waited, _ := ended[0]["durationMs"].(float64)
		t.Logf("STALL_ENDED %s (durationMs=%.0f)", outcome, waited)
		if !strings.HasPrefix(outcome, "pong after ") || waited < 10000 || waited > 15000 {
			t.Errorf("the stall did not end with a pong 10 to 15 s after its oldest unanswered ping: %v", ended[0])
		}
	}
	if hangs := renderRecordsOf(records, renderForensicsEventHang); len(hangs) > 0 || r.episode != 0 {
		t.Errorf("a short stall opened a recovery episode (episode=%d, hang records=%d)", r.episode, len(hangs))
	}
	for _, msg := range []string{logRenavRequested, logDeadlinePassed, logRebuilding} {
		if found := l.logs.lines(msg); len(found) > 0 {
			t.Errorf("a short stall took a recovery action: %s %v", msg, found[0].attrs)
		}
	}
	if l.w.chromium != old || liveBrowserPID(t, l.w) != pid {
		t.Errorf("a short stall replaced the controller or the browser (browser %d now %d)", pid, liveBrowserPID(t, l.w))
	}

	// The slow pong is logged when its minute ends, so this can take a minute.
	var slow []liveLogLine
	l.main.pumpUntil(renderSlowPongWindow+2*renderPingInterval, func() bool {
		slow = l.logs.lines(logSlowPong)
		return len(slow) > 0
	})
	if len(slow) != 1 {
		t.Errorf("%d %q lines, want 1", len(slow), logSlowPong)
	} else {
		latency, _ := strconv.Atoi(slow[0].attrs["latencyMs"])
		t.Logf("SLOW_PONG %v", slow[0].attrs)
		if latency < 10000 {
			t.Errorf("the slowest pong of the stalled minute took %d ms, want at least 10000", latency)
		}
	}
}

// TestLiveBrowserStallBeforeFirstNavigation stalls the browser while its first
// navigation is still loading. The handle taken at controller setup lets the
// deadline terminate it once the boot stand-down runs out, and the page then
// comes up on a new browser process.
func TestLiveBrowserStallBeforeFirstNavigation(t *testing.T) {
	server := startHoldingServer(t)
	l := startLiveWebviewWith(t, liveOptions{firstURL: server.url, noBoot: true})
	w, r := l.w, &l.w.renderRecovery
	// The first navigation is held; the rebuilt controller's waits for the
	// release and is answered.
	l.logs.onMessage(logRebuilding, server.release)
	if !l.main.pumpUntil(30*time.Second, func() bool { return server.held.Load() > 0 }) {
		t.Fatal("the first navigation never reached the loopback server")
	}
	if r.firstNavigationDone {
		t.Fatal("the held first navigation committed")
	}
	old := w.chromium
	oldBrowser := liveBrowserPID(t, w)
	if held := r.termination.heldPID(); held != oldBrowser {
		t.Fatalf("before the first navigation the watchdog holds browser %d, want %d", held, oldBrowser)
	}
	handles, err := suspendProcessThreads(oldBrowser)
	if err != nil {
		t.Fatalf("cannot suspend the browser process: %v", err)
	}
	l.addSuspended(handles)
	stalledAt := time.Now()
	t.Logf("BROWSER_SUSPENDED before the first navigation completed: pid=%d threads=%d", oldBrowser, len(handles))

	want := strconv.FormatUint(uint64(oldBrowser), 10)
	var passed []liveLogLine
	if !l.main.pumpUntil(150*time.Second, func() bool {
		passed = l.logs.matching(func(line liveLogLine) bool {
			return line.msg == logDeadlinePassed && line.attrs["browserPid"] == want
		})
		return len(passed) > 0
	}) {
		t.Fatalf("within 150s no deadline acted on browser %d (watchdog: active=%v episode=%d standDown=%q firstNavigationDone=%v)",
			oldBrowser, r.active, r.episode, r.standDownReason, r.firstNavigationDone)
	}
	t.Logf("DEADLINE %v, %s after the stall", passed[0].attrs, passed[0].at.Sub(stalledAt).Round(time.Second))
	if passed[0].attrs["outcome"] != renderTerminationDead.String() {
		t.Fatalf("the deadline did not terminate the browser: %v", passed[0].attrs)
	}
	if !l.main.pumpUntil(30*time.Second, func() bool { return w.chromium != old && !r.rebuildInFlight && r.firstNavigationDone }) {
		t.Fatalf("within 30s of the termination the page did not come up (replaced=%v rebuildInFlight=%v firstNavigationDone=%v)",
			w.chromium != old, r.rebuildInFlight, r.firstNavigationDone)
	}
	if server.answered.Load() == 0 {
		t.Error("the new controller committed a navigation, but not to the held page")
	}
	l.proveNewController(t, old, passed[0].at.Add(10*time.Second))
	if newBrowser := liveBrowserPID(t, w); newBrowser == oldBrowser {
		t.Errorf("the page came up on the terminated browser's pid %d", oldBrowser)
	} else {
		t.Logf("BOOT_STALL_RECOVERED on browser %d (was %d)", newBrowser, oldBrowser)
	}
}

func TestLiveBrowserStallCap(t *testing.T) {
	c := startLiveRecoveryCase(t, "", liveOptions{})
	w, r := c.l.w, &c.l.w.renderRecovery
	for cycle := 1; cycle <= 2; cycle++ {
		old := w.chromium
		pid := c.stallBrowser(t, false)
		c.awaitRecovery(t, old, pid, nil)
		c.l.showAndAwaitPong(t, time.Now(), fmt.Sprintf("the browser recovered from stall %d", cycle))
	}
	old := w.chromium
	pid := c.stallBrowser(t, false)
	deadline := c.awaitDeadline(t, pid, nil)
	if deadline.attrs["outcome"] != renderTerminationCapped.String() {
		t.Fatalf("the third deadline did %v, want the cap", deadline.attrs)
	}
	var capped map[string]any
	c.l.main.pumpUntil(5*time.Second, func() bool {
		_, records := readLiveBreadcrumb(c.l.dir)
		for _, record := range records {
			if record["event"] == renderForensicsEventDeadline && record["outcome"] == renderTerminationCapped.String() {
				capped = record
			}
		}
		return capped != nil
	})
	if capped == nil || recordNumber(capped["pid"]) != strconv.FormatUint(uint64(pid), 10) {
		t.Errorf("no recovery-deadline record that names browser %d as left running by the cap: %v", pid, capped)
	} else {
		t.Logf("CAPPED %v", capped)
	}
	browser, err := windows.OpenProcess(windows.SYNCHRONIZE, false, pid)
	if err != nil {
		t.Fatalf("cannot open the stalled browser %d: %v", pid, err)
	}
	defer windows.CloseHandle(browser)
	c.l.main.pumpUntil(3*time.Second, func() bool { return false })
	if event, _ := windows.WaitForSingleObject(browser, 0); event != uint32(windows.WAIT_TIMEOUT) {
		t.Errorf("the capped deadline still ended browser %d", pid)
	}
	terminations := c.l.logs.matching(func(line liveLogLine) bool {
		return line.msg == logDeadlinePassed && line.attrs["outcome"] == renderTerminationDead.String()
	})
	if len(terminations) != 2 {
		t.Errorf("%d terminations, want 2", len(terminations))
	}
	if w.chromium != old || r.active || r.rebuildInFlight {
		t.Errorf("the capped deadline changed the window (replaced=%v active=%v rebuildInFlight=%v)", w.chromium != old, r.active, r.rebuildInFlight)
	}
	if reason := r.termination.standDownReasonAt(time.Now()); reason != "browser termination cap reached" {
		t.Errorf("stand-down after the cap is %q, want the cap", reason)
	}
	if stalls := c.watch.stalls(time.Time{}, time.Time{}); len(stalls) > 0 {
		t.Errorf("the host's UI thread stalled for 3s or longer: %v", stalls)
	}
}

// TestLiveRenderHangSameOrigin wedges the renderer of a page served over
// loopback with the downstream browser arguments (site isolation off), so the
// recovery re-navigates to the same origin. It reports whether the
// re-navigation recovered the page or the deadline terminated the browser,
// and checks that the page came back without the host stalling. One variant
// registers a beforeunload handler, which makes the browser wait on the
// renderer before it starts a navigation.
func TestLiveRenderHangSameOrigin(t *testing.T) {
	for _, tc := range []struct{ name, script string }{
		{"plain", ""},
		{"beforeunload", `addEventListener("beforeunload", () => {});`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := startLiveRecoveryCase(t, tc.script, liveOptions{
				browserArgs:      downstreamBrowserArgs(t),
				disabledFeatures: downstreamDisabledFeatures,
			})
			w, r := c.l.w, &c.l.w.renderRecovery
			old := w.chromium
			oldBrowser := liveBrowserPID(t, w)
			t.Logf("suspended every renderer thread; processes: %s", c.l.suspendRenderers(t))
			// The path is read from the reason the episode closed. The
			// deadline's own line can come up to 2 s after the browser-exited
			// event already closed the episode and claimed the rebuild, so
			// its absence does not mean the re-navigation recovered.
			var closed []liveLogLine
			if !c.l.main.pumpUntil(120*time.Second, func() bool {
				closed = c.l.logs.lines(logEpisodeClosed)
				return len(closed) > 0
			}) {
				t.Fatalf("within 120s the episode did not end (active=%v episode=%d rebuildInFlight=%v)", r.active, r.episode, r.rebuildInFlight)
			}
			reason := closed[0].attrs["reason"]
			path := "the re-navigation recovered (" + reason + ")"
			proofBy := closed[0].at.Add(10 * time.Second)
			if reason == renderWatchdogRebuildReason {
				path = "the deadline terminated the browser"
				var passed []liveLogLine
				if !c.l.main.pumpUntil(30*time.Second, func() bool {
					passed = c.l.logs.lines(logDeadlinePassed)
					return w.chromium != old && !r.rebuildInFlight && len(passed) > 0
				}) {
					t.Fatalf("within 30s of the termination the window did not come back, or the deadline did not report "+
						"(replaced=%v rebuildInFlight=%v deadline lines=%d)", w.chromium != old, r.rebuildInFlight, len(passed))
				}
				if passed[0].attrs["outcome"] != renderTerminationDead.String() {
					t.Errorf("the deadline reported %v, want %q", passed[0].attrs, renderTerminationDead.String())
				}
				if reason := r.termination.standDownReasonAt(time.Now()); reason != "" {
					t.Errorf("the replacement controller's watchdog is stood down: %q", reason)
				}
				if newBrowser := liveBrowserPID(t, w); newBrowser == oldBrowser {
					t.Errorf("the replacement runs on the terminated browser's pid %d", oldBrowser)
				}
			} else if !c.l.main.pumpUntil(10*time.Second, func() bool { return !r.active && !r.rebuildInFlight }) {
				t.Fatalf("the episode closed (%s) but recovery did not settle", reason)
			}
			navigationStarted := "not reported"
			if lines := c.l.logs.lines(logNotRecovered); len(lines) > 0 {
				navigationStarted = lines[0].attrs["navigationStarted"]
			} else if lines := c.l.logs.lines(logProbeDispatch); len(lines) > 0 {
				navigationStarted = lines[0].attrs["navigationStarted"]
			}
			t.Logf("SAME_ORIGIN_RECOVERY %s: %s; navigationStarted=%s; old browser %d", tc.name, path, navigationStarted, oldBrowser)
			if w.chromium != old {
				c.l.proveNewController(t, old, proofBy)
			} else {
				c.l.showAndAwaitPong(t, time.Now(), "the re-navigated page")
			}
			if stalls := c.watch.stalls(time.Time{}, time.Time{}); len(stalls) > 0 {
				t.Errorf("the host's UI thread stalled for 3s or longer: %v", stalls)
			}
		})
	}
}
