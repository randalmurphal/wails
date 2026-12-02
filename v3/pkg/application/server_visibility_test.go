//go:build server

package application

import (
	"sync"
	"testing"
)

func TestServerModeConcurrentShowHideRace(t *testing.T) {
	app := &App{
		impl:    &serverApp{},
		running: true,
	}
	prevApp := globalApplication
	globalApplication = app
	t.Cleanup(func() { globalApplication = prevApp })

	w := NewWindow(WebviewWindowOptions{Hidden: true})
	w.Run()

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for range 50 {
				w.Show()
			}
		}()
		go func() {
			defer wg.Done()
			for range 50 {
				w.Hide()
			}
		}()
	}
	wg.Wait()
	w.Hide()
	if !w.isHiddenRequested() {
		t.Fatal("final Hide did not leave hidden requested")
	}
}
