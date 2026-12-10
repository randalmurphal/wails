//go:build windows && !server && webview2_recovery_test && webview2_stall_provocation

package application

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/wailsapp/wails/v3/internal/webview2/pkg/edge"
	"github.com/wailsapp/wails/v3/pkg/w32"
	"golang.org/x/sys/windows"
)

// The stall provocations try to put the WebView2 browser process into one
// state: its UI thread still handles sent window messages but runs no
// Chromium tasks. The page keeps streaming over its websocket, scripts get no
// completion, Close returns at once and the page's websocket gets a close
// frame, a new environment on the same folder comes up at once on the same
// browser process, and the controller is never created. Each provocation runs
// a bounded number of iterations under one shared detector and reports what
// it saw; one that never stalls is a result too.

// requireCIDesktop refuses to run a test that shows, focuses, activates,
// minimizes, or restores a window, or touches the clipboard, anywhere but a
// GitHub Actions runner.
func requireCIDesktop(t *testing.T) {
	t.Helper()
	if os.Getenv("GITHUB_ACTIONS") != "true" {
		t.Skip("this test shows, focuses, minimizes and restores windows and touches the clipboard; " +
			"it runs only where GITHUB_ACTIONS=true, never on a developer's desktop")
	}
}

// Browser arguments a downstream application passes through WindowsOptions:
// a loopback remote debugging port, site isolation and back/forward cache
// off, and background services off.
var provocationDisabledFeatures = []string{
	"Translate", "AutofillServerCommunication", "MediaRouter", "DialMediaRouteProvider",
	"OptimizationHints", "IsolateOrigins", "site-per-process", "BackForwardCache",
	"Prerender2", "OverscrollHistoryNavigation",
}

func provocationBrowserArgs(t *testing.T) []string {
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

// streamPageServer serves a page that streams a websocket frame every 50ms,
// and counts the frames and records how each websocket ends.
type streamPageServer struct {
	url       string
	frames    atomic.Int64
	lastFrame atomic.Int64 // unix nanoseconds
	mu        sync.Mutex
	conns     []*websocket.Conn
	events    []socketEvent
}

const streamPage = `<!doctype html><p>stall provocation</p><script>
let n = 0;
const ws = new WebSocket("ws://" + location.host + "/ws");
ws.onopen = () => setInterval(() => ws.send(String(n++)), 50);
window.probeSocket = ws;
</script>`

func startStreamPageServer(t *testing.T) *streamPageServer {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("loopback listener: %v", err)
	}
	s := &streamPageServer{url: "http://" + listener.Addr().String() + "/"}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, streamPage)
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
				what := "ended without a close frame"
				if code := websocket.CloseStatus(err); code != -1 {
					what = fmt.Sprintf("close frame code=%d", code)
				}
				s.mu.Lock()
				s.events = append(s.events, socketEvent{id, time.Now(), what})
				s.mu.Unlock()
				return
			}
			s.frames.Add(1)
			s.lastFrame.Store(time.Now().UnixNano())
		}
	})
	server := &http.Server{Handler: mux}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() {
		_ = server.Close()
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, c := range s.conns {
			_ = c.CloseNow()
		}
	})
	return s
}

func (s *streamPageServer) opened() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.conns)
}

// endedAfter returns the first websocket end recorded after since.
func (s *streamPageServer) endedAfter(since time.Time) (socketEvent, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.events {
		if e.what != "opened" && e.at.After(since) {
			return e, true
		}
	}
	return socketEvent{}, false
}

func (s *streamPageServer) streaming(now time.Time) bool {
	return now.Sub(time.Unix(0, s.lastFrame.Load())) < time.Second
}

