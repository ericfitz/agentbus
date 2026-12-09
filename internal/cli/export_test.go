package cli

import "github.com/ericfitz/agentbus/internal/procs"

// SetFindHarnessForTest makes the hooks' harness lookup return ref and
// returns the function that restores it. For tests in package cli_test.
func SetFindHarnessForTest(ref procs.Ref) (restore func()) {
	prev := findHarness
	findHarness = func() (procs.Ref, error) { return ref, nil }
	return func() { findHarness = prev }
}
