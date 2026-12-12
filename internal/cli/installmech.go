package cli

import (
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"unicode"
	"unicode/utf8"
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
	e := strings.ToLower(strings.ReplaceAll(exe, "/", `\`))
	switch {
	case !win && strings.Contains(exe, "/Cellar/agentbus/"):
		return InstallMechanism{"homebrew", "brew upgrade agentbus"}
	case win && strings.Contains(e, `\scoop\apps\agentbus\`):
		return InstallMechanism{"scoop", "scoop update agentbus"}
	case win && strings.Contains(e, `\microsoft\winget\packages\`):
		return InstallMechanism{"winget", "winget upgrade ericfitz.agentbus"}
	}
	var dir, want string
	if win {
		dir = winClean(path.Dir(strings.ReplaceAll(e, `\`, "/")))
		want = getenv("AGENTBUS_INSTALL_DIR")
		if want == "" {
			if la := getenv("LocalAppData"); la != "" {
				want = la + `\Programs\agentbus`
			}
		}
		if want != "" && dir == winClean(want) {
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

// winClean lower-cases a Windows path, accepts either separator and cleans it
// ("." and ".." elements, repeated and trailing separators), returning it with
// backslashes. It works on any host OS.
func winClean(p string) string {
	c := path.Clean(strings.ReplaceAll(strings.ToLower(p), `\`, "/"))
	return strings.ReplaceAll(c, "/", `\`)
}

// Hint is the one-line instruction for upgrading, lower case so it reads right
// after a colon.
func (m InstallMechanism) Hint() string {
	if m.Command == "" {
		return "see docs/install.md (https://github.com/ericfitz/agentbus/blob/main/docs/install.md) to install the new version"
	}
	return "run `" + m.Command + "`"
}

// HintSentence is Hint with the first letter capitalized, for a sentence of
// its own.
func (m InstallMechanism) HintSentence() string {
	return capitalizeFirst(m.Hint())
}

// capitalizeFirst upper-cases the first rune of s; "" stays "".
func capitalizeFirst(s string) string {
	r, n := utf8.DecodeRuneInString(s)
	if n == 0 {
		return s
	}
	return string(unicode.ToUpper(r)) + s[n:]
}

// CurrentInstall detects the mechanism of the running executable, with
// symlinks resolved (Homebrew's bin entry points into the Cellar).
func CurrentInstall() InstallMechanism {
	exe, err := os.Executable()
	if err != nil {
		return InstallMechanism{Name: "unknown"}
	}
	home, _ := os.UserHomeDir()
	return currentInstall(runtime.GOOS, exe, home, os.Getenv, filepath.EvalSymlinks)
}

// currentInstall resolves symlinks in exe, home, AGENTBUS_INSTALL_DIR and LocalAppData with
// eval (a path that cannot be resolved keeps its given form) so that a
// symlinked home or install directory still matches.
func currentInstall(goos, exe, home string, getenv func(string) string, eval func(string) (string, error)) InstallMechanism {
	resolve := func(p string) string {
		if p == "" {
			return p
		}
		if r, err := eval(p); err == nil {
			return r
		}
		return p
	}
	env := func(k string) string {
		if k == "AGENTBUS_INSTALL_DIR" || k == "LocalAppData" {
			return resolve(getenv(k))
		}
		return getenv(k)
	}
	return DetectInstall(goos, resolve(exe), resolve(home), env)
}
