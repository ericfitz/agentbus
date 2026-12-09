package tui

import "errors"

// reexec is unsupported: Windows cannot replace a process image, and the TUI
// shows the exit dialog instead.
func reexec(string, []string, []string) error { return errors.ErrUnsupported }
