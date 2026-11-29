//go:build !windows

package tui

import (
	"os"
	"os/signal"
	"syscall"
)

// watchHangup calls quit once when the process receives SIGHUP (the terminal
// window closed), so the program exits normally and the bus is closed (which
// releases the maintenance lease). bubbletea handles only SIGINT and SIGTERM.
// The returned stop ends the watch and must be called when the program ends.
func watchHangup(quit func()) (stop func()) {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGHUP)
	done := make(chan struct{})
	go func() {
		select {
		case <-ch:
			quit()
		case <-done:
		}
	}()
	return func() {
		signal.Stop(ch)
		close(done)
	}
}
