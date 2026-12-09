package cli

import (
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
)

// InstallMechanism names how agentbus was installed and the command that
// upgrades it. Agentbus never runs the command; it only prints it.
type InstallMechanism struct {
	Name    string // homebrew, scoop, winget, install.sh, install.ps1, unknown
	Command string // empty for unknown
}

const (
	installShCmd  = "curl -fsSL https://github.com/ericfitz/agentbus/releases/latest/download/install.sh | sh"
	installPs1Cmd = "irm https://github.com/ericfitz/agentbus/releases/latest/download/install.ps1 | iex"
)

// DetectInstall classifies exe by path alone, never touching the file system.
// Paths are split and compared by osName, not by the OS running the process:
// on "windows" either separator is accepted and case is ignored. First match
// wins; anything unrecognized (or an empty exe) is "unknown".
func DetectInstall(osName, exe, home string, getenv func(string) string) InstallMechanism {
	unknown := InstallMechanism{Name: "unknown"}
	if exe == "" {
		return unknown
	}
	win := osName == "windows"
	norm := func(p string) string {
		if win {
			return strings.ToLower(strings.ReplaceAll(p, "/", `\`))
		}
		return p
	}
	e := norm(exe)
	switch {
	case strings.Contains(exe, "/Cellar/agentbus/"):
		return InstallMechanism{"homebrew", "brew upgrade agentbus"}
	case win && strings.Contains(e, `\scoop\apps\agentbus\`):
		return InstallMechanism{"scoop", "scoop update agentbus"}
	case win && strings.Contains(e, `\microsoft\winget\packages\`):
		return InstallMechanism{"winget", "winget upgrade ericfitz.agentbus"}
	}
	var dir, want string
	if win {
		dir = e[:max(strings.LastIndex(e, `\`), 0)]
		want = getenv("AGENTBUS_INSTALL_DIR")
		if want == "" {
			if la := getenv("LocalAppData"); la != "" {
				want = la + `\Programs\agentbus`
			}
		}
		if want != "" && dir == strings.TrimRight(norm(want), `\`) {
			return InstallMechanism{"install.ps1", installPs1Cmd}
		}
		return unknown
	}
	dir = path.Dir(exe)
	want = getenv("AGENTBUS_INSTALL_DIR")
	if want == "" && home != "" {
		want = home + "/.local/bin"
	}
	if want != "" && dir == path.Clean(want) {
		return InstallMechanism{"install.sh", installShCmd}
	}
	return unknown
}

// Hint is the one-line instruction for upgrading.
func (m InstallMechanism) Hint() string {
	if m.Command == "" {
		return "See docs/install.md (https://github.com/ericfitz/agentbus/blob/main/docs/install.md) to install the new version"
	}
	return "Run `" + m.Command + "`"
}

// CurrentInstall detects the mechanism of the running executable, with
// symlinks resolved (Homebrew's bin entry points into the Cellar).
func CurrentInstall() InstallMechanism {
	exe, err := os.Executable()
	if err != nil {
		return InstallMechanism{Name: "unknown"}
	}
	if r, err := filepath.EvalSymlinks(exe); err == nil {
		exe = r
	}
	home, _ := os.UserHomeDir()
	return DetectInstall(runtime.GOOS, exe, home, os.Getenv)
}
