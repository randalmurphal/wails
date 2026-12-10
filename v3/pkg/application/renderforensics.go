package application

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Render-hang forensics — the decision half.
//
// When the render watchdog declares a hang (webview_window_windows_renderwatch.go)
// the recovery escalation ends in a controller rebuild, and that rebuild's
// Close reaps the whole WebView2 process tree — the wedged renderer with it.
// Three incidents of this class have now been "recovered" by destroying the
// only evidence of why the renderer wedged. Between the moment the hang is
// declared and the moment the tree is reaped there is a window of at least
// renderRecoveryNavigateDeadline (5s), and typically much more, in which the
// renderer is stuck but its process is alive and dumpable. This is what fills
// that window.
//
// Like renderwatch_state.go, this file is deliberately untagged and free of
// every Windows dependency: retention, breadcrumb trimming and capture
// eligibility are the parts that have to be right, and they are unit-tested
// on any host. The COM enumeration and the dbghelp dump write live in
// renderforensics_windows.go, which owns every side effect.

const (
	// renderForensicsBreadcrumbFile is the append-only JSONL log written
	// beside the dumps. One record per event, one flat schema, so that a
	// support engineer can grep it.
	renderForensicsBreadcrumbFile = "render-hang-breadcrumbs.jsonl"

	// renderForensicsEpisodeKeep is how many hang captures keep their dumps.
	// One capture writes several files (renderer, browser, GPU), so retention
	// counts captures, not files: counting files would let one capture evict
	// the previous one. Dumps of this shape (thread stacks, no full memory)
	// run tens of megabytes each; keeping three captures means a repeat
	// within one session still leaves the first occurrence on disk.
	renderForensicsEpisodeKeep = 3

	// renderForensicsBreadcrumbMaxBytes caps the breadcrumb log. Records are
	// a few hundred bytes, so this is thousands of episodes — far more than
	// any real deployment produces — and the cap exists so an app that
	// somehow loops cannot fill a disk.
	renderForensicsBreadcrumbMaxBytes = 256 * 1024

	// renderForensicsDumpPrefix / renderForensicsDumpSuffix bound the file
	// names retention is allowed to delete. Retention never removes anything
	// it did not write.
	renderForensicsDumpPrefix = "renderer-hang-"
	renderForensicsDumpSuffix = ".dmp"

	// renderForensicsPIDCooldown coalesces duplicate minidump requests for the
	// same renderer PID when multiple windows hang simultaneously.
	renderForensicsPIDCooldown = 10 * time.Second
)

// Breadcrumb event names. Stable strings — they are what an operator greps
// for — so they are constants rather than literals at the call sites.
const (
	renderForensicsEventHang         = "hang"
	renderForensicsEventDump         = "dump"
	renderForensicsEventEpisodeEnded = "episode-closed"
)

// renderProcessRole is what the dump decision reads, so that the decision
// does not depend on how the COM enum happens to render itself.
type renderProcessRole uint8

const (
	renderProcessOther renderProcessRole = iota
	renderProcessBrowser
	renderProcessRenderer
	renderProcessGPU
)

// renderForensicsProcess is one WebView2 process as the breadcrumb sees it.
// Kind is the display spelling, and also the kind part of a dump file name.
type renderForensicsProcess struct {
	PID  uint32
	Kind string
	Role renderProcessRole
}

// renderForensicsRecord is the one and only breadcrumb schema. Every event
// shares ts/event/episode/window; the rest is omitempty. One shape means a
// support engineer learns one shape.
type renderForensicsRecord struct {
	Timestamp string `json:"ts"`
	Event     string `json:"event"`
	Episode   uint64 `json:"episode"`
	Window    uint64 `json:"window"`

	// Episode-open fields.
	Reason         string `json:"reason,omitempty"`
	RuntimeVersion string `json:"runtimeVersion,omitempty"`
	BrowserPID     uint32 `json:"browserPid,omitempty"`
	Processes      string `json:"processes,omitempty"`
	DumpTargets    string `json:"dumpTargets,omitempty"`

	// The main-thread snapshot taken when the hang was declared. Embedded so
	// its fields stay at the top level of the one flat schema; nil on every
	// other event, which leaves them out.
	*renderHangState

	// Dump-attempt fields. File is the bare file name, never a path.
	PID    uint32 `json:"pid,omitempty"`
	Kind   string `json:"kind,omitempty"`
	File   string `json:"file,omitempty"`
	Result string `json:"result,omitempty"`
	Bytes  int64  `json:"bytes,omitempty"`

	// Episode-close fields.
	Outcome    string `json:"outcome,omitempty"`
	DurationMs int64  `json:"durationMs,omitempty"`

	// Set on any record describing something that did not work — a failed
	// enumeration, a refused OpenProcess, a dump that never landed.
	Error string `json:"error,omitempty"`
}

