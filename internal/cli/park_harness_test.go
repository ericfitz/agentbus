package cli

import (
	"errors"
	"testing"

	"github.com/ericfitz/agentbus/internal/procs"
)

// With -as given no harness is looked up, and the result says so: a caller
// that consulted it anyway sees a lookup error, never a zero Ref it could
// mistake for a harness that was found.
func TestHarnessUnlessNamedSkippedLookupIsAnError(t *testing.T) {
	prev := findHarness
	t.Cleanup(func() { findHarness = prev })
	called := false
	findHarness = func() (procs.Ref, error) {
		called = true
		return procs.Ref{Pid: 5, Start: 1}, nil
	}
	h, err := harnessUnlessNamed("Pat")
	if called {
		t.Fatal("harnessUnlessNamed looked the harness up although -as was given")
	}
	if !errors.Is(err, errHarnessNotLooked) || (h != procs.Ref{}) {
		t.Fatalf("harnessUnlessNamed(\"Pat\") = %v, %v; want a zero Ref and errHarnessNotLooked", h, err)
	}
	h, err = harnessUnlessNamed("")
	if !called || err != nil || h.Pid != 5 {
		t.Fatalf("harnessUnlessNamed(\"\") = %v, %v (looked up: %v); want the lookup's answer", h, err, called)
	}
}