// stallDetector pings the current controller with ExecuteScript("1") and
// reports a stall when a script has had no completion for 3s while the page
// kept streaming. A goroutine off the main thread rescues the test: it
// terminates the browser when the main thread stops pumping for 10s, or when
// a watched controller setup passes its deadline.
type stallDetector struct {
	t       *testing.T
	l       *liveWebview
	pages   *streamPageServer
	tracker *webviewProcessTracker
	mainID  string

	// Main thread only.
	gen        int
	seq        uint64
	pending    map[uint64]time.Time
	lastSent   time.Time
	interval   time.Duration
	maxPending int
	completed  int
	maxLatency time.Duration
	stalls     int

	mu        sync.Mutex
	browserID uint32
	browser   windows.Handle
	rescues   []string

	setupDeadline atomic.Int64 // unix nanoseconds; 0 when no setup is watched
	stop          chan struct{}
	done          sync.WaitGroup
}

func newStallDetector(t *testing.T, l *liveWebview, pages *streamPageServer) *stallDetector {
	t.Helper()
	d := &stallDetector{t: t, l: l, pages: pages, tracker: newWebviewProcessTracker(), mainID: currentGoroutineID(),
		pending: map[uint64]time.Time{}, interval: 75 * time.Millisecond, maxPending: 8, stop: make(chan struct{})}
	l.afterClose = append(l.afterClose, func() {
		if survivors := d.tracker.finish(t, 15*time.Second); len(survivors) > 0 {
			t.Errorf("WebView2 processes %v survived TerminateProcess", survivors)
		}
	})
	startMainThreadHeartbeat(t)
	d.refreshBrowser()
	if d.browserID == 0 {
		t.Fatal("no browser process is listed for the controller")
	}
	d.done.Add(1)
	go d.rescue()
	// Runs before the controller closes: no rescue is left once cleanup
	// starts, so a stalled browser is terminated here, and the window is
	// marked closing so its process-failed handler starts no rebuild.
	t.Cleanup(func() {
		close(d.stop)
		d.done.Wait()
		l.w.windowClosing = true
		d.tracker.terminateAll()
		d.mu.Lock()
		if d.browser != 0 {
			_ = windows.CloseHandle(d.browser)
			d.browser = 0
		}
		d.mu.Unlock()
	})
	return d
}

// refreshBrowser holds a handle to the current controller's browser process.
func (d *stallDetector) refreshBrowser() {
	infos, err := d.l.w.chromium.ProcessInfos()
	if err != nil {
		d.t.Logf("process enumeration failed: %v", err)
		return
	}
	for _, info := range infos {
		d.tracker.add(info.ProcessID, 0)
		if info.Kind != edge.COREWEBVIEW2_PROCESS_KIND_BROWSER {
			continue
		}
		d.mu.Lock()
		if info.ProcessID != d.browserID {
			if h, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_TERMINATE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, info.ProcessID); err == nil {
				if d.browser != 0 {
					_ = windows.CloseHandle(d.browser)
				}
				d.browser, d.browserID = h, info.ProcessID
			}
		}
		d.mu.Unlock()
	}
	d.tracker.sweep()
}

// replaced forgets the scripts sent to a controller that is gone.
func (d *stallDetector) replaced() {
	d.gen++
	d.pending = map[uint64]time.Time{}
}

func (d *stallDetector) ping() {
	gen, id, sent := d.gen, d.seq+1, time.Now()
	d.seq, d.lastSent = id, sent
	d.pending[id] = sent
	err := d.l.w.chromium.EvalWithCompletion("1", func(uintptr, string) {
		if gen != d.gen {
			return
		}
		if _, ok := d.pending[id]; !ok {
			return
		}
		delete(d.pending, id)
		d.completed++
		if latency := time.Since(sent); latency > d.maxLatency {
			d.maxLatency = latency
		}
	})
	if err != nil {
		delete(d.pending, id)
	}
}

