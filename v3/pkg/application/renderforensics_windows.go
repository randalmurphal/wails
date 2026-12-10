//go:build windows && !server

package application

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/wailsapp/wails/v3/internal/webview2/pkg/edge"
	"golang.org/x/sys/windows"
)

// Render-hang forensics — the Windows half. Every decision here is delegated
// to renderforensics.go, which is untagged and unit-tested; what lives here is
// the side effects: the COM enumeration, the dbghelp minidump write, and the
// files.
//
// The shape of the thing: beginRenderRecovery calls captureRenderHang on the
// main thread the moment a hang is declared. That does the COM work
// synchronously — GetProcessInfos has to run on the thread that owns the
// environment, and it is a cheap snapshot read — and hands the resulting plain
// values to a goroutine that writes the breadcrumb and the dumps. The
// goroutine is the whole point: the recovery escalation must proceed at its
// own pace whether or not capture succeeds, and a MiniDumpWriteDump of a
// wedged renderer can take seconds. If the deadline terminates the browser
// mid-dump the write fails, the failure is logged and
// breadcrumbed, and the episode record is still on disk.

// MINIDUMP_TYPE flags, from minidumpapiset.h. Only the four that matter for a
// hang are set: what is wanted is every thread's stack and enough module
// information to symbolise it, NOT the address space — MiniDumpWithFullMemory
// on a renderer would be hundreds of megabytes and would take long enough that
// the deadline could terminate the process before the write finished.
const (
	miniDumpNormal                = 0x00000000
	miniDumpWithUnloadedModules   = 0x00000020
	miniDumpWithProcessThreadData = 0x00000100
	miniDumpWithThreadInfo        = 0x00001000

	renderHangMiniDumpType = miniDumpNormal |
		miniDumpWithThreadInfo |
		miniDumpWithProcessThreadData |
		miniDumpWithUnloadedModules
)

var (
	moddbghelp            = syscall.NewLazyDLL("dbghelp.dll")
	procMiniDumpWriteDump = moddbghelp.NewProc("MiniDumpWriteDump")
)

// renderForensicsWriteMu serialises the directory work. Several windows can
// hang at once, and their capture goroutines would otherwise interleave an
// append, a trim and a retention sweep over the same two paths.
var renderForensicsWriteMu sync.Mutex

// renderDumpSkipped is writeRenderMiniDump's failure for an early dump it
// skipped at its last check.
const renderDumpSkipped = "skipped"

// renderForensicsDumpMu serialises all calls into dbghelp!MiniDumpWriteDump.
// DbgHelp is explicitly single-threaded per process; concurrent calls can
// corrupt memory.
var renderForensicsDumpMu sync.Mutex

// renderForensicsPIDs coalesces duplicate minidump captures for the same
// renderer PID when multiple windows hang at the same time.
var renderForensicsPIDs = renderForensicsPIDLimiter{cooldown: renderForensicsPIDCooldown}

// renderHangCapture is everything the capture goroutine needs, in plain
// values. Deliberately holds no COM reference and no pointer back into the
// window: by the time it runs, the controller it describes may already have
// been closed and replaced.
type renderHangCapture struct {
	dir            string
	episode        uint64
	window         uint64
	reason         string
	runtimeVersion string
	browserPID     uint32
	processes      []renderForensicsProcess
	targets        []renderForensicsProcess
	captureError   string
	state          *renderHangState
}

