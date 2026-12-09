package tui

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func writeExe(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestInvokedBinary(t *testing.T) {
	dir := t.TempDir()
	name := "abtestbin"
	if runtime.GOOS == "windows" {
		name += ".exe" // LookPath only finds executables by extension there
	}
	writeExe(t, filepath.Join(dir, name), "x")
	t.Setenv("PATH", dir)
	b, err := invokedBinary(name)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(b.path) != dir || b.info == nil {
		t.Fatalf("bare name: path %q info %v, want a file in %q", b.path, b.info, dir)
	}
	t.Chdir(dir)
	b, err = invokedBinary("." + string(filepath.Separator) + name)
	if err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(b.path) || filepath.Base(b.path) != name {
		t.Fatalf("relative name: path %q is not absolute", b.path)
	}
}

func TestInvokedBinaryFallsBackToExecutable(t *testing.T) {
	b, err := invokedBinary(filepath.Join(t.TempDir(), "absent"))
	if err != nil {
		t.Fatal(err)
	}
	exe, _ := os.Executable()
	if b.path != exe {
		t.Fatalf("path = %q, want the test executable %q", b.path, exe)
	}
}

func TestBinaryChangedSymlinkSwap(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	dir := t.TempDir()
	writeExe(t, filepath.Join(dir, "v1", "agentbus"), "one")
	writeExe(t, filepath.Join(dir, "v2", "agentbus"), "two") // same size as v1, and the same mtime below: only the file identity differs
	same := time.Now().Add(-time.Hour).Truncate(time.Second)
	for _, v := range []string{"v1", "v2"} {
		if err := os.Chtimes(filepath.Join(dir, v, "agentbus"), same, same); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(dir, "bin", "agentbus")
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "v1", "agentbus"), link); err != nil {
		t.Fatal(err)
	}
	b, err := invokedBinary(link)
	if err != nil {
		t.Fatal(err)
	}
	if b.path != link {
		t.Fatalf("path %q was symlink-resolved, want %q", b.path, link)
	}
	if b.changed() {
		t.Fatal("changed before the swap")
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "v2", "agentbus"), link); err != nil {
		t.Fatal(err)
	}
	if !b.changed() || b.path != link {
		t.Fatalf("after the swap: changed=%v path=%q", b.changed(), b.path)
	}
}

func TestBinaryChangedInPlace(t *testing.T) {
	p := filepath.Join(t.TempDir(), "agentbus")
	writeExe(t, p, "old")
	b, err := invokedBinary(p)
	if err != nil {
		t.Fatal(err)
	}
	if b.changed() {
		t.Fatal("untouched file reported changed")
	}
	if err := os.WriteFile(p, []byte("a different build"), 0o755); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(p, later, later); err != nil {
		t.Fatal(err)
	}
	if !b.changed() {
		t.Fatal("rewritten file not reported changed")
	}
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	if b.changed() {
		t.Fatal("removed file reported changed (a stat error means false)")
	}
}