// tick sends the scripts that are due and reports a stall.
func (d *stallDetector) tick() bool {
	now := time.Now()
	for len(d.pending) < d.maxPending && (d.interval == 0 || now.Sub(d.lastSent) >= d.interval) {
		d.ping()
		if d.interval > 0 {
			break
		}
	}
	var oldest time.Time
	for _, sent := range d.pending {
		if oldest.IsZero() || sent.Before(oldest) {
			oldest = sent
		}
	}
	return !oldest.IsZero() && now.Sub(oldest) > 3*time.Second && d.pages.streaming(now)
}

// pumpFor pumps for up to limit and reports whether a stall was detected.
func (d *stallDetector) pumpFor(limit time.Duration) bool {
	stalled := false
	d.l.main.pumpUntil(limit, func() bool {
		stalled = d.tick()
		return stalled
	})
	return stalled
}

func (d *stallDetector) terminateBrowser(why string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.browser == 0 {
		return
	}
	err := windows.TerminateProcess(d.browser, 1)
	event, _ := windows.WaitForSingleObject(d.browser, 5000)
	d.rescues = append(d.rescues, why)
	d.t.Logf("BROWSER_TERMINATED pid=%d (%s) result=%s exitedWithin5s=%v",
		d.browserID, why, renderErrorCode(err), event == windows.WAIT_OBJECT_0)
}

func (d *stallDetector) rescue() {
	defer d.done.Done()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	blocked := false
	for i := 0; ; i++ {
		select {
		case <-d.stop:
			return
		case <-tick.C:
		}
		if i%10 == 0 {
			d.tracker.sweep()
		}
		now := time.Now()
		stale := now.Sub(time.Unix(0, heartbeatAt.Load()))
		if stale > 10*time.Second && !blocked {
			blocked = true
			d.t.Logf("HOST_MAIN_THREAD_BLOCKED for %s; its stack:\n%s", stale.Round(time.Second), goroutineStackOf(d.mainID))
			d.dumpAndSymbolize("host-blocked", 0, false) // no symbol download before the rescue
			d.terminateBrowser("the host's main thread stopped pumping for 10s")
		}
		if stale < time.Second {
			blocked = false
		}
		if deadline := d.setupDeadline.Load(); deadline != 0 && now.UnixNano() > deadline {
			d.setupDeadline.Store(0)
			d.terminateBrowser("a watched controller setup passed its deadline")
		}
	}
}

// dumpAndSymbolize writes minidumps of the browser and of this process,
// copies them to the artifact folder, and prints the stacks of the browser
// thread uiThread (every thread when 0) and of the host's main thread if the
// runner has a debugger and symbolize is set. Safe off the main thread.
func (d *stallDetector) dumpAndSymbolize(tag string, uiThread uint32, symbolize bool) {
	d.mu.Lock()
	browserID := d.browserID
	d.mu.Unlock()
	now := time.Now()
	type dump struct {
		name, failure string
		size          int64
	}
	results := make(chan [2]dump, 1)
	go func() {
		var out [2]dump
		out[0].name, out[0].size, out[0].failure = writeRenderMiniDump(d.l.dir, now, tag+"-browser", browserID)
		out[1].name, out[1].size, out[1].failure = writeRenderMiniDump(d.l.dir, now, tag+"-host", uint32(os.Getpid()))
		results <- out
	}()
	var dumps [2]dump
	select {
	case dumps = <-results:
	case <-time.After(60 * time.Second):
		d.t.Logf("DUMPS did not finish within 60s")
		return
	}
	artifacts := os.Getenv(renderForensicsArtifactEnv)
	for _, dmp := range dumps {
		d.t.Logf("DUMP %s bytes=%d failure=%q", dmp.name, dmp.size, dmp.failure)
		if artifacts != "" && dmp.name != "" {
			if content, err := os.ReadFile(filepath.Join(d.l.dir, dmp.name)); err == nil {
				_ = os.MkdirAll(artifacts, 0o755)
				_ = os.WriteFile(filepath.Join(artifacts, dmp.name), content, 0o600)
			}
		}
	}
	if !symbolize {
		return
	}
	cdb := findCDB()
	if cdb == "" {
		d.t.Logf("CDB not found on this runner; the dumps are in the workflow artifact")
		return
	}
	symbols := filepath.Join(os.TempDir(), "wails-stall-symbols")
	thread := "~*kn 60"
	if uiThread != 0 {
		thread = fmt.Sprintf("~~[0x%x]kn 80", uiThread)
	}
	d.t.Logf("CDB_BROWSER_STACK %s:\n%s", thread, runCDB(cdb, symbols, filepath.Join(d.l.dir, dumps[0].name), thread))
	host := fmt.Sprintf("~~[0x%x]kn 80", d.l.main.threadID)
	d.t.Logf("CDB_HOST_MAIN_THREAD_STACK:\n%s", runCDB(cdb, symbols, filepath.Join(d.l.dir, dumps[1].name), host))
	if artifacts != "" {
		all := runCDB(cdb, symbols, filepath.Join(d.l.dir, dumps[0].name), "~*kn 60")
		_ = os.WriteFile(filepath.Join(artifacts, dumps[0].name+".stacks.txt"), []byte(all), 0o600)
	}
}

