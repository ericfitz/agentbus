package bus

import (
	"errors"
	"strconv"
	"strings"
	"testing"
)

func TestLookalikeKey(t *testing.T) {
	same := [][2]string{
		{"tmi", "tm\u0456"}, {"Sam", "sam"}, {"agent1", "agentl"}, {"b0t", "bot"},
		{"a\u200bb", "ab"}, {"a\u00adb", "ab"}, {"x\u2010y", "x-y"},
		// Blank-looking runes vanish, so a space cannot tell two names apart.
		{"tmi ", "tmi"}, {" tmi", "tmi"}, {"tmi\u00a0", "tmi"}, {"tmi\u3000", "tmi"}, {"tmi\u2800", "tmi"},
		{"general ", "general"},
		{"tmi\U00016FE4", "tmi"}, {"tmi\U0001D159", "tmi"},
		// Capitals whose lowercase form is in the table fold like it.
		{"\u03a3x", "\u03c3x"},
	}
	for _, p := range same {
		if a, b := lookalikeKey(p[0]), lookalikeKey(p[1]); a != b {
			t.Errorf("lookalikeKey(%q)=%q != lookalikeKey(%q)=%q", p[0], a, p[1], b)
		}
	}
	diff := [][2]string{
		{"foo-bar", "foo.bar"}, {"foo-bar", "foobar"}, {"Борис", "Бодис"},
	}
	for _, p := range diff {
		if a, b := lookalikeKey(p[0]), lookalikeKey(p[1]); a == b {
			t.Errorf("lookalikeKey(%q) == lookalikeKey(%q) == %q", p[0], p[1], a)
		}
	}
}

