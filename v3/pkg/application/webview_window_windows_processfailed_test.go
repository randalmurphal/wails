//go:build windows && !server

package application

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"testing"
	"time"
	"unsafe"

	"github.com/wailsapp/wails/v3/internal/webview2/pkg/edge"
	"golang.org/x/sys/windows"
)

// The recovery decision and the attempt budget are the two pieces of the
// process-failure path that can be exercised without a live WebView2 runtime:
// neither touches COM. The rest (rebuildWebView, the re-navigation itself) needs
// a real controller and is covered by the manual matrix in issue #5733.

func TestWebviewRecoveryActionFor(t *testing.T) {
	tests := []struct {
		name string
		kind edge.COREWEBVIEW2_PROCESS_FAILED_KIND
		want webviewRecoveryAction
	}{
		{
			// A dead browser process invalidates the controller permanently,
			// so only a new controller recovers it.
			name: "browser process exit rebuilds",
			kind: edge.COREWEBVIEW2_PROCESS_FAILED_KIND_BROWSER_PROCESS_EXITED,
			want: webviewRecoveryRebuild,
		},
		{
			name: "render process exit re-navigates",
			kind: edge.COREWEBVIEW2_PROCESS_FAILED_KIND_RENDER_PROCESS_EXITED,
			want: webviewRecoveryRenavigate,
		},
		{
			name: "unresponsive render process re-navigates",
			kind: edge.COREWEBVIEW2_PROCESS_FAILED_KIND_RENDER_PROCESS_UNRESPONSIVE,
			want: webviewRecoveryRenavigate,
		},
		{
			// Chromium re-creates a dead out-of-process iframe itself; reloading
			// the whole window over one subframe would be worse than the failure.
			name: "frame render process exit is left alone",
			kind: edge.COREWEBVIEW2_PROCESS_FAILED_KIND_FRAME_RENDER_PROCESS_EXITED,
			want: webviewRecoveryNone,
		},
		{
			// Chromium restarts these itself, and when it gives up it exits the
			// browser process, which comes back as BROWSER_PROCESS_EXITED.
			name: "gpu process exit is left alone",
			kind: edge.COREWEBVIEW2_PROCESS_FAILED_KIND_GPU_PROCESS_EXITED,
			want: webviewRecoveryNone,
		},
		{
			name: "utility process exit is left alone",
			kind: edge.COREWEBVIEW2_PROCESS_FAILED_KIND_UTILITY_PROCESS_EXITED,
			want: webviewRecoveryNone,
		},
		{
			name: "sandbox helper process exit is left alone",
			kind: edge.COREWEBVIEW2_PROCESS_FAILED_KIND_SANDBOX_HELPER_PROCESS_EXITED,
			want: webviewRecoveryNone,
		},
		{
			// GetProcessFailedKind seeds its out-param with 0xffffffff and a
			// newer runtime may report a kind this build has no constant for.
			// Anything unrecognised must fall through to "leave it alone"
			// rather than trigger a rebuild.
			name: "unknown kind is left alone",
			kind: edge.COREWEBVIEW2_PROCESS_FAILED_KIND(0xffffffff),
			want: webviewRecoveryNone,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := webviewRecoveryActionFor(tt.kind); got != tt.want {
				t.Errorf("webviewRecoveryActionFor(%d) = %d, want %d", tt.kind, got, tt.want)
			}
		})
	}
}

func TestBeginWebviewRecoveryStopsAtTheLimit(t *testing.T) {
	w := &windowsWebviewWindow{}

	for i := 1; i <= maxWebviewRecoveryAttempts; i++ {
		if !w.beginWebviewRecovery() {
			t.Fatalf("attempt %d refused, want allowed within the budget of %d",
				i, maxWebviewRecoveryAttempts)
		}
		if w.webviewRecoveryAttempts != i {
			t.Fatalf("after attempt %d: webviewRecoveryAttempts = %d, want %d",
				i, w.webviewRecoveryAttempts, i)
		}
	}

	// Past the budget it must keep refusing rather than letting the count (and
	// the WebView2 process spawning behind it) run away.
	for i := 0; i < 3; i++ {
		if w.beginWebviewRecovery() {
			t.Fatalf("attempt %d past the budget of %d was allowed",
				maxWebviewRecoveryAttempts+i+1, maxWebviewRecoveryAttempts)
		}
	}
	if w.webviewRecoveryAttempts != maxWebviewRecoveryAttempts {
		t.Errorf("webviewRecoveryAttempts = %d after refused attempts, want %d",
			w.webviewRecoveryAttempts, maxWebviewRecoveryAttempts)
	}
}