func findCDB() string {
	for _, candidate := range []string{
		`C:\Program Files (x86)\Windows Kits\10\Debuggers\x64\cdb.exe`,
		`C:\Program Files\Windows Kits\10\Debuggers\x64\cdb.exe`,
	} {
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
	}
	if path, err := exec.LookPath("cdb.exe"); err == nil {
		return path
	}
	return ""
}

func runCDB(cdb, symbols, dump, command string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, cdb, "-z", dump,
		"-y", "srv*"+symbols+"*https://msdl.microsoft.com/download/symbols",
		"-c", command+"; q")
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Sprintf("%s\n(cdb: %v)", out, err)
	}
	return string(out)
}

// setupPhase matches the embed phase in a failed setup's log line.
var setupPhase = regexp.MustCompile(`phase ([a-z ]+), after`)

// investigate runs once a stall is detected: dumps, then each step of the
// target state in order, each printed as matching or differing.
func (d *stallDetector) investigate() string {
	t, w := d.t, d.l.w
	d.stalls++
	now := time.Now()
	t.Logf("STALL_DETECTED %d scripts pending, frames=%d, the page streamed within the last second", len(d.pending), d.pages.frames.Load())
	d.mu.Lock()
	browserID := d.browserID
	d.mu.Unlock()
	owned, hostChildren := processWindowThreads(browserID, windows.HWND(w.hwnd))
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
	t.Logf("BROWSER_WINDOW_THREADS pid=%d owned(tid:windows)=%s underHostWindow(tid:windows)=%s uiThread=%d",
		browserID, formatThreadCounts(owned), formatThreadCounts(hostChildren), ui)
	d.dumpAndSymbolize("stall", ui, true)

	firstDiff := 0
	step := 0
	check := func(desc string, ok bool, observed string) {
		step++
		verdict := "matches"
		if !ok {
			verdict = "differs"
			if firstDiff == 0 {
				firstDiff = step
			}
		}
		t.Logf("TARGET_STEP %d %s: %s (observed: %s)", step, verdict, desc, observed)
	}
	check("scripts get no completion while the page keeps streaming", true,
		fmt.Sprintf("oldest script pending over 3s at %s", now.Format("15:04:05.000")))

	opened := d.pages.opened()
	navErr := w.chromium.NavigateWithError(d.pages.url)
	committed := d.l.main.pumpUntil(3*time.Second, func() bool { return d.pages.opened() > opened })
	check("Navigate returns ok and nothing commits within 3s", navErr == nil && !committed,
		fmt.Sprintf("result=%s committed=%v", renderErrorCode(navErr), committed))

	closeStart := time.Now()
	if w.requestCancellation != nil {
		w.requestCancellation.close()
	}
	w.chromium.Close()
	closeTook := time.Since(closeStart)
	check("Close returns within 1s", closeTook < time.Second, closeTook.Round(time.Millisecond).String())

	d.l.main.pumpUntil(2*time.Second, func() bool { _, ok := d.pages.endedAfter(closeStart); return ok })
	end, ended := d.pages.endedAfter(closeStart)
	closeDelay := end.at.Sub(closeStart)
	check("the page's websocket gets close frame 1001 within 1s of Close",
		ended && end.what == "close frame code=1001" && closeDelay < time.Second,
		fmt.Sprintf("ended=%v %s after %s", ended, end.what, closeDelay.Round(time.Millisecond)))

	setupStart := time.Now()
	d.setupDeadline.Store(setupStart.Add(30 * time.Second).UnixNano())
	w.chromium = w.newChromium()
	d.replaced()
	ready := w.setupChromium(true)
	d.setupDeadline.Store(0)
	setupTook := time.Since(setupStart)
	phase := "none (setup succeeded)"
	for _, line := range d.l.logs.matching(func(line liveLogLine) bool {
		return !line.at.Before(setupStart) && strings.Contains(line.msg, "recovery configuration failed")
	}) {
		if m := setupPhase.FindStringSubmatch(line.msg); m != nil {
			phase = m[1]
		}
	}
	d.tracker.sweep()
	var newBrowsers []string
	self := uint32(os.Getpid())
	for _, p := range d.tracker.startedSince(setupStart) {
		if p.parent == self && p.at.Before(setupStart.Add(30*time.Second)) {
			newBrowsers = append(newBrowsers, strconv.FormatUint(uint64(p.pid), 10))
		}
	}
	check("a new environment on the same folder is created at once", ready || (phase != "environment pending" && phase != "none (setup succeeded)"),
		fmt.Sprintf("ready=%v phase=%q after %s", ready, phase, setupTook.Round(time.Millisecond)))
	check("the new environment reuses the same browser process", len(newBrowsers) == 0,
		fmt.Sprintf("new browser processes started during setup: [%s]", strings.Join(newBrowsers, " ")))
	check("the controller is never created within 30s", !ready && setupTook >= 30*time.Second,
		fmt.Sprintf("ready=%v after %s", ready, setupTook.Round(time.Millisecond)))

	result := "matches every step"
	if firstDiff != 0 {
		result = fmt.Sprintf("differs at step %d", firstDiff)
	}
	t.Logf("TARGET_RESULT %s", result)
	d.terminateBrowser("end of the stall investigation")
	return result
}

