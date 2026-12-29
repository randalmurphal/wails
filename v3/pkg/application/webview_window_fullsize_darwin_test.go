//go:build darwin && !purego && !ios && !server

package application

import "testing"

func TestMacosCgoFullSizeContentPreservesOuterFrame(t *testing.T) {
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
				id:      9001,
				options: opts,
			},
		}
		w.createNative(opts)
		defer w.closeNative()

		w.applyTitleBarOptions(opts.Mac.TitleBar)
		w.setMinSize(wantMinW, wantMinH)

		gotW, gotH = w.frameSize()

		// Confirm setting the outer size to the configured minimum preserves
		// exact outer dimensions under FullSizeContent + NSToolbar.
		w.setSize(wantMinW, wantMinH)
		gotW2, gotH2 = w.frameSize()
	})
	<-done

	if gotW != wantW || gotH != wantH {
		t.Fatalf("initial outer frame = %dx%d, want %dx%d", gotW, gotH, wantW, wantH)
	}
	if gotW2 != wantMinW || gotH2 != wantMinH {
		t.Fatalf("resized outer frame = %dx%d, want %dx%d", gotW2, gotH2, wantMinW, wantMinH)
	}
}
