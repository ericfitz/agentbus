// Package termquery stops agentbus from querying the terminal for its
// background color before main runs (issue #74).
//
// termenv (pulled in by Lip Gloss and Bubble Tea) treats a process with CI set
// as not a terminal and then sends no color query. On a terminal that never
// answers (expect, script, some CI ptys) the query otherwise blocks every
// command for 5 s. This package's init sets CI when it is absent; main calls
// Restore first thing, so children do not inherit it.
//
// Trade-off: Bubble Tea's init asks Lip Gloss for the background while CI is
// set, gets "dark" without a query, and Lip Gloss caches that for the life of
// the process. So agentbus never learns the real background; the TUI sets
// explicit, non-adaptive styles instead (composeStyles in internal/tui).
// termenv's global output Profile is likewise frozen at Ascii. Outside tests
// agentbus calls no termenv API (the tests pass termenv.ANSI to Lip Gloss's
// SetColorProfile), and it never reads a color profile itself: the TUI's
// colors are explicit values, not detected ones.
//
// Init-order rule: Go initializes packages in import-path order among those
// whose imports are already initialized. This package imports only os and
// runtime, so it is initialized before github.com/muesli/termenv (which
// imports os) and before any init that could query the terminal. The import
// list must not grow: any further import could delay this init past termenv's.
package termquery

import (
	"os"
	"runtime"
)

const marker = "agentbus-termquery"

// set records that init set CI to marker.
var set bool

func init() {
	set = guard(runtime.GOOS, os.LookupEnv, os.Setenv)
}

// guard sets CI to marker when CI is absent and reports whether it did.
// Windows is skipped: termenv sends no query there.
func guard(goos string, lookup func(string) (string, bool), setenv func(k, v string) error) bool {
	if goos == "windows" {
		return false
	}
	if _, ok := lookup("CI"); ok {
		return false
	}
	return setenv("CI", marker) == nil
}

// Restore removes the CI that init set, only if CI still holds marker. It is
// safe to call twice.
func Restore() {
	if !set {
		return
	}
	set = false
	if v, ok := os.LookupEnv("CI"); ok && v == marker {
		_ = os.Unsetenv("CI")
	}
}
