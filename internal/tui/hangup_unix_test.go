//go:build !windows

package tui

import (
	"syscall"
	"testing"
	"time"
)

func TestWatchHangupQuitsOnSIGHUP(t *testing.T) {
	quit := make(chan struct{}, 1)
	stop := watchHangup(func() { quit <- struct{}{} })
	defer stop()
	if err := syscall.Kill(syscall.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	select {
	case <-quit:
	case <-time.After(2 * time.Second):
		t.Fatal("SIGHUP did not call quit")
	}
}

func TestWatchHangupStopEndsWatch(t *testing.T) {
	called := make(chan struct{}, 1)
	stop := watchHangup(func() { called <- struct{}{} })
	stop()
	// With the watch stopped nothing handles SIGHUP; keep a handler alive
	// so the default action (terminate) does not kill the test binary.
	keep := watchHangup(func() {})
	defer keep()
	if err := syscall.Kill(syscall.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	select {
	case <-called:
		t.Fatal("quit called after stop")
	case <-time.After(200 * time.Millisecond):
	}
}
