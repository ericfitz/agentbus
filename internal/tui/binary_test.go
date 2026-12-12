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

func TestInvokedBinarySymlinkNotResolved(t *testing.T) {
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
	if cur, err := os.Stat(link); err != nil || !sameFile(b.info, cur) {
		t.Fatalf("same file before the swap: err=%v", err)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "v2", "agentbus"), link); err != nil {
		t.Fatal(err)
	}
	if cur, err := os.Stat(link); err != nil || sameFile(b.info, cur) {
		t.Fatalf("after the swap the link still names the old file: err=%v", err)
	}
}

func TestSameFile(t *testing.T) {
	dir := t.TempDir()
	stat := func(p string) os.FileInfo {
		t.Helper()
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		return fi
	}
	a := filepath.Join(dir, "a")
	writeExe(t, a, "x")
	before := stat(a)
	if !sameFile(before, stat(a)) {
		t.Error("one file, unchanged: want true")
	}
	// Same file, one more byte: the size differs.
	f, err := os.OpenFile(a, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte("y")); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if sameFile(before, stat(a)) {
		t.Error("after appending a byte: want false")
	}
	// Same file, same size, new modification time.
	fresh := stat(a)
	later := fresh.ModTime().Add(time.Hour)
	if err := os.Chtimes(a, later, later); err != nil {
		t.Fatal(err)
	}
	if sameFile(fresh, stat(a)) {
		t.Error("after Chtimes only: want false")
	}
	// Another file of equal size and time.
	b := filepath.Join(dir, "b")
	writeExe(t, b, "xy")
	if err := os.Chtimes(b, later, later); err != nil {
		t.Fatal(err)
	}
	if sameFile(stat(a), stat(b)) {
		t.Error("another file of equal size and time: want false")
	}
}