// captureRenderHang opens the forensic record for a hang episode and kicks off
// the dump writes. Main thread only, and never blocking: the COM calls are
// snapshot reads and everything after them is on a goroutine.
func (w *windowsWebviewWindow) captureRenderHang(episode uint64, reason string) {
	dir := globalApplication.options.Windows.RenderForensicsDir
	if !w.renderForensics.claimCapture(dir, episode, time.Now()) {
		if dir == "" {
			globalApplication.info("webview2: render-hang forensics are disabled; set Options.Windows.RenderForensicsDir to capture renderer minidumps",
				"window", w.parent.id, "episode", episode)
		}
		return
	}

	capture := renderHangCapture{
		dir:     dir,
		episode: episode,
		window:  uint64(w.parent.id),
		reason:  reason,
		state:   w.renderHangSnapshot(),
	}
	if w.chromium == nil {
		capture.captureError = "process enumeration unavailable: the window has no WebView2 instance"
	} else {
		capture.runtimeVersion = w.chromium.RuntimeVersion()
		// The pid of the browser handle held for the deadline; no WebView2
		// call reads it at hang time.
		if capture.browserPID = w.renderRecovery.termination.heldPID(); capture.browserPID == 0 {
			capture.captureError = "browser process id unavailable: no browser process handle is held"
		}
		// The process snapshot hangs off the environment, not the controller,
		// so it is readable even on the not-ready path above.
		infos, err := w.chromium.ProcessInfos()
		if err != nil {
			// Old runtime, or no environment yet. Degrade: the breadcrumb
			// still records the episode, there is just nothing safe to dump.
			capture.captureError = appendCaptureError(capture.captureError,
				"process enumeration unavailable: "+err.Error())
		} else {
			capture.processes = renderProcessesFromEdge(infos)
		}
	}

	capture.targets = renderDumpTargets(capture.processes, capture.browserPID)
	if len(capture.targets) == 0 {
		globalApplication.error(
			"webview2: render-hang forensics for window %v episode %d found no process to dump (%s); writing a breadcrumb only",
			w.parent.id, episode, capture.captureError)
	} else {
		globalApplication.error(
			"webview2: capturing render-hang forensics for window %v episode %d; dumping %s",
			w.parent.id, episode, renderProcessSummary(capture.targets))
	}

	go func() {
		defer handlePanic()
		runRenderHangCapture(capture)
	}()
}

// recordRenderEpisodeClosed appends the episode's disposition. Called from
// endRenderRecovery for every path that closes an episode — a re-navigation
// that committed, the controller rebuild, a failed rebuild's retry, the window
// going away — so the breadcrumb always says how the episode ended and how
// long it took. No-op unless this episode was captured.
func (w *windowsWebviewWindow) recordRenderEpisodeClosed(episode uint64, outcome string) {
	dir := globalApplication.options.Windows.RenderForensicsDir
	if dir == "" {
		return
	}
	duration, ok := w.renderForensics.closeCapture(episode, time.Now())
	if !ok {
		return
	}
	record := renderForensicsRecord{
		Timestamp:  time.Now().UTC().Format(time.RFC3339Nano),
		Event:      renderForensicsEventEpisodeEnded,
		Episode:    episode,
		Window:     uint64(w.parent.id),
		Outcome:    outcome,
		DurationMs: duration.Milliseconds(),
	}
	go func() {
		defer handlePanic()
		appendRenderBreadcrumb(dir, record)
	}()
}

// renderProcessesFromEdge flattens the COM snapshot into the value type the
// breadcrumb and the dump decision use.
func renderProcessesFromEdge(infos []edge.ProcessInfo) []renderForensicsProcess {
	processes := make([]renderForensicsProcess, 0, len(infos))
	for _, info := range infos {
		role := renderProcessOther
		switch info.Kind {
		case edge.COREWEBVIEW2_PROCESS_KIND_RENDERER:
			role = renderProcessRenderer
		case edge.COREWEBVIEW2_PROCESS_KIND_BROWSER:
			role = renderProcessBrowser
		case edge.COREWEBVIEW2_PROCESS_KIND_GPU:
			role = renderProcessGPU
		}
		processes = append(processes, renderForensicsProcess{
			PID:  info.ProcessID,
			Kind: info.Kind.String(),
			Role: role,
		})
	}
	return processes
}

// appendCaptureError joins two capture problems into one breadcrumb field.
func appendCaptureError(existing, addition string) string {
	if existing == "" {
		return addition
	}
	return existing + "; " + addition
}

