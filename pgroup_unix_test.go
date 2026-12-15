//go:build !windows

package main

import (
	"os/exec"
	"syscall"
)

// ownProcessGroup starts cmd in a process group of its own, so killGroup
// does not touch the test runner's group. It reaches cmd's descendants only
// while they stay in that group: a child that makes its own group is missed
// (on darwin, script starts its child in a group of its own, so killGroup
// reaches script only and the child ends when its pty closes).
func ownProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// killGroup kills cmd's whole process group (cmd must have been started
// after ownProcessGroup), falling back to cmd alone.
func killGroup(cmd *exec.Cmd) {
	if syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) != nil {
		_ = cmd.Process.Kill()
	}
}