// renderHangState is the host's view of the window at the moment a hang is
// declared. It answers "what did the host believe, and what did the window
// and WebView2 report" without the dump having to. Every field is a number,
// a flag, or a fixed string from this package: nothing here may carry page
// content, a URL, a title or a path.
type renderHangState struct {
	// Watchdog counters and flags.
	PingSerial        uint64 `json:"pingSerial"`
	LastPongSerial    uint64 `json:"lastPongSerial"`
	LastPongAgeMs     int64  `json:"lastPongAgeMs"`
	LastPingSentAgeMs int64  `json:"lastPingSentAgeMs"` // -1 when no ping was ever dispatched
	NonPongStreak     int    `json:"nonPongStreak"`
	StandDownReason   string `json:"standDownReason,omitempty"`
	HostSuspended     bool   `json:"hostSuspended"`
	RebuildInFlight   bool   `json:"rebuildInFlight"`
	RecoveryPending   bool   `json:"recoveryPending"`
	Attempts          int    `json:"attempts"`

	// Host window, read with plain user32 calls.
	WindowStyle  string `json:"windowStyle"`
	Minimized    bool   `json:"minimized"`
	Maximized    bool   `json:"maximized"`
	Visible      bool   `json:"visible"`
	Focused      bool   `json:"focused"`
	ClientWidth  int32  `json:"clientWidth"`
	ClientHeight int32  `json:"clientHeight"`

	// WebView2 getters, each rendered by renderProbeResult: the value, or
	// the HRESULT the getter failed with.
	WebviewSuspended  string `json:"webviewSuspended"`
	MemoryTargetLevel string `json:"memoryTargetLevel"`
	ControllerVisible string `json:"controllerVisible"`
}

// renderErrorCode reduces an error to something safe to record: the HRESULT
// or Win32 error number when there is one, and a fixed word otherwise. Error
// strings are never recorded, because an os error carries the path it was
// about.
func renderErrorCode(err error) string {
	if err == nil {
		return ""
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return fmt.Sprintf("0x%08x", uint32(errno))
	}
	return "unavailable"
}

// renderResultCode renders the outcome of a call for a log line: "ok", the
// HRESULT, or "unavailable".
func renderResultCode(err error) string {
	if err == nil {
		return "ok"
	}
	return renderErrorCode(err)
}

// renderProbeResult renders one WebView2 getter for the hang snapshot: the
// value when the getter succeeded, "hr=0x..." when it failed with an HRESULT,
// and "unavailable" when it could not be called (old runtime, no controller).
func renderProbeResult(value string, err error) string {
	if err == nil {
		return value
	}
	code := renderErrorCode(err)
	if code == "unavailable" {
		return code
	}
	return "hr=" + code
}

// Result values for dump records.
const (
	renderForensicsResultOK     = "ok"
	renderForensicsResultFailed = "failed"
)

// renderForensicsLine marshals a record into the single newline-terminated
// line that gets appended to the JSONL log.
func renderForensicsLine(record renderForensicsRecord) ([]byte, error) {
	encoded, err := json.Marshal(record)
	if err != nil {
		return nil, err
	}
	return append(encoded, '\n'), nil
}

// renderForensicsState tracks which episode a capture has already been taken
// for, so that a second hang signal inside one episode cannot start a second
// set of dumps against the same processes. Main-thread only, like the rest of
// the render watchdog state.
type renderForensicsState struct {
	// lastEpisode is the highest episode number a capture has been claimed
	// for. Episode numbers only ever increase, so comparing against it is
	// both the same-episode guard and the out-of-order guard.
	lastEpisode uint64

	// open spans claimCapture to closeCapture, and is what stops an episode
	// close being recorded twice (endRenderRecovery is a no-op-if-not-active
	// call that several unrelated paths make).
	open bool

	// startedAt is when the captured episode was declared, and the base for
	// the duration in the close record.
	startedAt time.Time
}