// report prints one provocation's summary line.
func (d *stallDetector) report(name string, iterations int, signature string, extra string) {
	d.mu.Lock()
	rescues := strings.Join(d.rescues, "; ")
	d.mu.Unlock()
	d.t.Logf("PROVOCATION %s iterations=%d stalls=%d scriptsCompleted=%d maxScriptLatencyMs=%d signature=%q rescues=[%s] %s",
		name, iterations, d.stalls, d.completed, d.maxLatency.Milliseconds(), signature, rescues, extra)
}

// stallHelperEnv makes the test binary act as the hung peer window.
const stallHelperEnv = "WAILS_STALL_HELPER"

var (
	procOpenClipboard                    = testUser32.NewProc("OpenClipboard")
	procEmptyClipboard                   = testUser32.NewProc("EmptyClipboard")
	procSetClipboardData                 = testUser32.NewProc("SetClipboardData")
	procCloseClipboard                   = testUser32.NewProc("CloseClipboard")
	procSetForegroundWindow              = testUser32.NewProc("SetForegroundWindow")
	procGetForegroundWindow              = testUser32.NewProc("GetForegroundWindow")
	procAllowSetForegroundWindow         = testUser32.NewProc("AllowSetForegroundWindow")
	procShowWindow                       = testUser32.NewProc("ShowWindow")
	cfUnicodeText                uintptr = 13
)