// runRenderHangCapture is the goroutine body: breadcrumb first, then dumps,
// then retention. The breadcrumb goes down before any dump is attempted on
// purpose — a dump can be cut off by the deadline terminating the browser,
// and the record of what was hung and why must survive that.
func runRenderHangCapture(capture renderHangCapture) {
	if err := os.MkdirAll(capture.dir, 0o755); err != nil {
		globalApplication.error("webview2: render-hang forensics directory is unusable (error %s)", renderErrorCode(err))
		return
	}
	// One stamp for every dump of this capture: it is what retention groups
	// a capture's files by.
	now := time.Now().UTC()

	appendRenderBreadcrumb(capture.dir, renderForensicsRecord{
		Timestamp:       now.Format(time.RFC3339Nano),
		Event:           renderForensicsEventHang,
		Episode:         capture.episode,
		Window:          capture.window,
		Reason:          capture.reason,
		RuntimeVersion:  capture.runtimeVersion,
		BrowserPID:      capture.browserPID,
		Processes:       renderProcessSummary(capture.processes),
		DumpTargets:     renderPIDList(capture.targets),
		Error:           capture.captureError,
		renderHangState: capture.state,
	})

	for _, target := range capture.targets {
		if !renderForensicsPIDs.claim(target.PID, time.Now()) {
			globalApplication.debug("webview2: skipping duplicate concurrent render-hang minidump",
				"pid", target.PID, "window", capture.window, "episode", capture.episode)
			continue
		}
		record := renderForensicsRecord{
			Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
			Event:     renderForensicsEventDump,
			Episode:   capture.episode,
			Window:    capture.window,
			PID:       target.PID,
			Kind:      target.Kind,
		}
		started := time.Now()
		name, size, failure := writeRenderMiniDump(capture.dir, renderForensicsDumpPrefix, now, target.Kind, target.PID, nil)
		record.File = name
		// How long the write took: the dump pauses the process it reads.
		record.DurationMs = time.Since(started).Milliseconds()
		if failure != "" {
			record.Result = renderForensicsResultFailed
			record.Error = failure
			globalApplication.error("webview2: render-hang minidump of %s pid %d failed: %s", target.Kind, target.PID, failure)
		} else {
			record.Result = renderForensicsResultOK
			record.Bytes = size
			globalApplication.info("webview2: render-hang minidump written",
				"kind", target.Kind, "pid", target.PID, "file", name, "bytes", size)
		}
		appendRenderBreadcrumb(capture.dir, record)
	}

	evictOldRenderDumps(capture.dir, renderForensicsDumpPrefix)
}

