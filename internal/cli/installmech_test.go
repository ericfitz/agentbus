package cli

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestDetectInstall(t *testing.T) {
	const (
		shCmd  = "curl -fsSL https://github.com/ericfitz/agentbus/releases/latest/download/install.sh | sh"
		ps1Cmd = "irm https://github.com/ericfitz/agentbus/releases/latest/download/install.ps1 | iex"
	)
	tests := []struct {
		name     string
		os, exe  string
		home     string
		env      map[string]string
		wantName string
		wantCmd  string
	}{
		{"brew arm", "darwin", "/opt/homebrew/Cellar/agentbus/1.23.2/bin/agentbus", "/Users/e", nil, "homebrew", "brew upgrade agentbus"},
		{"brew intel", "darwin", "/usr/local/Cellar/agentbus/1.23.2/bin/agentbus", "/Users/e", nil, "homebrew", "brew upgrade agentbus"},
		{"brew linux", "linux", "/home/linuxbrew/.linuxbrew/Cellar/agentbus/1.23.2/bin/agentbus", "/home/e", nil, "homebrew", "brew upgrade agentbus"},
		{"scoop", "windows", `C:\Users\e\scoop\apps\agentbus\current\agentbus.exe`, `C:\Users\e`, nil, "scoop", "scoop update agentbus"},
		{"scoop upper slashes", "windows", "C:/USERS/E/SCOOP/APPS/AGENTBUS/CURRENT/AGENTBUS.EXE", `C:\Users\e`, nil, "scoop", "scoop update agentbus"},
		{"winget", "windows", `C:\Users\e\AppData\Local\Microsoft\WinGet\Packages\ericfitz.agentbus_Microsoft.Winget.Source_8wekyb3d8bbwe\agentbus.exe`, `C:\Users\e`, nil, "winget", "winget upgrade ericfitz.agentbus"},
		{"install.sh default", "linux", "/home/e/.local/bin/agentbus", "/home/e", nil, "install.sh", shCmd},
		{"install.sh env dir", "linux", "/opt/ab/agentbus", "/home/e", map[string]string{"AGENTBUS_INSTALL_DIR": "/opt/ab"}, "install.sh", shCmd},
		{"install.sh env dir trailing slash", "darwin", "/opt/ab/agentbus", "/Users/e", map[string]string{"AGENTBUS_INSTALL_DIR": "/opt/ab/"}, "install.sh", shCmd},
		{"env dir set replaces default", "linux", "/home/e/.local/bin/agentbus", "/home/e", map[string]string{"AGENTBUS_INSTALL_DIR": "/opt/ab"}, "unknown", ""},
		{"install.ps1 default", "windows", `C:\Users\e\AppData\Local\Programs\agentbus\agentbus.exe`, `C:\Users\e`, map[string]string{"LocalAppData": `C:\Users\e\AppData\Local`}, "install.ps1", ps1Cmd},
		{"install.ps1 env dir", "windows", `D:\tools\agentbus.exe`, `C:\Users\e`, map[string]string{"AGENTBUS_INSTALL_DIR": `D:\Tools`}, "install.ps1", ps1Cmd},
		{"windows no LocalAppData", "windows", `C:\Users\e\AppData\Local\Programs\agentbus\agentbus.exe`, `C:\Users\e`, nil, "unknown", ""},
		{"windows does not use .local/bin", "windows", `C:\Users\e\.local\bin\agentbus.exe`, `C:\Users\e`, nil, "unknown", ""},
		{"windows ignores Cellar", "windows", `C:\x\Cellar\agentbus\1\agentbus.exe`, `C:\Users\p`, nil, "unknown", ""},
		{"windows ignores Cellar slashes", "windows", `C:/x/Cellar/agentbus/1/agentbus.exe`, `C:\Users\p`, nil, "unknown", ""},
		{"windows env dir slashes case trailing", "windows", `C:\Users\p\AppData\Local\Programs\agentbus\agentbus.exe`, `C:\Users\p`, map[string]string{"AGENTBUS_INSTALL_DIR": `c:/users/P/AppData/Local/Programs/agentbus/`}, "install.ps1", ps1Cmd},
		{"windows env dir dotdot", "windows", `C:\Users\p\AppData\Local\Programs\agentbus\agentbus.exe`, `C:\Users\p`, map[string]string{"AGENTBUS_INSTALL_DIR": `C:\Users\p\AppData\Local\Programs\x\..\agentbus`}, "install.ps1", ps1Cmd},
		{"darwin home trailing slash", "darwin", "/Users/p/.local/bin/agentbus", "/Users/p/", nil, "install.sh", shCmd},
		{"unknown", "linux", "/tmp/x/agentbus", "/home/e", nil, "unknown", ""},
		{"scoop path on linux", "linux", "/home/e/scoop/apps/agentbus/agentbus", "/home/e", nil, "unknown", ""},
		{"empty", "linux", "", "/home/e", nil, "unknown", ""},
		{"empty home", "linux", "/.local/bin/agentbus", "", nil, "unknown", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m := DetectInstall(tc.os, tc.exe, tc.home, func(k string) string { return tc.env[k] })
			if m.Name != tc.wantName || m.Command != tc.wantCmd {
				t.Fatalf("got %+v, want name=%q command=%q", m, tc.wantName, tc.wantCmd)
			}
			h := m.Hint()
			if tc.wantCmd != "" {
				if want := "run `" + tc.wantCmd + "`"; h != want {
					t.Errorf("Hint = %q, want %q", h, want)
				}
			} else if !strings.Contains(h, "docs/install.md") {
				t.Errorf("Hint = %q, want docs/install.md", h)
			}
		})
	}
}

