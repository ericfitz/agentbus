package termquery

import (
	"go/parser"
	"go/token"
	"os"
	"strconv"
	"testing"
)

func absent(string) (string, bool) { return "", false }

func TestGuardSetsMarkerWhenCIAbsent(t *testing.T) {
	var k, v string
	calls := 0
	set := func(key, val string) error { calls++; k, v = key, val; return nil }
	if !guard("darwin", absent, set) {
		t.Fatal("guard = false, want true")
	}
	if calls != 1 || k != "CI" || v != marker {
		t.Fatalf("setenv calls=%d (%q, %q), want 1 (CI, %s)", calls, k, v, marker)
	}
}

func TestGuardLeavesExistingCI(t *testing.T) {
	for _, val := range []string{"", "1"} {
		calls := 0
		set := func(string, string) error { calls++; return nil }
		lookup := func(string) (string, bool) { return val, true }
		if guard("linux", lookup, set) {
			t.Errorf("CI=%q: guard = true, want false", val)
		}
		if calls != 0 {
			t.Errorf("CI=%q: setenv called", val)
		}
	}
}

func TestGuardSkipsWindows(t *testing.T) {
	calls := 0
	set := func(string, string) error { calls++; return nil }
	if guard("windows", absent, set) || calls != 0 {
		t.Fatalf("windows: setenv calls=%d, want guard false and no call", calls)
	}
}

func TestRestoreKeepsForeignValue(t *testing.T) {
	old := set
	t.Cleanup(func() { set = old })
	set = true
	t.Setenv("CI", "x")
	Restore()
	if got := os.Getenv("CI"); got != "x" {
		t.Fatalf("CI = %q, want x", got)
	}
	Restore() // twice is safe
}

func TestRestoreUnsetsMarker(t *testing.T) {
	old := set
	t.Cleanup(func() { set = old })
	set = true
	t.Setenv("CI", marker)
	Restore()
	if _, ok := os.LookupEnv("CI"); ok {
		t.Fatal("CI still set after Restore")
	}
	Restore()
}

// TestImportsStayMinimal is what keeps the init order: termquery must be
// initialized before termenv, which holds only while its imports are a subset
// of os and runtime.
func TestImportsStayMinimal(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "termquery.go", nil, parser.ImportsOnly)
	if err != nil {
		t.Fatal(err)
	}
	allowed := map[string]bool{"os": true, "runtime": true}
	for _, imp := range f.Imports {
		p, _ := strconv.Unquote(imp.Path.Value)
		if !allowed[p] {
			t.Errorf("termquery.go imports %q; only os and runtime are allowed", p)
		}
	}
}