// writeRenderMiniDump dumps one process into an exclusively created file under
// dir and returns the file's name (never its path) and bytes written. On
// failure it returns a step name and an error number, safe to record as is.
// All DbgHelp calls are serialized process-wide because MiniDumpWriteDump is
// not thread-safe.
//
// The dump writer is held only around the native call. An early dump passes
// its job: it skips, returning renderDumpSkipped, if its stall ended or the
// writer is busy at that moment. A hang capture passes nil and waits.
func writeRenderMiniDump(dir, prefix string, now time.Time, kind string, pid uint32, job *renderStallJob) (string, int64, string) {

	// Find rather than Call-and-pray: LazyProc.Call panics when the DLL or
	// the entry point is missing, and this runs on a goroutine.
	if err := procMiniDumpWriteDump.Find(); err != nil {
		return "", 0, "dbghelp unavailable"
	}
	// PROCESS_VM_READ is the part that matters and the part a
	// LIMITED_INFORMATION fallback could not supply: without it dbghelp
	// cannot read the target's stacks, so there is no degraded mode to fall
	// back to. A refusal here is recorded and the capture moves on.
	handle, err := windows.OpenProcess(
		windows.PROCESS_QUERY_INFORMATION|windows.PROCESS_VM_READ, false, pid)
	if err != nil {
		return "", 0, "OpenProcess " + renderErrorCode(err)
	}
	defer func() { _ = windows.CloseHandle(handle) }()

	file, path, err := createUniqueRenderDumpFile(dir, prefix, now, kind, pid)
	name := filepath.Base(path)
	if err != nil {
		return name, 0, "create file " + renderErrorCode(err)
	}

	if job == nil {
		renderForensicsDumpMu.Lock()
	} else if !job.begin(renderForensicsDumpMu.TryLock) {
		_ = file.Close()
		_ = os.Remove(path)
		return name, 0, renderDumpSkipped
	}
	written, _, callErr := procMiniDumpWriteDump.Call(
		uintptr(handle),
		uintptr(pid),
		file.Fd(),
		uintptr(renderHangMiniDumpType),
		0, // ExceptionParam - none; this is a hang, not a crash
		0, // UserStreamParam
		0, // CallbackParam
	)
	renderForensicsDumpMu.Unlock()
	if written == 0 {
		_ = file.Close()
		// A failed dump leaves a truncated file behind that looks like
		// evidence and is not.
		_ = os.Remove(path)
		return name, 0, "MiniDumpWriteDump " + renderErrorCode(callErr)
	}
	info, statErr := file.Stat()
	if closeErr := file.Close(); closeErr != nil {
		return name, 0, "close file " + renderErrorCode(closeErr)
	}
	if statErr != nil {
		// The dump landed; only its size is unknown.
		return name, 0, ""
	}
	return name, info.Size(), ""
}

// appendRenderBreadcrumb appends one record to the JSONL log and enforces its
// size cap. Failures are logged and never fatal — forensics must not be able
// to take the app down.
func appendRenderBreadcrumb(dir string, record renderForensicsRecord) bool {
	line, err := renderForensicsLine(record)
	if err != nil {
		globalApplication.error("webview2: could not encode a render-hang breadcrumb: %v", err)
		return false
	}
	path := filepath.Join(dir, renderForensicsBreadcrumbFile)

	renderForensicsWriteMu.Lock()
	defer renderForensicsWriteMu.Unlock()

	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		globalApplication.error("webview2: could not open the render-hang breadcrumb log (error %s)", renderErrorCode(err))
		return false
	}
	_, writeErr := file.Write(line)
	closeErr := file.Close()
	if writeErr != nil {
		globalApplication.error("webview2: could not append to the render-hang breadcrumb log (error %s)", renderErrorCode(writeErr))
		return false
	}
	if closeErr != nil {
		globalApplication.error("webview2: could not close the render-hang breadcrumb log (error %s)", renderErrorCode(closeErr))
		return false
	}
	trimRenderBreadcrumbFile(path)
	return true
}

// trimRenderBreadcrumbFile rewrites the log with its newest half once it is
// over cap. Caller holds renderForensicsWriteMu.
func trimRenderBreadcrumbFile(path string) {
	info, err := os.Stat(path)
	if err != nil || info.Size() <= renderForensicsBreadcrumbMaxBytes {
		return
	}
	content, err := os.ReadFile(path)
	if err != nil {
		globalApplication.error("webview2: could not read the render-hang breadcrumb log to trim it (error %s)", renderErrorCode(err))
		return
	}
	trimmed, changed := trimRenderBreadcrumbs(content, renderForensicsBreadcrumbMaxBytes)
	if !changed {
		return
	}
	if err := os.WriteFile(path, trimmed, 0o600); err != nil {
		globalApplication.error("webview2: could not trim the render-hang breadcrumb log (error %s)", renderErrorCode(err))
		return
	}
}