func TestHintForms(t *testing.T) {
	brew := InstallMechanism{"homebrew", "brew upgrade agentbus"}
	if got, want := brew.Hint(), "run `brew upgrade agentbus`"; got != want {
		t.Errorf("Hint = %q, want %q", got, want)
	}
	if got, want := brew.HintSentence(), "Run `brew upgrade agentbus`"; got != want {
		t.Errorf("HintSentence = %q, want %q", got, want)
	}
	unk := InstallMechanism{Name: "unknown"}
	if got := unk.Hint(); !strings.HasPrefix(got, "see docs/install.md (") || !strings.HasSuffix(got, "to install the new version") {
		t.Errorf("unknown Hint = %q", got)
	}
	if got := unk.HintSentence(); !strings.HasPrefix(got, "See docs/install.md (") || !strings.HasSuffix(got, "to install the new version") {
		t.Errorf("unknown HintSentence = %q", got)
	}
}

func TestCurrentInstallResolvesSymlinkedDirs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix path logic")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	realHome := filepath.Join(root, "real")
	bin := filepath.Join(realHome, ".local", "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(bin, "agentbus")
	homeLink := filepath.Join(root, "homelink")
	if err := os.Symlink(realHome, homeLink); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	none := func(string) string { return "" }
	if m := currentInstall("linux", exe, homeLink, none, filepath.EvalSymlinks); m.Name != "install.sh" {
		t.Errorf("symlinked home: got %+v, want install.sh", m)
	}
	if m := currentInstall("linux", exe, homeLink, none, func(p string) (string, error) { return p, nil }); m.Name != "unknown" {
		t.Errorf("sanity (no resolution): got %+v, want unknown", m)
	}
	dirLink := filepath.Join(root, "dirlink")
	if err := os.Symlink(bin, dirLink); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	env := func(k string) string {
		if k == "AGENTBUS_INSTALL_DIR" {
			return dirLink
		}
		return ""
	}
	if m := currentInstall("linux", exe, "/nonexistent-home", env, filepath.EvalSymlinks); m.Name != "install.sh" {
		t.Errorf("symlinked install dir: got %+v, want install.sh", m)
	}
	dangling := filepath.Join(root, "dangling")
	if err := os.Symlink(filepath.Join(root, "missing"), dangling); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	env = func(k string) string {
		if k == "AGENTBUS_INSTALL_DIR" {
			return dangling
		}
		return ""
	}
	if m := currentInstall("linux", exe, homeLink, env, filepath.EvalSymlinks); m.Name != "unknown" {
		t.Errorf("dangling install dir: got %+v, want unknown", m)
	}
}

func TestCurrentInstallNeverPanics(t *testing.T) {
	if m := CurrentInstall(); m.Name == "" {
		t.Fatal("CurrentInstall returned an empty name")
	}
}

func TestCapitalizeFirst(t *testing.T) {
	for in, want := range map[string]string{"": "", "run x": "Run x", "élan": "Élan", "Already": "Already", "1st": "1st"} {
		if got := capitalizeFirst(in); got != want {
			t.Errorf("capitalizeFirst(%q) = %q, want %q", in, got, want)
		}
	}
	if got := (InstallMechanism{}).HintSentence(); got == "" || got[0] != 'S' {
		t.Errorf("HintSentence = %q", got)
	}
}

// LocalAppData reached through a link resolves like AGENTBUS_INSTALL_DIR.
func TestCurrentInstallResolvesLocalAppData(t *testing.T) {
	env := func(k string) string {
		if k == "LocalAppData" {
			return `C:\Users\u\AppData\Local`
		}
		return ""
	}
	eval := func(p string) (string, error) {
		if p == `C:\Users\u\AppData\Local` {
			return `D:\real\Local`, nil
		}
		return p, nil
	}
	exe := `D:\real\Local\Programs\agentbus\agentbus.exe`
	if m := currentInstall("windows", exe, `C:\Users\u`, env, eval); m.Name != "install.ps1" {
		t.Fatalf("got %+v, want install.ps1", m)
	}
}

// When eval fails on the executable, the given path is used and a Homebrew
// Cellar path is still detected.
func TestCurrentInstallEvalFailureKeepsGivenPath(t *testing.T) {
	env := func(string) string { return "" }
	eval := func(p string) (string, error) { return "", errors.New("eval boom: " + p) }
	exe := "/opt/homebrew/Cellar/agentbus/1.23.2/bin/agentbus"
	m := currentInstall("darwin", exe, "/Users/e", env, eval)
	if m.Name != "homebrew" || m.Command != "brew upgrade agentbus" {
		t.Fatalf("got %+v, want homebrew with the brew upgrade command", m)
	}
}
