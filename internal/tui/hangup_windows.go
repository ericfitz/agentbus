//go:build windows

package tui

// watchHangup is a no-op on Windows, which has no SIGHUP.
func watchHangup(quit func()) (stop func()) { return func() {} }