func TestRegisterRefusesLookalikeName(t *testing.T) {
	const want = "looks like existing"
	reg := func(b *Bus, name string) error {
		_, err := b.RegisterWithClient(name, "", "ctx", true, false, "claude-code", "2.0")
		return err
	}
	refused := func(t *testing.T, err error, existing string) {
		t.Helper()
		var e *Error
		if !errors.As(err, &e) || e.Code != "validation" || !strings.Contains(e.Message, want+" "+strconv.Quote(existing)) {
			t.Fatalf("err = %v, want %s %q", err, want, existing)
		}
	}
	t.Run("keyless", func(t *testing.T) {
		b := newTestBus(t)
		if err := reg(b, "tmi"); err != nil {
			t.Fatal(err)
		}
		refused(t, reg(openOther(t, b), "tm\u0456"), "tmi")
	})
	t.Run("keyed", func(t *testing.T) {
		b := newTestBus(t)
		if _, err := b.RegisterSession(RegisterOptions{Name: "Sam", Context: "c", SessionKey: "K1"}); err != nil {
			t.Fatal(err)
		}
		_, err := openOther(t, b).RegisterSession(RegisterOptions{Name: "sam", Context: "c", SessionKey: "K2"})
		refused(t, err, "Sam")
	})
	t.Run("offline", func(t *testing.T) {
		b := newTestBus(t)
		mustExec(t, b.sqldb, "INSERT INTO subscriptions(sender,channel,cursor_seq,last_activity) VALUES('Pat','dm/Pat',0,?)", b.nowMs()-rememberedNameMs+60_000)
		refused(t, reg(b, "P\u0430t"), "Pat")
	})
	t.Run("long offline", func(t *testing.T) {
		b := newTestBus(t)
		mustExec(t, b.sqldb, "INSERT INTO subscriptions(sender,channel,cursor_seq,last_activity) VALUES('Pat','dm/Pat',0,?)", b.nowMs()-rememberedNameMs-60_000)
		if err := reg(b, "pat"); err != nil {
			t.Fatal(err)
		}
	})
	// Registering counts as activity even when nothing is ever received.
	t.Run("register refreshes", func(t *testing.T) {
		b := newTestBus(t)
		mustExec(t, b.sqldb, "INSERT INTO subscriptions(sender,channel,cursor_seq,last_activity) VALUES('Pat','dm/Pat',0,1)")
		if err := reg(b, "Pat"); err != nil {
			t.Fatal(err)
		}
		mustExec(t, b.sqldb, "DELETE FROM sessions")
		refused(t, reg(openOther(t, b), "pat"), "Pat")
	})
	// A session that stays up past the window without receiving is protected
	// from its last heartbeat, not from its last receive.
	t.Run("heartbeat refreshes", func(t *testing.T) {
		b := newTestBus(t)
		if err := reg(b, "Pat"); err != nil {
			t.Fatal(err)
		}
		mustExec(t, b.sqldb, "UPDATE subscriptions SET last_activity=1")
		if err := b.Heartbeat(); err != nil {
			t.Fatal(err)
		}
		if err := b.EndSessions(); err != nil {
			t.Fatal(err)
		}
		refused(t, reg(openOther(t, b), "pat"), "Pat")
	})
	// The suffix walk does not hand out a used-before tmi2 beside a TMI2 that
	// is live, or offline but remembered.
	t.Run("suffix used before", func(t *testing.T) {
		for _, live := range []bool{true, false} {
			b := newTestBus(t)
			mustExec(t, b.sqldb, "INSERT INTO subscriptions(sender,channel,cursor_seq,last_activity) VALUES('tmi2','dm/tmi2',0,1)")
			if err := reg(b, "tmi"); err != nil {
				t.Fatal(err)
			}
			other := openOther(t, b)
			if err := reg(other, "TMI2"); err != nil {
				t.Fatal(err)
			}
			if !live {
				if err := other.EndSessions(); err != nil {
					t.Fatal(err)
				}
			}
			r, err := openOther(t, b).RegisterSession(RegisterOptions{Name: "tmi", Context: "c"})
			if err != nil || r.Sender != "tmi3" {
				t.Fatalf("live %v: %q, %v; want tmi3", live, r.Sender, err)
			}
		}
	})
	// tui_name is the human's even while no agentbus TUI has ever run.
	t.Run("human", func(t *testing.T) {
		b := newTestBus(t)
		b.cfg.TUIName = "pat2"
		refused(t, reg(b, "PAT2"), "pat2")
		if err := reg(b, "pat"); err != nil {
			t.Fatal(err)
		}
		r, err := openOther(t, b).RegisterSession(RegisterOptions{Name: "pat", Context: "c"})
		if err != nil || r.Sender != "pat3" {
			t.Fatalf("%q, %v; want pat3, not the human's name", r.Sender, err)
		}
		if err := reg(openOther(t, b), "pat2"); err != nil {
			t.Fatalf("the agentbus TUI registers as itself: %v", err)
		}
		// A lookalike that was there first still blocks it, like any new name.
		b = newTestBus(t)
		b.cfg.TUIName = "Kim"
		if err := reg(b, "Kim"); err != nil {
			t.Fatal(err)
		}
		o := openOther(t, b)
		o.cfg.TUIName = "KIM"
		refused(t, reg(o, "KIM"), "Kim")
	})
	// The suffix walk steps over a suffixed name that looks like another's.
	t.Run("suffix", func(t *testing.T) {
		for _, key := range []string{"", "K2"} {
			b := newTestBus(t)
			if err := reg(b, "tmi"); err != nil {
				t.Fatal(err)
			}
			if err := reg(openOther(t, b), "TMI2"); err != nil {
				t.Fatal(err)
			}
			r, err := openOther(t, b).RegisterSession(RegisterOptions{Name: "tmi", Context: "c", SessionKey: key})
			if err != nil || r.Sender != "tmi3" {
				t.Fatalf("key %q: %q, %v; want tmi3", key, r.Sender, err)
			}
		}
	})
	t.Run("discovery off", func(t *testing.T) {
		b := newTestBus(t)
		if err := reg(b, "tmi"); err != nil {
			t.Fatal(err)
		}
		o := openOther(t, b)
		o.cfg.DiscoveryEnabled = false
		if err := reg(o, "TMI"); err == nil || strings.Contains(err.Error(), `"tmi"`) {
			t.Fatalf("err = %v, want a refusal that does not name tmi", err)
		}
		if err := o.EnsureChannel("dm\u2215TMI", "ordinary"); err == nil || strings.Contains(err.Error(), `"dm/tmi"`) {
			t.Fatalf("err = %v, want a refusal that does not name tmi's inbox", err)
		}
	})
	t.Run("subagent", func(t *testing.T) {
		b := newTestBus(t)
		if err := reg(b, "Sam"); err != nil {
			t.Fatal(err)
		}
		if _, err := b.RegisterSession(RegisterOptions{Name: "impl", Parent: "Sam", Context: "c"}); err != nil {
			t.Fatal(err)
		}
		_, err := b.RegisterSession(RegisterOptions{Name: "lmpl", Parent: "Sam", Context: "c"})
		refused(t, err, "Sam/impl")
		for parent, existing := range map[string]string{"SAM": "Sam", "SAM/x": "Sam", "Sam/lmpl": "Sam/impl"} {
			_, err = b.RegisterSession(RegisterOptions{Name: "other", Parent: parent, Context: "c"})
			refused(t, err, existing)
			if !strings.Contains(err.Error(), "parent ") {
				t.Errorf("err = %v, want it to say parent", err)
			}
		}
		for _, o := range []RegisterOptions{{Name: "other", Parent: "Sam/HUMAN"}, {Name: "HUMAN", Parent: "Sam"}} {
			b.cfg.TUIName = "human"
			if _, err := b.RegisterSession(o); err == nil || !strings.Contains(err.Error(), "tui_name") {
				t.Errorf("%s/%s: err = %v, want a tui_name refusal", o.Parent, o.Name, err)
			}
		}
		for _, parent := range []string{"Sam/", "/Sam", "Sam//impl", "/", "Sam/\u200b", "Sam\u2215x", "Sam/" + TaskSenderName, "Sam/" + LeaseSenderName + "/x"} {
			if _, err := b.RegisterSession(RegisterOptions{Name: "other", Parent: parent, Context: "c"}); err == nil {
				t.Errorf("parent %q registered", parent)
			}
		}
	})
	t.Run("re-register", func(t *testing.T) {
		b := newTestBus(t)
		mustExec(t, b.sqldb, "INSERT INTO subscriptions(sender,channel,cursor_seq,last_activity) VALUES('Kim','dm/Kim',0,1),('kim','dm/kim',0,1)")
		if err := reg(b, "Kim"); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("non-Latin", func(t *testing.T) {
		if err := reg(newTestBus(t), "Александрович"); err != nil {
			t.Fatal(err)
		}
	})
}

func TestChannelRefusesLookalike(t *testing.T) {
	b := newTestBus(t)
	if _, err := b.RegisterWithClient("as", "", "ctx", true, false, "claude-code", "2.0"); err != nil {
		t.Fatal(err)
	}
	refused := func(err error) {
		t.Helper()
		var e *Error
		if !errors.As(err, &e) || e.Code != "validation" || !strings.Contains(e.Message, `looks like existing "general"`) {
			t.Fatalf("err = %v, want looks like existing \"general\"", err)
		}
	}
	_, err := b.CreateChannel("as", "gener\u0430l", "ordinary")
	refused(err)
	refused(b.EnsureChannel("General", "ordinary"))
	for _, n := range []string{"proj-foo-bar", "proj-foo.bar"} {
		if _, err := b.CreateChannel("as", n, "ordinary"); err != nil {
			t.Fatal(err)
		}
	}
	// A pre-existing colliding pair keeps working.
	mustExec(t, b.sqldb, "INSERT INTO channels(name,kind,created_seq,evicted_before_seq,created_at) VALUES('General','ordinary',0,0,1)")
	if err := b.EnsureChannel("General", "ordinary"); err != nil {
		t.Fatal(err)
	}
	// ensureDefaults is not checked: general is recreated beside a lookalike.
	mustExec(t, b.sqldb, "DELETE FROM channels WHERE name IN ('general','General')")
	mustExec(t, b.sqldb, "INSERT INTO channels(name,kind,created_seq,evicted_before_seq,created_at) VALUES('Genera\u217c','ordinary',0,0,1)")
	o := openOther(t, b)
	if k, err := o.ChannelKind("general"); err != nil || k != "ordinary" {
		t.Fatalf("general kind=%q err=%v", k, err)
	}
}
