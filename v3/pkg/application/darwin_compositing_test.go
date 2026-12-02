//go:build darwin && !ios && !server

package application

import (
	"testing"

	"github.com/wailsapp/wails/v3/pkg/events"
)

func TestMacWindowShouldBeOpaque(t *testing.T) {
	solidOpaque := WebviewWindowOptions{
		BackgroundType:   BackgroundTypeSolid,
		BackgroundColour: NewRGB(17, 17, 17),
		Mac:              MacWindow{Backdrop: MacBackdropNormal},
	}

	cases := []struct {
		name    string
		modify  func(*WebviewWindowOptions)
		isNotch bool
		want    bool
	}{
		{"normal solid opaque window", nil, false, true},
		{"normal solid opaque with transparent titlebar", func(o *WebviewWindowOptions) {
			o.Mac.TitleBar = MacTitleBarHiddenInset
		}, false, true},
		{"transparent backdrop", func(o *WebviewWindowOptions) {
			o.Mac.Backdrop = MacBackdropTransparent
		}, false, false},
		{"translucent backdrop", func(o *WebviewWindowOptions) {
			o.Mac.Backdrop = MacBackdropTranslucent
		}, false, false},
		{"liquid glass backdrop", func(o *WebviewWindowOptions) {
			o.Mac.Backdrop = MacBackdropLiquidGlass
		}, false, false},
		{"frameless window", func(o *WebviewWindowOptions) {
			o.Frameless = true
		}, false, false},
		{"notch window", nil, true, false},
		{"transparent background type", func(o *WebviewWindowOptions) {
			o.BackgroundType = BackgroundTypeTransparent
		}, false, false},
		{"translucent background type", func(o *WebviewWindowOptions) {
			o.BackgroundType = BackgroundTypeTranslucent
		}, false, false},
		{"semi-transparent background colour", func(o *WebviewWindowOptions) {
			o.BackgroundColour = NewRGBA(17, 17, 17, 200)
		}, false, false},
		{"zero-alpha default background colour", func(o *WebviewWindowOptions) {
			o.BackgroundColour = RGBA{}
		}, false, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opts := solidOpaque
			if tc.modify != nil {
				tc.modify(&opts)
			}
			if got := macWindowShouldBeOpaque(opts, tc.isNotch); got != tc.want {
				t.Fatalf("macWindowShouldBeOpaque() = %v, want %v", got, tc.want)
			}
		})
	}
}

type recordingPlatformApp struct {
	platformApp
	events []uint
}

func (r *recordingPlatformApp) on(eventID uint) {
	r.events = append(r.events, eventID)
}

type recordingWindowImpl struct {
	webviewWindowImpl
	events []uint
}

func (r *recordingWindowImpl) on(eventID uint) {
	r.events = append(r.events, eventID)
}

func TestHooksAndListenersRegisterPlatformEventsSynchronously(t *testing.T) {
	appImpl := &recordingPlatformApp{}
	app := &App{
		impl:                      appImpl,
		applicationEventListeners: make(map[uint][]*EventListener),
		applicationEventHooks:     make(map[uint][]*eventHook),
	}
	em := newEventManager(app)

	em.OnApplicationEvent(events.Mac.ApplicationDidFinishLaunching, func(*ApplicationEvent) {})
	em.RegisterApplicationEventHook(events.Mac.ApplicationWillTerminate, func(*ApplicationEvent) {})

	if len(appImpl.events) != 2 ||
		appImpl.events[0] != uint(events.Mac.ApplicationDidFinishLaunching) ||
		appImpl.events[1] != uint(events.Mac.ApplicationWillTerminate) {
		t.Fatalf("recorded platform app events = %v, want [%d %d]",
			appImpl.events, events.Mac.ApplicationDidFinishLaunching, events.Mac.ApplicationWillTerminate)
	}

	winImpl := &recordingWindowImpl{}
	w := &WebviewWindow{
		impl:           winImpl,
		eventListeners: make(map[uint][]*WindowEventListener),
		eventHooks:     make(map[uint][]*WindowEventListener),
	}
	w.OnWindowEvent(events.Mac.WindowDidResize, func(*WindowEvent) {})
	w.RegisterHook(events.Mac.WebViewDidFinishNavigation, func(*WindowEvent) {})

	if len(winImpl.events) != 2 ||
		winImpl.events[0] != uint(events.Mac.WindowDidResize) ||
		winImpl.events[1] != uint(events.Mac.WebViewDidFinishNavigation) {
		t.Fatalf("recorded platform window events = %v, want [%d %d]",
			winImpl.events, events.Mac.WindowDidResize, events.Mac.WebViewDidFinishNavigation)
	}
}