// evictOldRenderDumps enforces the dump retention bound of the series named by
// prefix, counted in captures. Only files of that series are candidates;
// anything else in the directory is left alone.
func evictOldRenderDumps(dir, prefix string) {
	renderForensicsWriteMu.Lock()
	defer renderForensicsWriteMu.Unlock()

	entries, err := os.ReadDir(dir)
	if err != nil {
		globalApplication.error("webview2: could not list the render-hang forensics directory (error %s)", renderErrorCode(err))
		return
	}
	var names []string
	for _, entry := range entries {
		if !entry.IsDir() && isRenderDumpFile(entry.Name(), prefix) {
			names = append(names, entry.Name())
		}
	}
	for _, name := range renderDumpsToEvict(names, prefix, renderForensicsDumpKeep) {
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			globalApplication.error("webview2: could not delete the old render-hang dump %s (error %s)", name, renderErrorCode(err))
			continue
		}
		globalApplication.info("webview2: deleted an old render-hang dump", "file", name)
	}
}

// windowsBrowserProcess is a browser process handle opened while its
// controller was healthy. SYNCHRONIZE and PROCESS_TERMINATE are all the
// deadline needs, and holding the handle keeps the pid from being reused.
type windowsBrowserProcess struct {
	id     uint32
	handle windows.Handle
}

func openRenderBrowserProcess(pid uint32) (renderBrowserProcess, error) {
	handle, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_TERMINATE, false, pid)
	if err != nil {
		return nil, err
	}
	return &windowsBrowserProcess{id: pid, handle: handle}, nil
}

func (p *windowsBrowserProcess) pid() uint32 { return p.id }

func (p *windowsBrowserProcess) terminate() error { return windows.TerminateProcess(p.handle, 1) }

func (p *windowsBrowserProcess) exited(wait time.Duration) (bool, error) {
	event, err := windows.WaitForSingleObject(p.handle, uint32(wait.Milliseconds()))
	return err == nil && event == windows.WAIT_OBJECT_0, err
}

func (p *windowsBrowserProcess) close() { _ = windows.CloseHandle(p.handle) }

// recordRenderDeadline appends what an episode's deadline did to the browser
// process: terminated it, or the reason it left it running (the cap, no
// handle, a refused or failed termination).
func (w *windowsWebviewWindow) recordRenderDeadline(result renderTerminationResult, navigationStarted bool) {
	dir := globalApplication.options.Windows.RenderForensicsDir
	if dir == "" {
		return
	}
	record := renderForensicsRecord{
		Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
		Event:     renderForensicsEventDeadline,
		Episode:   result.episode,
		Window:    uint64(w.parent.id),
		Reason:    fmt.Sprintf("navigationStarted=%v", navigationStarted),
		PID:       result.pid,
		Outcome:   result.outcome.String(),
		Result:    renderErrorCode(result.err),
	}
	go func() {
		defer handlePanic()
		appendRenderBreadcrumb(dir, record)
	}()
}

// renderStallDumpPIDs allows one early stall dump per browser process per
// renderStallDumpCooldown, across every window. It is separate from
// renderForensicsPIDs so that an early dump never stops the hang capture that
// may follow it from dumping the same browser.
var renderStallDumpPIDs = renderForensicsPIDLimiter{cooldown: renderStallDumpCooldown}

// captureRenderStall writes one minidump of the browser process for a stall
// the watchdog just noticed: since is when its oldest unanswered ping went
// out, and missed is how many pings are unanswered. Main thread only and
// never blocking. It makes no WebView2 call (the pid is the browser handle
// held since the controller was healthy) and takes no recovery action.
func (w *windowsWebviewWindow) captureRenderStall(since time.Time, missed uint64) {
	waitedMs := time.Since(since).Milliseconds()
	dir := globalApplication.options.Windows.RenderForensicsDir
	pid := w.renderRecovery.termination.heldPID()
	skip := ""
	switch {
	case dir == "":
		skip = "render forensics are disabled"
	case pid == 0:
		skip = "no browser process handle is held"
	case !renderStallDumpPIDs.claim(pid, time.Now()):
		skip = "this browser had an early dump in the last 10 minutes"
	}
	if skip != "" {
		globalApplication.debug("webview2: render stall; no early minidump",
			"window", w.parent.id, "missed", missed, "waitedMs", waitedMs, "why", skip)
		return
	}
	globalApplication.info("webview2: render stall; writing an early browser minidump",
		"window", w.parent.id, "browserPid", pid, "missed", missed, "waitedMs", waitedMs)
	record := renderForensicsRecord{
		Event:           renderForensicsEventStall,
		Window:          uint64(w.parent.id),
		Reason:          fmt.Sprintf("%d consecutive liveness pings unanswered; the oldest for %d ms", missed, waitedMs),
		PID:             pid,
		Kind:            "browser",
		renderHangState: w.renderHangSnapshot(),
	}
	job := newRenderStallJob()
	w.renderRecovery.stall.job = job
	go func() {
		defer handlePanic()
		start := writeRenderStallDump(dir, record, job)
		job.settle(start)
		if start != renderStallNotRecorded {
			evictOldRenderDumps(dir, renderForensicsStallDumpPrefix)
		}
	}()
}

