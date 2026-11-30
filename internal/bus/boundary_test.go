package bus

import (
	"errors"
	"strings"
	"testing"
)

// Recorded from a WSL2 Ubuntu session (abridged): / ext4, /tmp tmpfs,
// /mnt/c 9p (Windows C: drive), /mnt/d drvfs, and an ext4 mount nested
// under /mnt/c. A mount point with a space is escaped as \040.
const recordedMountinfo = `35 25 0:33 / / rw,relatime - ext4 /dev/sdc rw,discard,errors=remount-ro,data=ordered
60 35 0:41 / /tmp rw,nosuid,nodev - tmpfs tmpfs rw
78 35 0:50 / /mnt/c rw,noatime - 9p drvfs rw,dirsync,aname=drvfs;path=C:\;uid=1000;gid=1000;symlinkroot=/mnt/
79 35 0:51 / /mnt/d rw,noatime - drvfs D: rw,dirsync
80 78 0:33 /nested /mnt/c/nested rw,relatime - ext4 /dev/sdc rw
81 35 0:52 / /mnt/with\040space rw - 9p drvfs rw
`

func TestMountFSType(t *testing.T) {
	cases := []struct {
		dir, want string
		ok        bool
	}{
		{"/home/pat/.local/share/agentbus", "ext4", true},
		{"/tmp/agentbus", "tmpfs", true},
		{"/mnt/c/Users/pat/agentbus", "9p", true},
		{"/mnt/c", "9p", true},
		{"/mnt/cx/agentbus", "ext4", true}, // /mnt/cx is not under /mnt/c
		{"/mnt/d/agentbus", "drvfs", true},
		{"/mnt/c/nested/agentbus", "ext4", true}, // nested Linux mount under a 9p mount point
		{"/mnt/with space/x", "9p", true},
		{"relative/dir", "", false},
	}
	for _, c := range cases {
		got, ok := mountFSType(recordedMountinfo, c.dir)
		if got != c.want || ok != c.ok {
			t.Errorf("mountFSType(%q) = %q, %v; want %q, %v", c.dir, got, ok, c.want, c.ok)
		}
	}
	if _, ok := mountFSType("garbage line\n\n- -\n", "/x"); ok {
		t.Fatal("malformed mountinfo must not match")
	}
}

func TestMountFSTypeLaterEqualMountWins(t *testing.T) {
	mi := "1 0 0:1 / / rw - ext4 /dev/a rw\n" +
		"2 1 0:2 / /mnt/x rw - ext4 /dev/b rw\n" +
		"3 1 0:3 / /mnt/x rw - 9p drvfs rw\n"
	if got, ok := mountFSType(mi, "/mnt/x/y"); !ok || got != "9p" {
		t.Fatalf("overmount: got %q, %v; want the later 9p line", got, ok)
	}
}

func TestWSLPathRefusal(t *testing.T) {
	drives := func(d string) (string, bool) {
		switch d {
		case "Z:":
			return `\\wsl.localhost\Ubuntu\home\pat`, true
		case "Y:":
			return `\\fileserver\share`, true
		}
		return "", false
	}
	cases := []struct {
		abs     string
		refused bool
	}{
		{`\\wsl$\Ubuntu\home\pat\agentbus`, true},
		{`\\WSL$\Ubuntu\x`, true},
		{`\\wsl.localhost\Ubuntu\home\pat`, true},
		{`Z:\agentbus`, true},
		{`z:\agentbus`, true},
		{`Y:\agentbus`, false},
		{`C:\Users\pat\AppData\Local\agentbus`, false},
		{`\\server\wsl$\x`, false},
		{`\\wslx\Ubuntu`, false},
		{`\\?\UNC\wsl$\Ubuntu\x`, true},
		{`\\?\UNC\wsl.localhost\Ubuntu\x`, true},
		{`\\?\Z:\x`, true},
		{`\\?\Y:\x`, false},
		{`\\?\UNC\server\wsl$\x`, false},
	}
	for _, c := range cases {
		fs, refused := wslPathRefusal(c.abs, drives)
		if refused != c.refused {
			t.Errorf("wslPathRefusal(%q) = %q, %v; want refused=%v", c.abs, fs, refused, c.refused)
		}
	}
	if _, refused := wslPathRefusal(`Z:\x`, nil); refused {
		t.Fatal("no drive resolver: a drive letter path is allowed")
	}
}

func TestBoundaryErrorText(t *testing.T) {
	err := error(&BoundaryError{Dir: "/mnt/c/x", Filesystem: "9p", Suggestion: "$HOME/.local/share/agentbus"})
	var be *BoundaryError
	if !errors.As(err, &be) {
		t.Fatal("BoundaryError must be matchable with errors.As")
	}
	for _, want := range []string{"/mnt/c/x", "9p", "one side", "$HOME/.local/share/agentbus"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q lacks %q", err, want)
		}
	}
}

// TestWSLMountRefusal covers what the Linux platformBoundary decides once
// WSL is known (#47): a directory on a 9p or drvfs mount is refused with the
// text the windows-checklist expects, everything else is allowed.
func TestWSLMountRefusal(t *testing.T) {
	cases := []struct {
		dir     string
		refused bool
		fs      string
	}{
		{"/mnt/c/Users/pat/agentbus-test", true, "9p"},
		{"/mnt/d/agentbus-test", true, "drvfs"},
		{"/home/pat/agentbus-test", false, ""},
		{"/mnt/c/nested/agentbus-test", false, ""}, // ext4 mount nested under 9p
		{"/mnt/cx/agentbus-test", false, ""},       // not under /mnt/c, falls to /
	}
	for _, c := range cases {
		fs, sug, refused := wslMountRefusal(recordedMountinfo, c.dir)
		if refused != c.refused {
			t.Errorf("wslMountRefusal(%q) refused = %v, want %v", c.dir, refused, c.refused)
			continue
		}
		if !refused {
			continue
		}
		if !strings.HasPrefix(fs, c.fs+" (a Windows drive mounted in WSL)") || sug != "$HOME/.local/share/agentbus" {
			t.Errorf("wslMountRefusal(%q) = %q, %q", c.dir, fs, sug)
		}
	}
	if _, _, refused := wslMountRefusal("", "/mnt/c/x"); refused {
		t.Fatal("unreadable or empty mountinfo must allow")
	}
	err := error(&BoundaryError{Dir: "/mnt/c/x", Filesystem: "9p (a Windows drive mounted in WSL)", Suggestion: "$HOME/.local/share/agentbus"})
	want := "data directory /mnt/c/x is on 9p (a Windows drive mounted in WSL), across the Windows-WSL boundary: the database must stay on one side (SQLite locking does not work between Windows and WSL processes on one file); use a directory on this side's own disk, for example $HOME/.local/share/agentbus"
	if err.Error() != want {
		t.Fatalf("error text changed (update docs/windows-checklist.md):\n got %q\nwant %q", err, want)
	}
}