// A completed navigation means recovery worked, so the budget must come back —
// otherwise a long-running app that recovered once would have fewer attempts
// available for an unrelated failure hours later, and eventually none.
//
// This covers resetWebviewRecoveryBudget, not its call site: navigationCompleted
// needs a live controller to invoke.
func TestResetWebviewRecoveryBudget(t *testing.T) {
	w := webviewWindowWithExhaustedRecoveryBudget(t)
	if w.beginWebviewRecovery() {
		t.Fatal("budget not exhausted before the reset; test cannot prove the reset works")
	}

	w.resetWebviewRecoveryBudget()

	if w.webviewRecoveryAttempts != 0 {
		t.Errorf("webviewRecoveryAttempts = %d after reset, want 0", w.webviewRecoveryAttempts)
	}
	if !w.beginWebviewRecovery() {
		t.Error("recovery still refused after the budget was reset")
	}
}

func TestUnsuccessfulNavigationDoesNotResetWebviewRecoveryBudget(t *testing.T) {
	w := webviewWindowWithExhaustedRecoveryBudget(t)

	if shouldResetWebviewRecoveryBudget(false, nil) {
		w.resetWebviewRecoveryBudget()
	}

	if w.webviewRecoveryAttempts != maxWebviewRecoveryAttempts {
		t.Fatalf("webviewRecoveryAttempts = %d after unsuccessful navigation, want %d",
			w.webviewRecoveryAttempts, maxWebviewRecoveryAttempts)
	}
	if w.beginWebviewRecovery() {
		t.Fatal("unsuccessful navigation reset the exhausted recovery budget")
	}
}

func webviewWindowWithExhaustedRecoveryBudget(t *testing.T) *windowsWebviewWindow {
	t.Helper()
	w := &windowsWebviewWindow{}

	for i := 0; i < maxWebviewRecoveryAttempts; i++ {
		if !w.beginWebviewRecovery() {
			t.Fatalf("attempt %d refused while filling the budget", i+1)
		}
	}
	return w
}

func TestProcessFailedDoesNotQueueOverlappingRecovery(t *testing.T) {
	w := &windowsWebviewWindow{webviewRecoveryPending: true, webviewRecoveryAttempts: 1}
	// A nested pump may dispatch another process failure while rebuilding.
	// Ignore it before consulting event args or spending another attempt.
	w.processFailed(nil, nil)
	if w.webviewRecoveryAttempts != 1 {
		t.Fatal("overlapping failure spent another recovery attempt")
	}
}

