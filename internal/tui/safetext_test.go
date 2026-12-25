package tui

import (
	"strings"
	"testing"

	"github.com/ericfitz/agentbus/internal/bus"
)

// hostile holds OSC 52, a cursor move, a carriage return, a C1 control and
// U+202E among visible text, newlines and a tab.
const hostile = "one\x1b]52;c;aGk=\x07\r\ntwo\x1b[5Athree\tfour\u009bfive\u202esix"

func assertHarmless(t *testing.T, view, stripped string) {
	t.Helper()
	for _, bad := range []string{"\x1b]52", "\x07", "\x1b[5A", "\r", "\u009b", "\u202e"} {
		if strings.Contains(view, bad) {
			t.Errorf("view holds %q:\n%q", bad, view)
		}
	}
	lines := strings.Split(stripped, "\n")
	for i, l := range lines {
		if strings.Contains(l, "one]52;c;aGk=") {
			if i+1 >= len(lines) || !strings.Contains(lines[i+1], "two[5Athree    fourfivesix") {
				t.Errorf("visible text, newline or tab lost:\n%s", stripped)
			}
			return
		}
	}
	t.Errorf("visible text lost:\n%s", stripped)
}

func TestMessageBodyCannotSendEscapes(t *testing.T) {
	f := newFixture(t)
	r := f.agentSend(t, "dev", hostile)
	f.onChannel(t, "dev", r.Seq)
	f.key("right")
	assertHarmless(t, f.m.View(), f.screen())
}

func TestWaitingDescriptionCannotSendEscapes(t *testing.T) {
	f := newFixture(t)
	if _, err := f.ab.CreateChannel(f.sam, "tasks/alpha", "memory"); err != nil {
		t.Fatal(err)
	}
	f.ownedTask(t, "tasks/alpha", "read me", hostile)
	f.run(f.m.statusCmd())
	f.key("esc")
	f.key("w")
	f.key("right")
	assertHarmless(t, f.m.View(), f.screen())
}

func TestSafeText(t *testing.T) {
	// The zero-width joiner stays; invalid bytes do not pass through raw.
	if got, want := safeText("a\u200db\tc\r\nd\x9b"), "a\u200db\tc\nd\ufffd"; got != want {
		t.Errorf("safeText = %q, want %q", got, want)
	}
}

// Subjects stored before the bus refused control characters are still drawn.
func TestOldSubjectCannotSendEscapes(t *testing.T) {
	const old = "old\x1b]52;c;aGk=\x07\x1b[5A\u202esubject"
	f := newFixture(t)
	r := f.agentSend(t, "dev", "body")
	if _, err := rawDB(t, f.c.cfg).Exec("UPDATE messages SET subject=? WHERE seq=?", old, r.Seq); err != nil {
		t.Fatal(err)
	}
	f.onChannel(t, "dev", r.Seq)
	check := func(where, view string) {
		t.Helper()
		if !strings.Contains(view, "old]52;c;aGk=[5Asubject") {
			t.Errorf("%s: subject not drawn:\n%q", where, view)
		}
		for _, bad := range []string{"\x1b]52", "\x07", "\x1b[5A", "\u202e"} {
			if strings.Contains(view, bad) {
				t.Errorf("%s holds %q", where, bad)
			}
		}
	}
	check("collapsed", f.m.View())
	f.key("right")
	check("expanded", f.m.View())
	check("memory title", memTitle(bus.Message{Subject: old}))
}
