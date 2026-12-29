//go:build darwin && purego && !ios && !server

package application

import "testing"

func TestMacosPuregoFullSizeContentPreservesOuterFrame(t *testing.T) {
	if !appKitReady {
		t.Skip("AppKit is not available")
	}

	const (
		wantW    = 1280
		wantH    = 800
		wantMinW = 800
		wantMinH = 600
	)

	var (
		gotW, gotH   int
		gotW2, gotH2 int
		done         = make(chan struct{})
	)
	scheduleOnMainForTest(func() {
		defer close(done)
		opts := WebviewWindowOptions{
			Width:     wantW,
			Height:    wantH,
			MinWidth:  wantMinW,
			MinHeight: wantMinH,
			Mac: MacWindow{
				TitleBar: MacTitleBarHiddenInsetUnified,
			},
		}
		w := &macosWebviewWindow{
			parent: &WebviewWindow{
				id:      9002,
				options: opts,
			},
		}
		w.createWindow(opts)
		defer func() {
			w.win().send("setDelegate:", id(0))
			w.win().send("close")
		}()
		w.applyMacOptions(opts)
		w.setMinSize(wantMinW, wantMinH)

		frame := get[NSRect](w.win(), "frame")
		gotW = int(frame.Size.Width)
		gotH = int(frame.Size.Height)

		w.setSize(wantMinW, wantMinH)
		frame2 := get[NSRect](w.win(), "frame")
		gotW2 = int(frame2.Size.Width)
		gotH2 = int(frame2.Size.Height)
	})
	<-done

	if gotW != wantW || gotH != wantH {
		t.Fatalf("initial outer frame = %dx%d, want %dx%d", gotW, gotH, wantW, wantH)
	}
	if gotW2 != wantMinW || gotH2 != wantMinH {
		t.Fatalf("resized outer frame = %dx%d, want %dx%d", gotW2, gotH2, wantMinW, wantMinH)
	}
}