// claimCapture reports whether this window should capture forensics for
// episode now. False when forensics are disabled (no directory configured),
// and false for an episode already claimed.
func (s *renderForensicsState) claimCapture(dir string, episode uint64, now time.Time) bool {
	if dir == "" || episode == 0 || episode <= s.lastEpisode {
		return false
	}
	s.lastEpisode = episode
	s.open = true
	s.startedAt = now
	return true
}

// closeCapture reports how long the captured episode lasted, and false when
// this episode was never captured or has already been closed out.
func (s *renderForensicsState) closeCapture(episode uint64, now time.Time) (time.Duration, bool) {
	if !s.open || episode == 0 || episode != s.lastEpisode {
		return 0, false
	}
	s.open = false
	elapsed := now.Sub(s.startedAt)
	if elapsed < 0 {
		// A clock step backwards must not produce a negative duration in the
		// record; the episode is at least instantaneous.
		elapsed = 0
	}
	return elapsed, true
}

// renderDumpTargets picks the processes worth a minidump: every renderer,
// then the browser process, then the GPU process. A watchdog hang means a
// script request went unanswered, and the party that failed to answer can be
// the renderer, the browser process that relays the request, or the GPU
// process either of them is waiting on. Utility and helper processes are left
// out. Renderers go first because they are the dumps this capture has always
// taken.
//
// browserPID is the id the controller reported. It is added as the browser
// target when the enumeration did not list a browser process (an old runtime
// without process enumeration, or an enumeration that failed), so the
// browser process is dumped whenever its id is known.
func renderDumpTargets(processes []renderForensicsProcess, browserPID uint32) []renderForensicsProcess {
	var renderers, browsers, gpus []renderForensicsProcess
	for _, process := range processes {
		switch process.Role {
		case renderProcessRenderer:
			renderers = append(renderers, process)
		case renderProcessBrowser:
			browsers = append(browsers, process)
		case renderProcessGPU:
			gpus = append(gpus, process)
		}
	}
	if len(browsers) == 0 && browserPID != 0 {
		browsers = append(browsers, renderForensicsProcess{PID: browserPID, Kind: "browser", Role: renderProcessBrowser})
	}
	targets := append(renderers, browsers...)
	return append(targets, gpus...)
}

// renderProcessSummary renders the full process list for the breadcrumb, in
// the order the runtime reported it: "browser:1234 renderer:5678 gpu:9012".
func renderProcessSummary(processes []renderForensicsProcess) string {
	if len(processes) == 0 {
		return ""
	}
	parts := make([]string, 0, len(processes))
	for _, process := range processes {
		parts = append(parts, fmt.Sprintf("%s:%d", process.Kind, process.PID))
	}
	return strings.Join(parts, " ")
}

// renderPIDList renders just the pids, for the dumpTargets field and for the
// "capture starting" log line.
func renderPIDList(processes []renderForensicsProcess) string {
	if len(processes) == 0 {
		return ""
	}
	parts := make([]string, 0, len(processes))
	for _, process := range processes {
		parts = append(parts, fmt.Sprintf("%d", process.PID))
	}
	return strings.Join(parts, " ")
}

// renderDumpFileName is the name one dump gets:
// renderer-hang-<stamp>-<kind>-pid<pid>.dmp. The stamp is the moment the
// capture started, shared by every dump of that capture, so it is also what
// retention groups by. It is UTC and sorts lexicographically, so the
// directory listing is chronological even before retention looks at mtimes.
func renderDumpFileName(now time.Time, kind string, pid uint32) string {
	return fmt.Sprintf("%s%s-%s-pid%d%s",
		renderForensicsDumpPrefix,
		now.UTC().Format("20060102T150405.000Z"),
		kind,
		pid,
		renderForensicsDumpSuffix)
}

// createUniqueRenderDumpFile creates an exclusive minidump file under dir
// without ever truncating an existing dump. Same-millisecond collisions for
// the same PID receive a monotonic numeric suffix (-2, -3, ...).
func createUniqueRenderDumpFile(dir string, now time.Time, kind string, pid uint32) (*os.File, string, error) {
	base := renderDumpFileName(now, kind, pid)
	stem := strings.TrimSuffix(base, renderForensicsDumpSuffix)
	for attempt := 1; attempt <= 100; attempt++ {
		name := base
		if attempt > 1 {
			name = fmt.Sprintf("%s-%d%s", stem, attempt, renderForensicsDumpSuffix)
		}
		path := filepath.Join(dir, name)
		file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			return file, path, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, path, err
		}
	}
	return nil, filepath.Join(dir, base), fmt.Errorf("could not allocate unique dump filename for pid %d", pid)
}

