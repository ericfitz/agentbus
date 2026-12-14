//go:build windows

package main

import "os/exec"

// ownProcessGroup does nothing on Windows; the tests that use it skip there.
func ownProcessGroup(*exec.Cmd) {}

// killGroup kills cmd alone on Windows.
func killGroup(cmd *exec.Cmd) { _ = cmd.Process.Kill() }