// TestStallHelperWindowProcess is the hung peer window, run as a child
// process. It creates a top-level window, takes the clipboard with delayed
// rendering or the foreground, reports, and then stops pumping messages
// until its parent closes its stdin.
func TestStallHelperWindowProcess(t *testing.T) {
	mode := os.Getenv(stallHelperEnv)
	if mode == "" {
		t.Skip("runs only as a child process of the stall provocations")
	}
	runtime.LockOSThread() // the window's thread is the one that stops pumping
	style := uint(w32.WS_OVERLAPPEDWINDOW)
	if mode == "focus" {
		style |= w32.WS_VISIBLE
	}
	hwnd := w32.CreateWindowEx(0, w32.MustStringToUTF16Ptr("STATIC"), w32.MustStringToUTF16Ptr("stall helper"),
		style, 100, 100, 320, 200, 0, 0, 0, nil)
	detail := ""
	switch mode {
	case "clipboard":
		open, _, _ := procOpenClipboard.Call(uintptr(hwnd))
		empty, _, _ := procEmptyClipboard.Call()
		_, _, setErr := procSetClipboardData.Call(cfUnicodeText, 0) // delayed rendering: no data until asked
		closed, _, _ := procCloseClipboard.Call()
		detail = fmt.Sprintf("open=%d empty=%d set=%v close=%d", open, empty, setErr, closed)
	case "focus":
		_, _, _ = procShowWindow.Call(uintptr(hwnd), 5) // SW_SHOW
		set, _, _ := procSetForegroundWindow.Call(uintptr(hwnd))
		detail = fmt.Sprintf("setForeground=%d", set)
	}
	// Let creation and activation settle, then stop pumping for good.
	deadline := time.Now().Add(300 * time.Millisecond)
	for time.Now().Before(deadline) {
		var msg w32.MSG
		for w32.PeekMessage(&msg, 0, 0, 0, 1) {
			w32.TranslateMessage(&msg)
			w32.DispatchMessage(&msg)
		}
		time.Sleep(10 * time.Millisecond)
	}
	foreground, _, _ := procGetForegroundWindow.Call()
	fmt.Printf("READY hwnd=%d foreground=%v %s\n", hwnd, foreground == uintptr(hwnd), detail)
	_, _ = io.Copy(io.Discard, os.Stdin)
	os.Exit(0)
}

type stallHelper struct {
	hwnd uintptr
	line string
}

// startStallHelper starts the hung peer window and returns once it reports.
// Cleanup closes its stdin and kills it if it has not exited 5s later.
func startStallHelper(t *testing.T, mode string) *stallHelper {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestStallHelperWindowProcess$", "-test.count=1")
	cmd.Env = append(os.Environ(), stallHelperEnv+"="+mode)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start the helper window process: %v", err)
	}
	_, _, _ = procAllowSetForegroundWindow.Call(uintptr(cmd.Process.Pid))
	exited := make(chan struct{})
	t.Cleanup(func() {
		_ = stdin.Close()
		select {
		case <-exited:
		case <-time.After(5 * time.Second):
			_ = cmd.Process.Kill()
			<-exited
		}
	})
	lines := make(chan string, 16)
	go func() {
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			lines <- scanner.Text()
		}
		close(lines)
		_ = cmd.Wait()
		close(exited)
	}()
	timeout := time.After(30 * time.Second)
	for {
		select {
		case line, ok := <-lines:
			if !ok {
				t.Fatal("the helper window process exited before it reported")
			}
			if strings.HasPrefix(line, "READY ") {
				h := &stallHelper{line: line}
				_, _ = fmt.Sscanf(line, "READY hwnd=%d", &h.hwnd)
				t.Logf("HELPER %s pid=%d %s", mode, cmd.Process.Pid, line)
				return h
			}
		case <-timeout:
			t.Fatal("the helper window process did not report within 30s")
		}
	}
}