// Recovery errors must return without invoking the fatal startup handler.
func TestSetupChromiumConfigErrorDuringRecoveryDoesNotTerminate(t *testing.T) {
	previous := globalApplication
	globalApplication = &App{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	t.Cleanup(func() { globalApplication = previous })

	w := &windowsWebviewWindow{}
	if got := w.setupChromiumConfigError(true, errors.New("boom")); got {
		t.Fatal("setupChromiumConfigError(recovering=true, ...) = true, want false")
	}
}

func TestSetupChromiumConfigErrorOnStartupTerminates(t *testing.T) {
	if os.Getenv("WAILS_TEST_FATAL_RECOVERY") == "1" {
		globalApplication = &App{Logger: slog.New(slog.NewTextHandler(os.Stderr, nil))}
		(&windowsWebviewWindow{}).setupChromiumConfigError(false, errors.New("startup failure"))
		return
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(executable, "-test.run=^TestSetupChromiumConfigErrorOnStartupTerminates$")
	cmd.Env = append(os.Environ(), "WAILS_TEST_FATAL_RECOVERY=1")
	output, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 || !bytes.Contains(output, []byte("startup failure")) {
		t.Fatalf("startup failure: %v, want exit 1; output: %s", err, output)
	}
}

func TestEnableDevToolsReturnsCOMFailure(t *testing.T) {
	// ICoreWebView2Settings inherits three IUnknown slots. Its DevTools setter
	// is slot 12; use the native ABI so both build-tag implementations are tested.
	vtable := [13]edge.ComProc{}
	vtable[12] = edge.NewComProc(func(uintptr, uintptr) uintptr { return 0x80004005 })
	object := struct{ vtable unsafe.Pointer }{unsafe.Pointer(&vtable)}
	settings := (*edge.ICoreWebViewSettings)(unsafe.Pointer(&object))
	err := (&windowsWebviewWindow{}).enableDevTools(settings)
	runtime.KeepAlive(vtable)
	if !errors.Is(err, windows.Errno(0x80004005)) {
		t.Fatalf("DevTools configuration error = %v, want E_FAIL", err)
	}
}

func TestZoomAfterFailedWebviewRecovery(t *testing.T) {
	w := &windowsWebviewWindow{chromium: edge.NewChromium()}
	w.chromium.Close()
	if zoom := w.getZoom(); zoom != -1 {
		t.Fatalf("zoom without controller = %v, want -1", zoom)
	}
	w.zoomIn()
	w.zoomOut()
}

func TestRebuildWebViewStopsAfterWindowCloses(t *testing.T) {
	for _, w := range []*windowsWebviewWindow{
		{parent: &WebviewWindow{destroyed: true}, hwnd: 1},
		{parent: &WebviewWindow{}, hwnd: 0},
	} {
		w.webviewRecoveryAttempts = 1
		w.rebuildWebView()
		if w.webviewRecoveryAttempts != 1 {
			t.Fatal("closed window spent a recovery attempt")
		}
	}
}

func TestWindowsAssetResourceFiltersAndURIMatching(t *testing.T) {
	if got := windowsAssetResourceFilters(false); !slices.Equal(got, []string{"*"}) {
		t.Fatalf("dev filters = %v, want [*]", got)
	}
	wantProd := []string{"http://wails.localhost/*", "http://wails.localhost:*/*"}
	if got := windowsAssetResourceFilters(true); !slices.Equal(got, wantProd) {
		t.Fatalf("prod filters = %v, want %v", got, wantProd)
	}

	cases := []struct {
		uri  string
		want bool
	}{
		{"http://wails.localhost/", true},
		{"http://wails.localhost/index.html", true},
		{"http://wails.localhost:34115/assets/app.js", true},
		{"http://WAILS.LOCALHOST/index.html", true},
		{"http://wails.localhost.evil.com/index.html", false},
		{"http://wails.localhost.evil.com:8080/index.html", false},
		{"https://wails.localhost/index.html", false},
		{"http://127.0.0.1:8080/api", false},
		{"not a uri", false},
	}
	for _, tc := range cases {
		if got := isWailsAssetRequestURI(tc.uri); got != tc.want {
			t.Errorf("isWailsAssetRequestURI(%q) = %v, want %v", tc.uri, got, tc.want)
		}
	}
}

func TestSetupChromiumConfigErrorIgnoresClosingWindowOnStartup(t *testing.T) {
	previous := globalApplication
	globalApplication = &App{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	t.Cleanup(func() { globalApplication = previous })

	w := &windowsWebviewWindow{windowClosing: true}
	if got := w.setupChromiumConfigError(false, errors.New("E_ABORT")); got {
		t.Fatal("setupChromiumConfigError(false) = true during window teardown, want false")
	}
}

func TestBeginRenderRecoveryEnforcesBudgetPendingAndOrigin(t *testing.T) {
	previous := globalApplication
	globalApplication = &App{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	t.Cleanup(func() { globalApplication = previous })

	orig := edge.NewChromium()
	replacement := edge.NewChromium()
	w := newTestMenuWindow(t)
	w.chromium = replacement
	w.renderRecovery.start(time.Now())
	t.Cleanup(func() { w.renderRecovery.stop() })

	// A stale queued callback carrying the replaced controller must be ignored.
	w.beginRenderRecovery(orig, "stale unresponsive")
	if w.webviewRecoveryAttempts != 0 || w.renderRecovery.active {
		t.Fatalf("stale controller triggered recovery: attempts=%d active=%v", w.webviewRecoveryAttempts, w.renderRecovery.active)
	}

	// While another recovery is pending, watchdog recovery must stand down.
	w.webviewRecoveryPending = true
	w.beginRenderRecovery(replacement, "while pending")
	if w.webviewRecoveryAttempts != 0 || w.renderRecovery.active {
		t.Fatalf("recovery started while pending: attempts=%d active=%v", w.webviewRecoveryAttempts, w.renderRecovery.active)
	}
	w.webviewRecoveryPending = false

	// Exhausted budget must refuse watchdog recovery too.
	w.webviewRecoveryAttempts = maxWebviewRecoveryAttempts
	w.beginRenderRecovery(replacement, "budget exhausted")
	if w.renderRecovery.active {
		t.Fatal("watchdog bypassed exhausted recovery budget")
	}
}

func TestNavigationCompletedCallbackGatesRecoveryOnSuccessAndNavID(t *testing.T) {
	previous := globalApplication
	globalApplication = &App{
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		impl:   &windowsApp{},
	}
	t.Cleanup(func() { globalApplication = previous })

	w := &windowsWebviewWindow{
		parent:                     &WebviewWindow{id: 7},
		webviewNavigationCompleted: true,
		webviewRecoveryAttempts:    2,
	}
	w.renderRecovery.start(time.Now())
	t.Cleanup(func() { w.renderRecovery.stop() })
	w.renderRecovery.beginEpisode(time.Now())
	w.renderRecovery.expectRecoveryNavigation()
	w.renderRecovery.rebuildStarted()

	makeStartArgs := func(navID uint64) *edge.ICoreWebView2NavigationStartingEventArgs {
		// ICoreWebView2NavigationStartingEventArgsVtbl: 3 IUnknown + 6 methods + GetNavigationId (slot 9).
		vtable := new([10]edge.ComProc)
		vtable[9] = edge.NewComProc(func(_ uintptr, out uintptr) uintptr {
			*(*uint64)(unsafe.Pointer(out)) = navID
			return 0
		})
		obj := &struct{ vtbl unsafe.Pointer }{vtbl: unsafe.Pointer(vtable)}
		return (*edge.ICoreWebView2NavigationStartingEventArgs)(unsafe.Pointer(obj))
	}
	makeCompleteArgs := func(success bool, navID uint64) *edge.ICoreWebView2NavigationCompletedEventArgs {
		// ICoreWebView2NavigationCompletedEventArgsVtbl: 3 IUnknown + GetIsSuccess (3) + GetWebErrorStatus (4) + GetNavigationId (5).
		vtable := new([6]edge.ComProc)
		vtable[3] = edge.NewComProc(func(_ uintptr, out uintptr) uintptr {
			if success {
				*(*int32)(unsafe.Pointer(out)) = 1
			}
			return 0
		})
		vtable[5] = edge.NewComProc(func(_ uintptr, out uintptr) uintptr {
			*(*uint64)(unsafe.Pointer(out)) = navID
			return 0
		})
		obj := &struct{ vtbl unsafe.Pointer }{vtbl: unsafe.Pointer(vtable)}
		return (*edge.ICoreWebView2NavigationCompletedEventArgs)(unsafe.Pointer(obj))
	}
	drainWindowEvent := func() {
		select {
		case <-windowEvents:
		default:
		}
	}

	// Start recovery navigation 10.
	w.navigationStarting(nil, makeStartArgs(10))

	// 1. Failed navigation 10 must NOT close the episode, clear rebuildInFlight, or reset attempts.
	w.navigationCompleted(nil, makeCompleteArgs(false, 10))
	drainWindowEvent()
	if !w.renderRecovery.active || !w.renderRecovery.rebuildInFlight || w.webviewRecoveryAttempts != 2 {
		t.Fatalf("failed navigation closed recovery: active=%v rebuilding=%v attempts=%d",
			w.renderRecovery.active, w.renderRecovery.rebuildInFlight, w.webviewRecoveryAttempts)
	}

	// 2. Unrelated earlier navigation 9 succeeding must NOT close recovery.
	w.navigationCompleted(nil, makeCompleteArgs(true, 9))
	drainWindowEvent()
	if !w.renderRecovery.active || !w.renderRecovery.rebuildInFlight || w.webviewRecoveryAttempts != 2 {
		t.Fatalf("unrelated navigation closed recovery: active=%v rebuilding=%v attempts=%d",
			w.renderRecovery.active, w.renderRecovery.rebuildInFlight, w.webviewRecoveryAttempts)
	}

	// 3. Superseding navigation 11 starts and succeeds -> closes recovery and resets budget.
	w.navigationStarting(nil, makeStartArgs(11))
	w.navigationCompleted(nil, makeCompleteArgs(true, 11))
	drainWindowEvent()
	if w.renderRecovery.active || w.renderRecovery.rebuildInFlight || w.webviewRecoveryAttempts != 0 {
		t.Fatalf("successful recovery navigation did not complete recovery: active=%v rebuilding=%v attempts=%d",
			w.renderRecovery.active, w.renderRecovery.rebuildInFlight, w.webviewRecoveryAttempts)
	}
}

func TestPostRebuildFailedNavigationClearsIndicatorOnBudgetExhaustion(t *testing.T) {
	probe := &threadProbeApp{platformApp: &windowsApp{}}
	previous := globalApplication
	globalApplication = &App{
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		impl:   probe,
	}
	t.Cleanup(func() { globalApplication = previous })

	w := newTestMenuWindow(t)
	w.webviewNavigationCompleted = true
	w.webviewRecoveryAttempts = maxWebviewRecoveryAttempts
	w.renderRecovery.start(time.Now())
	t.Cleanup(func() { w.renderRecovery.stop() })
	w.renderRecovery.rebuildStarted()

	vtable := new([6]edge.ComProc)
	vtable[3] = edge.NewComProc(func(_ uintptr, out uintptr) uintptr {
		*(*int32)(unsafe.Pointer(out)) = 0 // IsSuccess = false
		return 0
	})
	vtable[5] = edge.NewComProc(func(_ uintptr, out uintptr) uintptr {
		*(*uint64)(unsafe.Pointer(out)) = 99
		return 0
	})
	obj := &struct{ vtbl unsafe.Pointer }{vtbl: unsafe.Pointer(vtable)}
	args := (*edge.ICoreWebView2NavigationCompletedEventArgs)(unsafe.Pointer(obj))

	w.navigationCompleted(nil, args)
	if !w.rebuildNavFailurePending {
		t.Fatal("failed post-rebuild navigation did not queue its deferred recovery callback")
	}

	// Wait until the goroutine posts the deferred InvokeAsync callback onto
	// probe, then run it on the simulated UI thread and assert the indicator cleared.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		probe.mu.Lock()
		queued := len(probe.pending)
		probe.mu.Unlock()
		if queued > 0 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	probe.onMain.Store(true)
	probe.runPending()

	select {
	case <-windowEvents:
	default:
	}
	if w.rebuildNavFailurePending {
		t.Fatal("deferred post-rebuild navigation callback did not execute")
	}
	if w.renderRecovery.rebuildInFlight {
		t.Fatal("failed post-rebuild navigation with exhausted budget left rebuildInFlight stuck true")
	}
}

func TestBrowserExitUpgradesPendingRendererRenavigateAndExhaustedBudgetClearsIndicator(t *testing.T) {
	previous := globalApplication
	globalApplication = &App{
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		impl:   &windowsApp{},
	}
	t.Cleanup(func() { globalApplication = previous })

	makeProcessFailedArgs := func(kind edge.COREWEBVIEW2_PROCESS_FAILED_KIND) *edge.ICoreWebView2ProcessFailedEventArgs {
		vtable := new([4]edge.ComProc)
		vtable[0] = edge.NewComProc(func(_ uintptr, _ uintptr, out uintptr) uintptr {
			*(*uintptr)(unsafe.Pointer(out)) = 0
			return 0x80004002 // E_NOINTERFACE for ProcessFailedEventArgs2
		})
		vtable[3] = edge.NewComProc(func(_ uintptr, out uintptr) uintptr {
			*(*uint32)(unsafe.Pointer(out)) = uint32(kind)
			return 0
		})
		obj := &struct{ vtbl unsafe.Pointer }{vtbl: unsafe.Pointer(vtable)}
		return (*edge.ICoreWebView2ProcessFailedEventArgs)(unsafe.Pointer(obj))
	}

	t.Run("browser exit upgrades pending renderer renavigation in place", func(t *testing.T) {
		w := newTestMenuWindow(t)
		w.webviewRecoveryPending = true
		w.webviewRecoveryPendingAction = webviewRecoveryRenavigate
		w.webviewRecoveryAttempts = 1

		args := makeProcessFailedArgs(edge.COREWEBVIEW2_PROCESS_FAILED_KIND_BROWSER_PROCESS_EXITED)
		w.processFailed(nil, args)

		if w.webviewRecoveryPendingAction != webviewRecoveryRebuild {
			t.Fatalf("pending action = %v, want webviewRecoveryRebuild", w.webviewRecoveryPendingAction)
		}
		if w.webviewRecoveryAttempts != 1 {
			t.Fatalf("attempts = %d, want 1 (in-place upgrade must not double-charge budget)", w.webviewRecoveryAttempts)
		}
	})

	t.Run("exhausted budget clears stuck rebuilding indicator", func(t *testing.T) {
		w := newTestMenuWindow(t)
		w.webviewRecoveryAttempts = maxWebviewRecoveryAttempts
		w.renderRecovery.start(time.Now())
		t.Cleanup(func() { w.renderRecovery.stop() })
		w.renderRecovery.rebuildStarted()

		args := makeProcessFailedArgs(edge.COREWEBVIEW2_PROCESS_FAILED_KIND_BROWSER_PROCESS_EXITED)
		w.processFailed(nil, args)

		if w.renderRecovery.rebuildInFlight {
			t.Fatal("browser exit with exhausted budget left rebuildInFlight stuck true")
		}
	})
}