// writeRenderStallDump writes the early dump and its breadcrumb record, unless
// the job is skipped, and reports what became of the record.
func writeRenderStallDump(dir string, record renderForensicsRecord, job *renderStallJob) renderStallStart {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		globalApplication.error("webview2: render-hang forensics directory is unusable (error %s)", renderErrorCode(err))
		return renderStallNotRecorded
	}
	now := time.Now().UTC()
	record.Timestamp = now.Format(time.RFC3339Nano)
	name, size, failure := writeRenderMiniDump(dir, renderForensicsStallDumpPrefix, now, record.Kind, record.PID, job)
	if failure == renderDumpSkipped {
		globalApplication.info("webview2: early stall minidump skipped", "pid", record.PID, "why", job.skipReason())
		return renderStallNotRecorded
	}
	record.File = name
	record.DurationMs = time.Since(now).Milliseconds()
	if failure != "" {
		record.Result = renderForensicsResultFailed
		record.Error = failure
		globalApplication.error("webview2: early stall minidump of browser pid %d failed: %s", record.PID, failure)
	} else {
		record.Result = renderForensicsResultOK
		record.Bytes = size
		globalApplication.info("webview2: early stall minidump written", "pid", record.PID, "file", name, "bytes", size)
	}
	if !appendRenderBreadcrumb(dir, record) {
		return renderStallRecordFailed
	}
	return renderStallRecorded
}

// reportRenderStall logs the slowest pong of the last minute when it was slow,
// and reports the stall that just ended, if any: a breadcrumb record when that
// stall got an early dump, written after the dump's own record. Main thread
// only.
func (w *windowsWebviewWindow) reportRenderStall() {
	r := &w.renderRecovery
	if slowest, serial, slow := r.stall.slowPong(time.Now()); slow {
		globalApplication.info("webview2: slowest render liveness pong in the last minute",
			"window", w.parent.id, "latencyMs", slowest.Milliseconds(), "serial", serial)
	}
	ended, ok := r.stall.takeEnd()
	if !ok {
		return
	}
	if ended.job == nil {
		globalApplication.debug("webview2: render stall ended",
			"window", w.parent.id, "how", ended.how, "waitedMs", ended.waited.Milliseconds())
		return
	}
	globalApplication.info("webview2: render stall ended",
		"window", w.parent.id, "how", ended.how, "waitedMs", ended.waited.Milliseconds())
	record := renderForensicsRecord{
		Timestamp:  time.Now().UTC().Format(time.RFC3339Nano),
		Event:      renderForensicsEventStallEnded,
		Window:     uint64(w.parent.id),
		Outcome:    ended.how,
		DurationMs: ended.waited.Milliseconds(),
	}
	if ended.how == renderStallEndedEscalated && r.active {
		record.Episode = r.episode
	}
	dir := globalApplication.options.Windows.RenderForensicsDir
	go func() {
		defer handlePanic()
		switch ended.job.startRecord(time.Minute) {
		case renderStallRecorded:
			appendRenderBreadcrumb(dir, record)
		case renderStallRecordFailed:
			globalApplication.error("webview2: early stall end not recorded: its start record could not be written")
		}
	}()
}