// showHost shows the host window and moves focus into the page, which a
// clipboard read from the page requires.
func showHost(d *stallDetector) {
	w := d.l.w
	_, _, _ = procShowWindow.Call(uintptr(w.hwnd), 5) // SW_SHOW
	_, _, _ = procSetForegroundWindow.Call(uintptr(w.hwnd))
	w.chromium.MoveFocus(edge.COREWEBVIEW2_MOVE_FOCUS_REASON_PROGRAMMATIC)
}

// TestStallProvocation runs each provocation against a fresh controller with
// the downstream browser arguments, under the shared detector.
func TestStallProvocation(t *testing.T) {
	requireCIDesktop(t)
	for _, p := range []struct {
		name string
		run  func(t *testing.T, d *stallDetector)
	}{
		{"hung-peer-clipboard", provokeHungClipboard},
		{"hung-peer-focus", provokeHungFocus},
		{"lifecycle-race", provokeLifecycleRace},
		{"close-with-pending-work", provokeCloseWithPendingWork},
		{"long-polling", provokeLongPolling},
	} {
		t.Run(p.name, func(t *testing.T) {
			pages := startStreamPageServer(t)
			l := startLiveWebviewWith(t, liveOptions{
				firstURL:         pages.url,
				browserArgs:      provocationBrowserArgs(t),
				disabledFeatures: provocationDisabledFeatures,
				noWatchdog:       true,
			})
			d := newStallDetector(t, l, pages)
			if !l.main.pumpUntil(10*time.Second, func() bool { return pages.streaming(time.Now()) }) {
				t.Fatal("the page never started streaming over its websocket")
			}
			p.run(t, d)
		})
	}
}

// provokeHungClipboard: a hung window owns the clipboard with delayed
// rendering, and the page reads the clipboard. The browser asks the owner to
// render the data with a sent message, and waits on it.
func provokeHungClipboard(t *testing.T, d *stallDetector) {
	helper := startStallHelper(t, "clipboard")
	showHost(d)
	const read = `navigator.clipboard.readText().then(() => 0, () => 0); document.execCommand("paste"); 0`
	signature, iterations := "no stall", 0
	for ; iterations < 10; iterations++ {
		_ = d.l.w.chromium.EvalWithCompletion(read, func(uintptr, string) {})
		if d.pumpFor(5 * time.Second) {
			signature = d.investigate()
			break
		}
	}
	d.report("hung-peer-clipboard", iterations, signature, helper.line)
}

// provokeHungFocus: a hung window holds the foreground, and the host keeps
// taking it back and moving focus into the page, so focus and activation
// changes involve the hung window's thread.
func provokeHungFocus(t *testing.T, d *stallDetector) {
	helper := startStallHelper(t, "focus")
	signature, iterations := "no stall", 0
	for ; iterations < 50; iterations++ {
		showHost(d)
		if d.pumpFor(300 * time.Millisecond) {
			signature = d.investigate()
			break
		}
		_, _, _ = procSetForegroundWindow.Call(helper.hwnd)
		if d.pumpFor(300 * time.Millisecond) {
			signature = d.investigate()
			break
		}
	}
	if signature == "no stall" && d.pumpFor(5*time.Second) {
		signature = d.investigate()
	}
	d.report("hung-peer-focus", iterations, signature, helper.line)
}

