package cli

import (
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
				if want := "Run `" + tc.wantCmd + "`"; h != want {
					t.Errorf("Hint = %q, want %q", h, want)
				}
			} else if !strings.Contains(h, "docs/install.md") {
				t.Errorf("Hint = %q, want docs/install.md", h)
			}
		})
	}
}

func TestCurrentInstallNeverPanics(t *testing.T) {
	if m := CurrentInstall(); m.Name == "" {
		t.Fatal("CurrentInstall returned an empty name")
	}
}