// renderForensicsPIDLimiter coalesces duplicate hang-dump requests targeting
// the same renderer PID within cooldown across concurrent windows.
type renderForensicsPIDLimiter struct {
	mu       sync.Mutex
	cooldown time.Duration
	lastDump map[uint32]time.Time
}

func (l *renderForensicsPIDLimiter) claim(pid uint32, now time.Time) bool {
	if pid == 0 {
		return false
	}
	cooldown := l.cooldown
	if cooldown <= 0 {
		cooldown = renderForensicsPIDCooldown
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.lastDump == nil {
		l.lastDump = make(map[uint32]time.Time)
	}
	for existingPID, ts := range l.lastDump {
		if now.Sub(ts) >= cooldown || now.Before(ts) {
			delete(l.lastDump, existingPID)
		}
	}
	if prev, ok := l.lastDump[pid]; ok && now.Sub(prev) < cooldown {
		return false
	}
	l.lastDump[pid] = now
	return true
}

// isRenderDumpFile reports whether name is one of ours. Retention is only
// ever allowed to delete files this returns true for — the directory is
// operator-visible and may well hold other things.
func isRenderDumpFile(name string) bool {
	return len(name) > len(renderForensicsDumpPrefix)+len(renderForensicsDumpSuffix) &&
		strings.HasPrefix(name, renderForensicsDumpPrefix) &&
		strings.HasSuffix(name, renderForensicsDumpSuffix)
}

// renderDumpFile is a dump on disk, as retention sees it.
type renderDumpFile struct {
	Name    string
	ModTime time.Time
}

// renderDumpCaptureKey names the capture a dump file belongs to: the stamp
// right after the prefix. Every dump one capture writes shares that stamp,
// and older names (renderer-hang-<stamp>-pid<pid>.dmp) carry it in the same
// place. A name without the prefix is its own capture.
func renderDumpCaptureKey(name string) string {
	rest := strings.TrimPrefix(name, renderForensicsDumpPrefix)
	key, _, _ := strings.Cut(rest, "-")
	return key
}

// renderDumpsToEvict names the dumps to delete so that the newest keep
// captures remain, each with all of its files. A capture's age is its newest
// file's mtime; ties break on the capture key, which is stamped, so the
// result is deterministic even on a filesystem with coarse timestamps. Files
// are returned oldest capture first, by name within a capture. The input is
// not mutated.
func renderDumpsToEvict(files []renderDumpFile, keep int) []string {
	if keep < 0 {
		keep = 0
	}
	type capture struct {
		key    string
		newest time.Time
		names  []string
	}
	byKey := make(map[string]*capture)
	var captures []*capture
	for _, file := range files {
		key := renderDumpCaptureKey(file.Name)
		c, ok := byKey[key]
		if !ok {
			c = &capture{key: key, newest: file.ModTime}
			byKey[key] = c
			captures = append(captures, c)
		}
		if file.ModTime.After(c.newest) {
			c.newest = file.ModTime
		}
		c.names = append(c.names, file.Name)
	}
	if len(captures) <= keep {
		return nil
	}
	sort.Slice(captures, func(a, b int) bool {
		if captures[a].newest.Equal(captures[b].newest) {
			return captures[a].key < captures[b].key
		}
		return captures[a].newest.Before(captures[b].newest)
	})
	var evict []string
	for _, c := range captures[:len(captures)-keep] {
		sort.Strings(c.names)
		evict = append(evict, c.names...)
	}
	return evict
}

// trimRenderBreadcrumbs drops the oldest records from an over-cap breadcrumb
// log, keeping the newest half, and reports whether it changed anything. The
// cut is moved forward to the next record boundary so the result is always
// valid JSONL — a half-line at the head would break every reader.
//
// If the newest half contains no boundary at all (one pathological record
// larger than half the cap) everything is dropped rather than a partial line
// being kept: an empty log is readable, a truncated one is not.
func trimRenderBreadcrumbs(content []byte, maxBytes int) ([]byte, bool) {
	if maxBytes <= 0 || len(content) <= maxBytes {
		return content, false
	}
	cut := len(content) / 2
	if boundary := bytes.IndexByte(content[cut:], '\n'); boundary >= 0 {
		cut += boundary + 1
	} else {
		cut = len(content)
	}
	return content[cut:], true
}