// provokeLifecycleRace: minimize and restore in a tight loop so Hide,
// TrySuspend, Show, and Resume interleave before the suspend completion
// arrives, mixed with focus moves, bounds changes, and activation.
func provokeLifecycleRace(t *testing.T, d *stallDetector) {
	w := d.l.w
	w.windowShown = true // so resumeWebview shows the controller again
	showHost(d)
	rng := rand.New(rand.NewPCG(1, 2))
	start := time.Now()
	signature, iterations := "no stall", 0
	for ; iterations < 2000 && time.Since(start) < 15*time.Minute; iterations++ {
		_, _, _ = procShowWindow.Call(uintptr(w.hwnd), 6) // SW_MINIMIZE
		w.suspendWebview()
		if d.pumpFor(time.Duration(rng.IntN(20)) * time.Millisecond) {
			break
		}
		_, _, _ = procShowWindow.Call(uintptr(w.hwnd), 9) // SW_RESTORE
		w.resumeWebview()
		switch rng.IntN(3) {
		case 0:
			w.chromium.MoveFocus(edge.COREWEBVIEW2_MOVE_FOCUS_REASON_PROGRAMMATIC)
		case 1:
			w.chromium.ResizeWithBounds(&edge.Rect{Right: int32(200 + rng.IntN(600)), Bottom: int32(150 + rng.IntN(450))})
		case 2:
			_, _, _ = procSetForegroundWindow.Call(uintptr(w.hwnd))
		}
		if d.pumpFor(time.Duration(rng.IntN(30)) * time.Millisecond) {
			break
		}
	}
	// A stall shows only while the page streams, so end restored and watch.
	_, _, _ = procShowWindow.Call(uintptr(w.hwnd), 9)
	w.resumeWebview()
	if d.pumpFor(10 * time.Second) {
		signature = d.investigate()
	}
	d.report("lifecycle-race", iterations, signature, "")
}

// provokeCloseWithPendingWork: Close a controller with scripts and a
// navigation in flight (every other iteration also a suspend), then set up a
// new controller on the same window and folder at once.
func provokeCloseWithPendingWork(t *testing.T, d *stallDetector) {
	w := d.l.w
	signature, iterations := "no stall", 0
	var slow []string
	for ; iterations < 200; iterations++ {
		for i := 0; i < 5; i++ {
			_ = w.chromium.EvalWithCompletion("1", func(uintptr, string) {})
		}
		_ = w.chromium.NavigateWithError(d.pages.url)
		if iterations%2 == 1 {
			_ = w.chromium.Hide()
			_ = w.chromium.TrySuspend()
		}
		if w.requestCancellation != nil {
			w.requestCancellation.close()
		}
		w.chromium.Close()
		opened := d.pages.opened()
		setupStart := time.Now()
		d.setupDeadline.Store(setupStart.Add(30 * time.Second).UnixNano())
		w.chromium = w.newChromium()
		d.replaced()
		ready := w.setupChromium(true)
		d.setupDeadline.Store(0)
		if took := time.Since(setupStart); took > 5*time.Second || !ready {
			slow = append(slow, fmt.Sprintf("iteration %d: ready=%v after %s", iterations, ready, took.Round(time.Millisecond)))
		}
		if !ready {
			break
		}
		if !d.l.main.pumpUntil(10*time.Second, func() bool { return d.pages.opened() > opened }) {
			slow = append(slow, fmt.Sprintf("iteration %d: the new page did not open its websocket within 10s", iterations))
		}
		_ = w.chromium.Show()
		d.refreshBrowser()
		if d.pumpFor(200 * time.Millisecond) {
			signature = d.investigate()
			break
		}
	}
	d.report("close-with-pending-work", iterations, signature, fmt.Sprintf("slowOrFailedSetups=[%s]", strings.Join(slow, "; ")))
}

// provokeLongPolling: 100,000 scripts at the highest rate the host can keep
// 64 in flight, with the page streaming.
func provokeLongPolling(t *testing.T, d *stallDetector) {
	d.interval, d.maxPending = 0, 64
	start := time.Now()
	signature := "no stall"
	for d.completed < 100_000 && time.Since(start) < 20*time.Minute {
		if d.pumpFor(time.Second) {
			signature = d.investigate()
			break
		}
	}
	d.report("long-polling", int(d.seq), signature, fmt.Sprintf("elapsed=%s", time.Since(start).Round(time.Second)))
}
