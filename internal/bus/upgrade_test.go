package bus

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ericfitz/agentbus/internal/config"
	"github.com/ericfitz/agentbus/internal/procs"
)

// agentOn opens a second Bus on cfg (another process) and registers name on
// it, keyed when key != "".
func agentOn(t *testing.T, cfg config.Config, name, key string) *Bus {
	return agentCtxOn(t, cfg, name, key, "repo")
}

func agentCtxOn(t *testing.T, cfg config.Config, name, key, context string) *Bus {
	t.Helper()
	b := otherBus(t, cfg)
	if _, err := b.RegisterSession(RegisterOptions{Name: name, Context: context, Resume: true, SessionKey: key}); err != nil {
		t.Fatal(err)
	}
	return b
}

// otherBus opens a second Bus on cfg with no session.
func otherBus(t *testing.T, cfg config.Config) *Bus {
	t.Helper()
	b, err := openSynced(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	return b
}

type stored struct {
	Seq                               int64
	Sender, Context, Subject, Content string
	Tags                              []string
}

func channelMsgs(t *testing.T, b *Bus, channel string) []stored {
	t.Helper()
	rows, err := b.db.Query("SELECT seq, sender, context, subject, content FROM messages WHERE channel=? ORDER BY seq", channel)
	if err != nil {
		t.Fatal(err)
	}
	var out []stored
	for rows.Next() {
		var m stored
		if err := rows.Scan(&m.Seq, &m.Sender, &m.Context, &m.Subject, &m.Content); err != nil {
			t.Fatal(err)
		}
		out = append(out, m)
	}
	_ = rows.Close()
	for i := range out {
		tags, err := tagsOf(b.db, out[i].Seq)
		if err != nil {
			t.Fatal(err)
		}
		out[i].Tags = tags
	}
	return out
}

func upgradeMsgs(t *testing.T, b *Bus, channel string) []stored {
	t.Helper()
	var out []stored
	for _, m := range channelMsgs(t, b, channel) {
		if m.Sender == CoordinatorName {
			out = append(out, m)
		}
	}
	return out
}

func senders(st DrainStatus) []string {
	out := []string{}
	for _, p := range st.Participants {
		out = append(out, p.Sender)
	}
	return out
}

func participant(t *testing.T, st DrainStatus, name string) DrainParticipant {
	t.Helper()
	for _, p := range st.Participants {
		if p.Sender == name {
			return p
		}
	}
	t.Fatalf("no participant %q in %v", name, senders(st))
	return DrainParticipant{}
}

func sendTo(t *testing.T, b *Bus, as, channel, content string, replyTo *int64) {
	t.Helper()
	if _, err := b.Send(as, SendInput{Channel: channel, Content: content, ReplyTo: replyTo}); err != nil {
		t.Fatal(err)
	}
}

func dmSeq(t *testing.T, b *Bus, name string) int64 {
	t.Helper()
	var s int64
	if err := b.db.QueryRow("SELECT drain_dm_seq FROM upgrade_participants WHERE sender=?", name).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestStartDrainNotifies(t *testing.T) {
	b := newTestBus(t)
	repo := agentOn(t, b.cfg, "repo", "")
	agentOn(t, b.cfg, "api", "")
	agentCtxOn(t, b.cfg, "eric", "", TUIContext)
	if _, err := repo.Register("impl", "repo", "repo", true); err != nil {
		t.Fatal(err)
	}
	st, started, err := b.StartDrain("1.24.0")
	if err != nil || !started {
		t.Fatalf("started=%v err=%v", started, err)
	}
	if got := senders(st); !reflect.DeepEqual(got, []string{"api", "repo"}) {
		t.Fatalf("participants %v", got)
	}
	if st.Phase != DrainDraining || st.StartedBuild != "1.24.0" || st.ID != 1 {
		t.Fatalf("status %+v", st)
	}
	if got := st.DeadlineAt - st.StartedAt; got != int64(30*time.Minute/time.Millisecond) {
		t.Fatalf("deadline - start = %d", got)
	}
	if st.LiveSessions != 4 {
		t.Fatalf("live sessions %d", st.LiveSessions)
	}
	for _, ch := range []string{"general", "dm/repo", "dm/api"} {
		ms := upgradeMsgs(t, b, ch)
		if len(ms) != 1 {
			t.Fatalf("%s has %d coordinator messages", ch, len(ms))
		}
		if ms[0].Context != "upgrade" || !reflect.DeepEqual(ms[0].Tags, []string{"maintenance", "upgrade"}) {
			t.Fatalf("%s: %+v", ch, ms[0])
		}
	}
	if ms := channelMsgs(t, b, "dm/eric"); len(ms) != 0 {
		t.Fatalf("TUI got %v", ms)
	}
	if ms := channelMsgs(t, b, "dm/repo/impl"); len(ms) != 0 {
		t.Fatalf("subagent got %v", ms)
	}
	kind, err := b.ChannelKind("dm/agentbus-upgrade")
	if err != nil || kind == "" {
		t.Fatalf("coordinator inbox kind=%q err=%v", kind, err)
	}
	if g := upgradeMsgs(t, b, "general")[0]; g.Subject != noticeSubject || g.Content != noticeContent {
		t.Fatalf("notice %+v", g)
	}
	if d := upgradeMsgs(t, b, "dm/repo")[0]; d.Subject != drainDMSubject || d.Content != drainDMContent(30) || d.Seq != dmSeq(t, b, "repo") {
		t.Fatalf("drain DM %+v", d)
	}
}

func TestStartDrainTwice(t *testing.T) {
	b := newTestBus(t)
	agentOn(t, b.cfg, "repo", "")
	st1, started, err := b.StartDrain("1")
	if err != nil || !started {
		t.Fatal(started, err)
	}
	st2, started, err := b.StartDrain("2")
	if err != nil || started || st2.ID != st1.ID || st2.StartedBuild != "1" {
		t.Fatalf("attach: started=%v err=%v %+v", started, err, st2)
	}
	if n := len(upgradeMsgs(t, b, "general")); n != 1 {
		t.Fatalf("general has %d", n)
	}
}

func TestStartDrainConcurrent(t *testing.T) {
	b := newTestBus(t)
	agentOn(t, b.cfg, "repo", "")
	var wg sync.WaitGroup
	res := make([]bool, 2)
	for i := range res {
		o := otherBus(t, b.cfg)
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, started, err := o.StartDrain("1")
			if err != nil {
				t.Error(err)
			}
			res[i] = started
		}()
	}
	wg.Wait()
	if res[0] == res[1] {
		t.Fatalf("started=%v", res)
	}
	if n := len(upgradeMsgs(t, b, "general")); n != 1 {
		t.Fatalf("general has %d", n)
	}
	if n := len(upgradeMsgs(t, b, "dm/repo")); n != 1 {
		t.Fatalf("dm/repo has %d", n)
	}
}

func TestReadyFromAnySendToCoordinator(t *testing.T) {
	b := newTestBus(t)
	repo := agentOn(t, b.cfg, "repo", "")
	api := agentOn(t, b.cfg, "api", "")
	third := agentOn(t, b.cfg, "third", "")
	agentOn(t, b.cfg, "fourth", "") // never replies, keeps the drain open
	outsider := agentCtxOn(t, b.cfg, "eric", "", TUIContext)
	if _, err := repo.Register("impl", "repo", "repo", true); err != nil {
		t.Fatal(err)
	}
	if _, _, err := b.StartDrain("1"); err != nil {
		t.Fatal(err)
	}
	inbox := DMChannel(CoordinatorName)
	seq := dmSeq(t, b, "repo")
	if _, err := repo.Send("repo", SendInput{Channel: inbox, Content: "checkpointed\nmore", ReplyTo: &seq}); err != nil {
		t.Fatal(err)
	}
	sendTo(t, api, "api", inbox, "ok", nil)
	general := upgradeMsgs(t, b, "general")[0].Seq
	sendTo(t, third, "third", inbox, "fine", &general)
	st, err := b.DrainStatus()
	if err != nil {
		t.Fatal(err)
	}
	r := participant(t, st, "repo")
	if !r.Ready || r.Reply != "checkpointed" || r.ReadyAt == 0 {
		t.Fatalf("repo %+v", r)
	}
	for _, n := range []string{"api", "third"} {
		if p := participant(t, st, n); !p.Ready {
			t.Fatalf("%s not ready", n)
		}
	}
	if participant(t, st, "fourth").Ready {
		t.Fatal("fourth is ready")
	}
	// A second send changes nothing.
	sendTo(t, repo, "repo", inbox, "again", nil)
	st, _ = b.DrainStatus()
	if r2 := participant(t, st, "repo"); r2.ReadyAt != r.ReadyAt || r2.Reply != "checkpointed" {
		t.Fatalf("second send changed %+v", r2)
	}
	// Non-participants and subagents are stored and mark nobody.
	sendTo(t, outsider, "eric", inbox, "hello", nil)
	sendTo(t, repo, "repo/impl", inbox, "done", nil)
	st, _ = b.DrainStatus()
	if got := senders(st); !reflect.DeepEqual(got, []string{"api", "fourth", "repo", "third"}) {
		t.Fatalf("participants %v", got)
	}
	if n := len(channelMsgs(t, b, inbox)); n != 6 {
		t.Fatalf("%d messages stored in the coordinator inbox", n)
	}
	if p := participant(t, st, "fourth"); p.Ready {
		t.Fatal("a non-participant send marked someone")
	}
}

func TestReplyIsCleaned(t *testing.T) {
	long := strings.Repeat("é", 300)
	for in, want := range map[string]string{
		"first\nsecond": "first",
		"  padded  ":    "padded",
		"a\u202eb":      "ab",
		"\n\nlate line": "late line",
		long:            strings.Repeat("é", 200),
		"bad\xffutf":    "badutf",
	} {
		if got := replyLine(in); got != want {
			t.Errorf("replyLine(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestReplyAfterFinalChangesNothing(t *testing.T) {
	b := newTestBus(t)
	repo := agentOn(t, b.cfg, "repo", "")
	agentOn(t, b.cfg, "api", "")
	if _, _, err := b.StartDrain("1"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.ForceDrain(); err != nil {
		t.Fatal(err)
	}
	sendTo(t, repo, "repo", DMChannel(CoordinatorName), "late", nil)
	st, _ := b.DrainStatus()
	if participant(t, st, "repo").Ready {
		t.Fatal("a reply after final marked the participant")
	}
}

func TestAdvanceWhenAllReadyOrGone(t *testing.T) {
	b := newTestBus(t)
	ready := agentOn(t, b.cfg, "ready", "")
	gone := agentOn(t, b.cfg, "gone", "")
	stale := agentOn(t, b.cfg, "stale", "")
	if _, _, err := b.StartDrain("1"); err != nil {
		t.Fatal(err)
	}
	sendTo(t, ready, "ready", DMChannel(CoordinatorName), "ok", nil)
	if st, _ := b.DrainStatus(); st.Phase != DrainDraining {
		t.Fatalf("phase %s with a pending participant", st.Phase)
	}
	if err := gone.EndSessions(); err != nil {
		t.Fatal(err)
	}
	if _, err := stale.db.Exec("UPDATE sessions SET heartbeat=heartbeat-?, registered_at=registered_at WHERE sender='stale'", int64(time.Hour/time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	st, err := otherBus(t, b.cfg).DrainStatus()
	if err != nil {
		t.Fatal(err)
	}
	if st.Phase != DrainFinal || st.FinalAt == 0 {
		t.Fatalf("status %+v", st)
	}
	// A participant with no live row still gets the final DM: it reads it
	// when it returns.
	for _, name := range []string{"gone", "stale"} {
		ms := upgradeMsgs(t, b, "dm/"+name)
		if len(ms) != 2 || ms[1].Subject != finalDMSubject {
			t.Fatalf("%s has %+v, want the drain DM then the final DM", name, ms)
		}
	}
	ms := upgradeMsgs(t, b, "dm/ready")
	if len(ms) != 2 {
		t.Fatalf("ready has %d coordinator messages", len(ms))
	}
	fin := ms[1]
	if fin.Subject != finalDMSubject || !reflect.DeepEqual(fin.Tags, []string{"maintenance", "needs-human", "upgrade"}) {
		t.Fatalf("final DM %+v", fin)
	}
	var seq int64
	if err := b.db.QueryRow("SELECT final_dm_seq FROM upgrade_participants WHERE sender='ready'").Scan(&seq); err != nil || seq != fin.Seq {
		t.Fatalf("final_dm_seq=%d err=%v want %d", seq, err, fin.Seq)
	}
	before := len(channelMsgs(t, b, "dm/ready"))
	if _, err := b.DrainStatus(); err != nil {
		t.Fatal(err)
	}
	if n := len(channelMsgs(t, b, "dm/ready")); n != before {
		t.Fatalf("second DrainStatus added messages: %d to %d", before, n)
	}
}

func TestFlipSendsOneFinalDMPerRecipient(t *testing.T) {
	b := newTestBus(t)
	agentOn(t, b.cfg, "a", "")
	agentOn(t, b.cfg, "b", "")
	if _, _, err := b.StartDrain("1"); err != nil {
		t.Fatal(err)
	}
	// Open the buses before the drain is due: an Open on an overdue drain
	// flips it, and then nothing would race.
	var others []*Bus
	for range 8 {
		others = append(others, otherBus(t, b.cfg))
	}
	if _, err := b.db.Exec("UPDATE upgrade_drain SET deadline_at=1"); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	start := make(chan struct{})
	for _, o := range others {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if _, err := o.DrainStatus(); err != nil {
				t.Error(err)
			}
		}()
	}
	close(start)
	wg.Wait()
	for _, ch := range []string{"dm/a", "dm/b"} {
		var n int
		if err := b.db.QueryRow("SELECT count(*) FROM messages WHERE channel=? AND subject=?", ch, finalDMSubject).Scan(&n); err != nil || n != 1 {
			t.Fatalf("%s: %d final DMs, err=%v", ch, n, err)
		}
	}
}

func TestDeadlineAutoForces(t *testing.T) {
	b := newTestBus(t)
	agentOn(t, b.cfg, "repo", "")
	agentOn(t, b.cfg, "api", "")
	st, _, err := b.StartDrain("1")
	if err != nil {
		t.Fatal(err)
	}
	late := time.UnixMilli(st.DeadlineAt + 1)
	// The participants keep heartbeating.
	if _, err := b.db.Exec("UPDATE sessions SET heartbeat=?", late.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	fresh := otherBus(t, b.cfg)
	fresh.Now = func() time.Time { return late }
	got, err := fresh.DrainStatus()
	if err != nil {
		t.Fatal(err)
	}
	if got.Phase != DrainFinal || got.FinalAt != late.UnixMilli() {
		t.Fatalf("status %+v", got)
	}
	for _, n := range []string{"dm/repo", "dm/api"} {
		var c int
		if err := b.db.QueryRow("SELECT count(*) FROM messages WHERE channel=? AND subject=?", n, finalDMSubject).Scan(&c); err != nil || c != 1 {
			t.Fatalf("%s: %d final DMs err=%v", n, c, err)
		}
	}
}

func TestForceAndCancel(t *testing.T) {
	b := newTestBus(t)
	agentOn(t, b.cfg, "repo", "")
	gone := agentOn(t, b.cfg, "gone", "")
	if _, err := b.ForceDrain(); err == nil || !strings.Contains(err.Error(), "no upgrade drain") {
		t.Fatalf("force from none: %v", err)
	}
	if _, canceled, err := b.CancelDrain(); err != nil || canceled {
		t.Fatalf("cancel from none: %v %v", canceled, err)
	}
	if n := len(upgradeMsgs(t, b, "general")); n != 0 {
		t.Fatalf("cancel from none sent %d", n)
	}
	var cancelIDs []int64
	for _, phase := range []DrainPhase{DrainDraining, DrainFinal} {
		if _, _, err := b.StartDrain("1"); err != nil {
			t.Fatal(err)
		}
		if err := gone.EndSessions(); err != nil && phase == DrainDraining {
			t.Fatal(err)
		}
		if phase == DrainFinal {
			st, err := b.ForceDrain()
			if err != nil || st.Phase != DrainFinal || st.FinalAt == 0 {
				t.Fatalf("force from draining: %+v %v", st, err)
			}
			again, err := b.ForceDrain()
			if err != nil || again.FinalAt != st.FinalAt || again.Phase != DrainFinal {
				t.Fatalf("force from final changed: %+v %v", again, err)
			}
		}
		if cur, _ := b.readDrainStatus(); cur.Phase != phase || cur.ID != int64(len(cancelIDs)+1) {
			t.Fatalf("before cancel: phase %s id %d, want %s", cur.Phase, cur.ID, phase)
		}
		general := len(upgradeMsgs(t, b, "general"))
		repoDMs := len(upgradeMsgs(t, b, "dm/repo"))
		goneDMs := len(upgradeMsgs(t, b, "dm/gone"))
		st, canceled, err := b.CancelDrain()
		if err != nil || !canceled || st.Phase != DrainNone || st.FinalAt != 0 {
			t.Fatalf("cancel from %s: %+v %v %v", phase, st, canceled, err)
		}
		if n := len(upgradeMsgs(t, b, "general")); n != general+1 {
			t.Fatalf("cancel from %s: general %d to %d", phase, general, n)
		}
		dms := upgradeMsgs(t, b, "dm/repo")
		if len(dms) != repoDMs+1 {
			t.Fatalf("cancel from %s: dm/repo %d to %d", phase, repoDMs, len(dms))
		}
		if c := dms[len(dms)-1]; c.Subject != cancelSubject || c.Content != cancelContent || !reflect.DeepEqual(c.Tags, []string{"maintenance", "upgrade"}) {
			t.Fatalf("cancel DM %+v", c)
		}
		cancelIDs = append(cancelIDs, st.ID)
		gdms := upgradeMsgs(t, b, "dm/gone")
		if len(gdms) != goneDMs+1 || gdms[len(gdms)-1].Subject != cancelSubject {
			t.Fatalf("cancel from %s: a participant with no live row did not get the cancel DM: %+v", phase, gdms)
		}
		if _, err := gone.Register("gone", "", "repo", true); err != nil {
			t.Fatal(err)
		}
	}
}

func TestFinalReturnsToNone(t *testing.T) {
	b := newTestBus(t)
	first := agentOn(t, b.cfg, "first", "k1")
	agentOn(t, b.cfg, "second", "k2")
	if _, _, err := b.StartDrain("1"); err != nil {
		t.Fatal(err)
	}
	st, err := b.ForceDrain()
	if err != nil || st.Phase != DrainFinal {
		t.Fatalf("%+v %v", st, err)
	}
	if p := participant(t, st, "first"); p.State(st.Phase) != "stopping" {
		t.Fatalf("state %s", p.State(st.Phase))
	}
	// The first participant restarts: its process ends, a new one registers
	// later.
	if err := first.EndSessions(); err != nil {
		t.Fatal(err)
	}
	later := time.UnixMilli(st.FinalAt + 5000)
	re := otherBus(t, b.cfg)
	re.Now = func() time.Time { return later }
	if _, err := re.RegisterSession(RegisterOptions{Name: "first", Context: "repo", Resume: true, SessionKey: "k1"}); err != nil {
		t.Fatal(err)
	}
	// The second's row keeps its heartbeat current.
	if _, err := b.db.Exec("UPDATE sessions SET heartbeat=? WHERE sender='second'", later.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	re.Now = func() time.Time { return later }
	got, err := re.DrainStatus()
	if err != nil {
		t.Fatal(err)
	}
	if got.Phase != DrainFinal {
		t.Fatalf("phase %s while an old row lives", got.Phase)
	}
	if p := participant(t, got, "first"); p.State(got.Phase) != "restarted" || p.Old {
		t.Fatalf("first %+v state %s", p, p.State(got.Phase))
	}
	if _, err := b.db.Exec("DELETE FROM sessions WHERE sender='second'"); err != nil {
		t.Fatal(err)
	}
	got, err = re.DrainStatus()
	if err != nil {
		t.Fatal(err)
	}
	if got.Phase != DrainNone || got.EndedAt == 0 || got.FinalAt != st.FinalAt {
		t.Fatalf("status %+v", got)
	}
	if p := participant(t, got, "second"); p.State(got.Phase) != "exited" {
		t.Fatalf("second state %s", p.State(got.Phase))
	}
}

func TestDrainWithNoAgents(t *testing.T) {
	b := newTestBus(t)
	tui := agentCtxOn(t, b.cfg, "eric", "", TUIContext)
	st, started, err := tui.StartDrain("1")
	if err != nil || !started {
		t.Fatal(started, err)
	}
	if st.Phase != DrainNone || st.FinalAt == 0 || st.EndedAt == 0 {
		t.Fatalf("status %+v", st)
	}
	if !drainedOf(t, tui) {
		t.Fatal("the TUI's process is not drained")
	}
	newer := otherBus(t, b.cfg)
	newer.openedAt = st.FinalAt + 1
	if drainedOf(t, newer) {
		t.Fatal("a process opened after final_at is drained")
	}
}

func TestDrainedPredicate(t *testing.T) {
	b := newTestBus(t)
	agentOn(t, b.cfg, "repo", "")
	if drainedOf(t, b) {
		t.Fatal("drained with no drain")
	}
	if _, _, err := b.StartDrain("1"); err != nil {
		t.Fatal(err)
	}
	if drainedOf(t, b) {
		t.Fatal("drained while draining")
	}
	st, err := b.ForceDrain()
	if err != nil {
		t.Fatal(err)
	}
	b.openedAt = st.FinalAt - 1
	if !drainedOf(t, b) {
		t.Fatal("not drained after final")
	}
	if _, _, err := b.CancelDrain(); err != nil {
		t.Fatal(err)
	}
	if drainedOf(t, b) {
		t.Fatal("drained after cancel")
	}
	if _, _, err := b.StartDrain("2"); err != nil {
		t.Fatal(err)
	}
	if drainedOf(t, b) {
		t.Fatal("drained after the next start")
	}
}

func TestUpgradeMessageTexts(t *testing.T) {
	d, l, w := finalDMContent("darwin"), finalDMContent("linux"), finalDMContent("windows")
	if d != l {
		t.Fatal("darwin and linux differ")
	}
	for _, s := range []string{"/mcp", "--resume", "register again"} {
		if !strings.Contains(d, s) {
			t.Errorf("unix final DM lacks %q", s)
		}
	}
	if !strings.Contains(w, "install the new version") {
		t.Error("windows final DM lacks the install text")
	}
	const stale = "you have restarted since this was sent: ignore it"
	for _, s := range []string{d, l, w} {
		if !strings.Contains(s, stale) {
			t.Errorf("final DM lacks %q", stale)
		}
	}
	dm := drainDMContent(30)
	if strings.Contains(dm, stale) || strings.Contains(dm, "ignore it") {
		t.Error("the drain DM must not tell the reader to ignore it")
	}
	for _, s := range []string{"reply_to", "dm/agentbus-upgrade", "subagents", "except receive", "30 minutes"} {
		if !strings.Contains(dm, s) {
			t.Errorf("drain DM lacks %q", s)
		}
	}
	if strings.Count(d, "Do not start agentbus wait again") != 1 || strings.Count(w, "Do not start agentbus wait again") != 1 {
		t.Error("the shared tail is not in each final DM exactly once")
	}
}

func TestCoordinatorNameReserved(t *testing.T) {
	b := newTestBus(t)
	for _, o := range []RegisterOptions{
		{Name: CoordinatorName, Context: "c"},
		{Name: "x", Parent: CoordinatorName, Context: "c"},
		{Name: "x", Parent: CoordinatorName + "/x", Context: "c"},
		{Name: LeaseSenderName, Context: "c"},
		{Name: "x", Parent: LeaseSenderName, Context: "c"},
		{Name: "Agentbus-Lease", Context: "c"},
		{Name: " agentbus-lease ", Context: "c"},
		{Name: "agentbus\u200b-lease", Context: "c"},  // zero-width space
		{Name: "agentbus\u2011lease", Context: "c"},   // non-breaking hyphen
		{Name: "agentbus\u2212upgrade", Context: "c"}, // minus sign
		{Name: "x", Parent: "agentbus\u200d-upgrade", Context: "c"},
		{Name: "x", Parent: "agentbus\u2010lease/x", Context: "c"},
		// Symbol look-alikes from Unicode confusables (#115).
		{Name: "agentbus-\u2223ease", Context: "c"}, // divides
		{Name: "agentbus-\u2502ease", Context: "c"}, // box drawings light vertical
		{Name: "agentbus-\u05C0ease", Context: "c"}, // Hebrew paseq
		{Name: "agentbus-l\u212Ease", Context: "c"}, // estimated symbol
		// Separator look-alikes stay separators, not an extra l (#115).
		{Name: "agentbus-lease\u2502", Context: "c"},
		{Name: "\u2502agentbus-lease", Context: "c"},
		{Name: "agentbus\u2502lease", Context: "c"},
		{Name: "agentbus\u0964lease", Context: "c"},
		{Name: "agentbus\uFFE8upgrade", Context: "c"},
		{Name: "agentbus\u2502\u2223ease", Context: "c"}, // one separator, one l
	} {
		_, err := b.RegisterSession(o)
		if err == nil || !strings.Contains(err.Error(), "reserved") {
			t.Errorf("%+v: %v", o, err)
		}
	}
	for _, base := range []string{LeaseSenderName, CoordinatorName} {
		for _, f := range []string{"agentbus\u034F-%s", "agentbus-%s\u180B", "agentbus\u3164-%s", "agentbus-%s\u115F",
			"agentbus-%s\u17B4", "agentbus-%s\U000E0002", "\u0430gentbus-%s", "agentbus\u02D7%s"} {
			n := strings.Replace(f, "%s", strings.TrimPrefix(base, "agentbus-"), 1)
			for _, o := range []RegisterOptions{{Name: n, Context: "c"}, {Name: "x", Parent: n + "/y", Context: "c"}} {
				if _, err := b.RegisterSession(o); err == nil || !strings.Contains(err.Error(), "reserved") {
					t.Errorf("%+v: %v", o, err)
				}
			}
		}
	}
	for _, n := range []string{"agentbus-Iease", "agentbus-1ease"} {
		if _, err := b.Register(n, "", "c", true); err == nil {
			t.Errorf("%q registered", n)
		}
	}
	// An all-non-ASCII name has no ASCII anchor, whatever its length.
	for _, ok := range []string{"agentbus-upgrade2", "agentbus2-lease", "agentbus", "agentbus-dev", "lease", "Александрович", "Константинова"} {
		if _, err := b.Register(ok, "", "c", true); err != nil {
			t.Fatalf("%q is not reserved: %v", ok, err)
		}
	}
}

func TestStatusReportCarriesDrain(t *testing.T) {
	b := newTestBus(t)
	agentOn(t, b.cfg, "repo", "")
	st, err := b.StatusReport()
	if err != nil || st.Upgrade.Phase != DrainNone {
		t.Fatalf("%v %+v", err, st.Upgrade)
	}
	if _, _, err := b.StartDrain("1"); err != nil {
		t.Fatal(err)
	}
	if st, _ = b.StatusReport(); st.Upgrade.Phase != DrainDraining {
		t.Fatalf("phase %s", st.Upgrade.Phase)
	}
	if _, err := b.ForceDrain(); err != nil {
		t.Fatal(err)
	}
	if st, _ = b.StatusReport(); st.Upgrade.Phase != DrainFinal {
		t.Fatalf("phase %s", st.Upgrade.Phase)
	}
}

func TestParticipantState(t *testing.T) {
	for _, c := range []struct {
		p     DrainParticipant
		phase DrainPhase
		want  string
	}{
		{DrainParticipant{Ready: true, Live: true}, DrainDraining, "ready"},
		{DrainParticipant{Ready: true}, DrainDraining, "ready"},
		{DrainParticipant{}, DrainDraining, "gone"},
		{DrainParticipant{Live: true}, DrainDraining, "pending"},
		{DrainParticipant{Live: true, Old: true}, DrainFinal, "stopping"},
		{DrainParticipant{Live: true}, DrainFinal, "restarted"},
		{DrainParticipant{}, DrainNone, "exited"},
	} {
		if got := c.p.State(c.phase); got != c.want {
			t.Errorf("%+v in %s: %s, want %s", c.p, c.phase, got, c.want)
		}
	}
}

func TestStartDrainCompletesLeftoverFinal(t *testing.T) {
	b := newTestBus(t)
	repo := agentOn(t, b.cfg, "repo", "")
	second := otherBus(t, b.cfg) // opened before ForceDrain: an Open on a due drain advances it
	if _, _, err := b.StartDrain("1"); err != nil {
		t.Fatal(err)
	}
	if st, err := b.ForceDrain(); err != nil || st.Phase != DrainFinal {
		t.Fatalf("%+v %v", st, err)
	}
	if err := repo.EndSessions(); err != nil {
		t.Fatal(err)
	}
	st, started, err := second.StartDrain("2")
	if err != nil || !started || st.ID != 2 || st.StartedBuild != "2" {
		t.Fatalf("started=%v err=%v %+v", started, err, st)
	}
}

// Fails without the final_at/ended_at resets in the start upsert.
func TestStartResetsFinalAndEnded(t *testing.T) {
	b := newTestBus(t)
	tui := agentCtxOn(t, b.cfg, "eric", "", TUIContext)
	first, _, err := tui.StartDrain("1")
	if err != nil || first.FinalAt == 0 || first.EndedAt == 0 || !drainedOf(t, tui) {
		t.Fatalf("%+v %v", first, err)
	}
	agentOn(t, b.cfg, "repo", "")
	st, started, err := b.StartDrain("2")
	if err != nil || !started {
		t.Fatal(started, err)
	}
	if st.ID != 2 || st.FinalAt != 0 || st.EndedAt != 0 || st.Phase != DrainDraining {
		t.Fatalf("second drain %+v", st)
	}
	if drainedOf(t, tui) {
		t.Fatal("the old Bus is still drained during the next drain")
	}
}

// Fails without the drain_id guards on flipFinal and endFinal.
func TestStaleDrainIDTransitionsAreNoOps(t *testing.T) {
	b := newTestBus(t)
	agentOn(t, b.cfg, "repo", "")
	first, _, err := b.StartDrain("1")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := b.CancelDrain(); err != nil {
		t.Fatal(err)
	}
	second, _, err := b.StartDrain("2")
	if err != nil || second.ID == first.ID {
		t.Fatalf("%+v %v", second, err)
	}
	if err := b.flipFinal(first.ID); err != nil {
		t.Fatal(err)
	}
	if err := b.endFinal(first.ID); err != nil {
		t.Fatal(err)
	}
	st, err := b.readDrainStatus()
	if err != nil || st.Phase != DrainDraining || st.ID != second.ID || st.FinalAt != 0 {
		t.Fatalf("stale ID changed the new drain: %+v %v", st, err)
	}
	// And the same from final: a stale endFinal leaves the new final alone.
	if _, err := b.ForceDrain(); err != nil {
		t.Fatal(err)
	}
	if err := b.endFinal(first.ID); err != nil {
		t.Fatal(err)
	}
	if st, _ = b.readDrainStatus(); st.Phase != DrainFinal || st.EndedAt != 0 {
		t.Fatalf("stale endFinal: %+v", st)
	}
}

func TestUnknownPhaseRejected(t *testing.T) {
	for _, s := range []string{"", "Final", "paused", "drain"} {
		if _, err := parseDrainPhase(s); err == nil {
			t.Errorf("parseDrainPhase(%q) accepted", s)
		}
	}
	for _, s := range []string{"none", "draining", "final"} {
		if p, err := parseDrainPhase(s); err != nil || string(p) != s {
			t.Errorf("parseDrainPhase(%q) = %q, %v", s, p, err)
		}
	}
}

func TestOpenSetsOpenedAtNearNow(t *testing.T) {
	before := time.Now().UnixMilli()
	b := newTestBus(t)
	after := time.Now().UnixMilli()
	if got := b.OpenedAt(); got < before || got > after {
		t.Fatalf("OpenedAt %d not in [%d, %d]", got, before, after)
	}
}

func TestDrainedBoundary(t *testing.T) {
	b := newTestBus(t)
	if _, _, err := b.StartDrain("1"); err != nil { // no agents: final at once
		t.Fatal(err)
	}
	st, err := b.readDrainStatus()
	if err != nil || st.FinalAt == 0 {
		t.Fatalf("%+v %v", st, err)
	}
	b.openedAt = st.FinalAt
	if !drainedOf(t, b) {
		t.Fatal("OpenedAt == FinalAt must count as drained")
	}
	b.openedAt = st.FinalAt + 1
	if drainedOf(t, b) {
		t.Fatal("OpenedAt == FinalAt+1 must not count as drained")
	}
}

// gateWorld is a bus in a drain: repo (keyless) and kp (key K1) are
// participants that stay put, api (key K2) never replies so the drain stays
// open, and eric is the TUI.
type gateWorld struct {
	b, repo, kp, api, tui *Bus
}

func newGateWorld(t *testing.T, phase DrainPhase) gateWorld {
	t.Helper()
	b := newTestBus(t)
	w := gateWorld{b: b,
		repo: agentOn(t, b.cfg, "repo", ""),
		kp:   agentOn(t, b.cfg, "kp", "K1"),
		api:  agentOn(t, b.cfg, "api", "K2"),
		tui:  agentCtxOn(t, b.cfg, "eric", "", TUIContext),
	}
	if _, _, err := b.StartDrain("1"); err != nil {
		t.Fatal(err)
	}
	if phase == DrainFinal {
		if _, err := b.ForceDrain(); err != nil {
			t.Fatal(err)
		}
	}
	return w
}

func wantUpgradeRefusal(t *testing.T, err error, phase DrainPhase) {
	t.Helper()
	var e *Error
	if !errors.As(err, &e) || e.Code != "upgrade_in_progress" || !e.Retryable || !strings.Contains(e.Message, "(phase "+string(phase)+")") {
		t.Fatalf("want upgrade_in_progress naming %s, got %v", phase, err)
	}
}

func TestRegisterGateDuringDrain(t *testing.T) {
	for _, phase := range []DrainPhase{DrainDraining, DrainFinal} {
		t.Run(string(phase), func(t *testing.T) {
			allowed := map[string]func(t *testing.T, w gateWorld) error{
				"tui": func(t *testing.T, w gateWorld) error {
					_, err := otherBus(t, w.b.cfg).RegisterSession(RegisterOptions{Name: "eric2", Context: TUIContext, Resume: true})
					return err
				},
				"subagent of a participant": func(t *testing.T, w gateWorld) error {
					_, err := w.repo.RegisterSession(RegisterOptions{Name: "impl", Parent: "repo", Context: "repo", Resume: true})
					return err
				},
				"keyed, live row holds the key": func(t *testing.T, w gateWorld) error {
					_, err := otherBus(t, w.b.cfg).RegisterSession(RegisterOptions{Name: "kp", Context: "repo", Resume: true, SessionKey: "K1"})
					return err
				},
				"keyed, binding names the participant": func(t *testing.T, w gateWorld) error {
					if err := w.kp.EndSessions(); err != nil {
						t.Fatal(err)
					}
					_, err := otherBus(t, w.b.cfg).RegisterSession(RegisterOptions{Name: "kp", Context: "repo", Resume: true, SessionKey: "K1"})
					return err
				},
				"keyed, clear on this process's participant row": func(t *testing.T, w gateWorld) error {
					_, err := w.kp.RegisterSession(RegisterOptions{Name: "kp", Context: "repo", Resume: true, SessionKey: "K9", Clear: true})
					return err
				},
				"keyed, clear on new key": func(t *testing.T, w gateWorld) error {
					_, err := w.kp.RegisterSession(RegisterOptions{Name: "kp", Context: "repo", Resume: true, SessionKey: "K9", ClearOnNewKey: true})
					return err
				},
				"keyless, this process owns the participant row": func(t *testing.T, w gateWorld) error {
					_, err := w.repo.RegisterSession(RegisterOptions{Name: "repo", Context: "repo", Resume: true})
					return err
				},
			}
			for name, f := range allowed {
				t.Run("allow "+name, func(t *testing.T) {
					if err := f(t, newGateWorld(t, phase)); err != nil {
						t.Fatal(err)
					}
				})
			}
			refused := map[string]func(t *testing.T, w gateWorld) error{
				"a new keyless name": func(t *testing.T, w gateWorld) error {
					_, err := otherBus(t, w.b.cfg).RegisterSession(RegisterOptions{Name: "stranger", Context: "repo", Resume: true})
					return err
				},
				"a keyless name another process holds": func(t *testing.T, w gateWorld) error {
					_, err := otherBus(t, w.b.cfg).RegisterSession(RegisterOptions{Name: "repo", Context: "repo", Resume: true})
					return err
				},
				"a subagent of a non-participant": func(t *testing.T, w gateWorld) error {
					_, err := otherBus(t, w.b.cfg).RegisterSession(RegisterOptions{Name: "impl", Parent: "ghost", Context: "repo", Resume: true})
					return err
				},
				"a participant renaming itself (keyless)": func(t *testing.T, w gateWorld) error {
					_, err := w.repo.RegisterSession(RegisterOptions{Name: "repo2", Context: "repo", Resume: true, Rename: true})
					return err
				},
				"a participant renaming itself (keyed)": func(t *testing.T, w gateWorld) error {
					_, err := w.kp.RegisterSession(RegisterOptions{Name: "kp2", Context: "repo", Resume: true, SessionKey: "K1", Rename: true})
					return err
				},
				"a participant renaming itself (clear)": func(t *testing.T, w gateWorld) error {
					_, err := w.kp.RegisterSession(RegisterOptions{Name: "kp2", Context: "repo", Resume: true, SessionKey: "K9", Clear: true, Rename: true})
					return err
				},
				"a bound key under another name": func(t *testing.T, w gateWorld) error {
					if err := w.kp.EndSessions(); err != nil {
						t.Fatal(err)
					}
					_, err := otherBus(t, w.b.cfg).RegisterSession(RegisterOptions{Name: "kp2", Context: "repo", Resume: true, SessionKey: "K1"})
					return err
				},
				"clear from a process that owns no participant row": func(t *testing.T, w gateWorld) error {
					o := otherBus(t, w.b.cfg)
					if _, err := o.RegisterSession(RegisterOptions{Name: "t", Context: TUIContext, Resume: true}); err != nil {
						t.Fatal(err)
					}
					_, err := o.RegisterSession(RegisterOptions{Name: "kp", Context: "repo", Resume: true, SessionKey: "K9", Clear: true})
					return err
				},
			}
			for name, f := range refused {
				t.Run("refuse "+name, func(t *testing.T) {
					wantUpgradeRefusal(t, f(t, newGateWorld(t, phase)), phase)
				})
			}
			t.Run("refuse a new keyed name with an unknown key", func(t *testing.T) {
				w := newGateWorld(t, phase)
				o := otherBus(t, w.b.cfg)
				h := putHandoff(t, o, "K7")
				_, err := o.RegisterSession(RegisterOptions{Name: "repo3", Context: "repo", Resume: true, SessionKey: "K7", ConsumeHandoff: h.CreatedAt})
				wantUpgradeRefusal(t, err, phase)
				if n := handoffCount(t, o, "K7"); n != 1 {
					t.Fatalf("%d handoffs left, want 1", n)
				}
				if n := countRows(t, o, "SELECT count(*) FROM sessions WHERE sender='repo3' OR session_key='K7'"); n != 0 {
					t.Fatalf("%d session rows written", n)
				}
				if n := countRows(t, o, "SELECT count(*) FROM session_bindings WHERE session_key='K7'"); n != 0 {
					t.Fatalf("%d bindings written", n)
				}
			})
		})
	}
}

func TestRegisterInFinalIsANewSession(t *testing.T) {
	b := newTestBus(t)
	old := agentOn(t, b.cfg, "kp", "K1")
	agentOn(t, b.cfg, "api", "K2") // an old row keeps final open
	if _, _, err := b.StartDrain("1"); err != nil {
		t.Fatal(err)
	}
	st, err := b.ForceDrain()
	if err != nil || st.Phase != DrainFinal {
		t.Fatalf("%+v %v", st, err)
	}
	if err := old.EndSessions(); err != nil {
		t.Fatal(err)
	}
	later := time.UnixMilli(st.FinalAt + 5000)
	re := otherBus(t, b.cfg)
	re.Now = func() time.Time { return later }
	re.openedAt = st.FinalAt + 1
	if reg, err := re.RegisterSession(RegisterOptions{Name: "kp", Context: "repo", Resume: true, SessionKey: "K1"}); err != nil || reg.Sender != "kp" {
		t.Fatalf("%+v %v", reg, err)
	}
	if drainedOf(t, re) {
		t.Fatal("the new process counts as drained")
	}
	old.openedAt = st.FinalAt - 10
	if !drainedOf(t, old) {
		t.Fatal("the old process is not drained")
	}
	if _, err := b.db.Exec("DELETE FROM sessions WHERE sender='api'"); err != nil {
		t.Fatal(err)
	}
	got, err := re.DrainStatus()
	if err != nil || got.Phase != DrainNone {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestRegisterAdvancesAStaleDrain(t *testing.T) {
	b := newTestBus(t)
	repo := agentOn(t, b.cfg, "repo", "")
	st, _, err := b.StartDrain("1")
	if err != nil {
		t.Fatal(err)
	}
	re := otherBus(t, b.cfg) // opened before the drain is due: an Open on a due drain advances it
	if err := repo.EndSessions(); err != nil {
		t.Fatal(err)
	}
	// Nothing polls; the deadline passes.
	re.Now = func() time.Time { return time.UnixMilli(st.DeadlineAt + 1000) }
	if _, err := re.RegisterSession(RegisterOptions{Name: "unrelated", Context: "repo", Resume: true}); err != nil {
		t.Fatal(err)
	}
	if got, err := re.DrainStatus(); err != nil || got.Phase != DrainNone {
		t.Fatalf("%+v %v", got, err)
	}
}

// A binding that names a participant whose name a keyed row now holds must
// not let registerKeyed walk to a free name (kp2) during a drain.
func TestRegisterGateBindingOnlyNameTaken(t *testing.T) {
	for _, phase := range []DrainPhase{DrainDraining, DrainFinal} {
		t.Run(string(phase), func(t *testing.T) {
			w := newGateWorld(t, phase)
			if _, err := w.kp.RegisterSession(RegisterOptions{Name: "kp", Context: "repo", Resume: true, SessionKey: "K9", Clear: true}); err != nil {
				t.Fatal(err)
			}
			reg, err := w.kp.RegisterSession(RegisterOptions{Name: "kp", Context: "repo", Resume: true, SessionKey: "K1"})
			if err == nil {
				t.Fatalf("registered as %q, minting a non-participant", reg.Sender)
			}
			wantUpgradeRefusal(t, err, phase)
			if n := countRows(t, w.b, "SELECT count(*) FROM sessions WHERE sender='kp2'"); n != 0 {
				t.Fatal("kp2 exists")
			}
		})
	}
}

func TestRegisterGateClearOverNonParticipantKey(t *testing.T) {
	b := newTestBus(t)
	repo := agentOn(t, b.cfg, "repo", "")
	agentOn(t, b.cfg, "api", "K2")
	agentOn(t, b.cfg, "ghost", "KG")
	if _, _, err := b.StartDrain("1"); err != nil {
		t.Fatal(err)
	}
	// ghost is live but outside the participant set.
	if _, err := b.db.Exec("DELETE FROM upgrade_participants WHERE sender='ghost'"); err != nil {
		t.Fatal(err)
	}
	_, err := repo.RegisterSession(RegisterOptions{Name: "repo", Context: "repo", Resume: true, SessionKey: "KG", Clear: true})
	wantUpgradeRefusal(t, err, DrainDraining)
}

func TestDrainExit(t *testing.T) {
	b := newTestBus(t)
	repo := agentOn(t, b.cfg, "repo", "")
	api := agentOn(t, b.cfg, "api", "")
	sub := otherBus(t, b.cfg)
	if _, err := sub.Register("impl", "repo", "repo", true); err != nil {
		t.Fatal(err)
	}
	if d, dl, _, err := repo.DrainExit(); err != nil || d || dl {
		t.Fatalf("no drain: drained=%v delivered=%v err=%v", d, dl, err)
	}
	if _, _, err := b.StartDrain("1"); err != nil {
		t.Fatal(err)
	}
	if d, dl, _, err := repo.DrainExit(); err != nil || d || dl {
		t.Fatalf("draining: drained=%v delivered=%v err=%v", d, dl, err)
	}
	st, err := b.ForceDrain()
	if err != nil {
		t.Fatal(err)
	}
	d, dl, left, err := repo.DrainExit()
	if err != nil || !d || dl {
		t.Fatalf("final, not handed out: drained=%v delivered=%v err=%v", d, dl, err)
	}
	if left > FinalExitGrace || left < FinalExitGrace-10*time.Second {
		t.Fatalf("graceLeft %v", left)
	}
	// Receive hands out the drain DM and the final DM in one batch, not acked.
	res, err := repo.Receive("repo", ReceiveInput{})
	if err != nil {
		t.Fatal(err)
	}
	var sawFinal bool
	for _, m := range res.Messages {
		sawFinal = sawFinal || m.Subject == finalDMSubject
	}
	if !sawFinal {
		t.Fatalf("batch lacks the final DM: %+v", res.Messages)
	}
	if d, dl, _, err := repo.DrainExit(); err != nil || !d || !dl {
		t.Fatalf("after receive: drained=%v delivered=%v err=%v", d, dl, err)
	}
	// api has not received: its own process is not delivered.
	if d, dl, _, err := api.DrainExit(); err != nil || !d || dl {
		t.Fatalf("api: drained=%v delivered=%v err=%v", d, dl, err)
	}
	// A process that owns only a subagent row never reports delivered.
	if d, dl, _, err := sub.DrainExit(); err != nil || !d || dl {
		t.Fatalf("subagent only: drained=%v delivered=%v err=%v", d, dl, err)
	}
	// A process opened after final_at is not drained.
	time.Sleep(5 * time.Millisecond)
	later := otherBus(t, b.cfg)
	if d, _, _, err := later.DrainExit(); err != nil || d {
		t.Fatalf("new process: drained=%v err=%v", d, err)
	}
	// Grace runs out 60 s after final_at.
	api.Now = func() time.Time { return time.UnixMilli(st.FinalAt).Add(FinalExitGrace + time.Second) }
	if _, _, left, err := api.DrainExit(); err != nil || left > 0 {
		t.Fatalf("graceLeft %v err=%v", left, err)
	}
}

// With no coordinator, TUI or hook running, only an MCP server's DrainExit
// moves an overdue drain to final.
func TestDrainExitAdvancesAfterDeadline(t *testing.T) {
	b := newTestBus(t)
	repo := agentOn(t, b.cfg, "repo", "")
	st, _, err := b.StartDrain("1")
	if err != nil {
		t.Fatal(err)
	}
	late := time.UnixMilli(st.DeadlineAt + 1)
	if _, err := b.db.Exec("UPDATE sessions SET heartbeat=?", late.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	repo.Now = func() time.Time { return late }
	d, dl, left, err := repo.DrainExit()
	if err != nil || !d || dl || left <= 0 {
		t.Fatalf("drained=%v delivered=%v left=%v err=%v", d, dl, left, err)
	}
	var phase string
	if err := b.db.QueryRow("SELECT phase FROM upgrade_drain WHERE id=1").Scan(&phase); err != nil || phase != string(DrainFinal) {
		t.Fatalf("phase %q err=%v", phase, err)
	}
	var n int
	if err := b.db.QueryRow("SELECT count(*) FROM messages WHERE channel='dm/repo' AND subject=?", finalDMSubject).Scan(&n); err != nil || n != 1 {
		t.Fatalf("final DMs %d err=%v", n, err)
	}
	if _, err := repo.Receive("repo", ReceiveInput{}); err != nil {
		t.Fatal(err)
	}
	if d, dl, _, err := repo.DrainExit(); err != nil || !d || !dl {
		t.Fatalf("after receive: drained=%v delivered=%v err=%v", d, dl, err)
	}
}

// waitResult is what a goroutine's Wait returned.
type waitResult struct {
	msgs []Message
	err  error
}

func guardedWait(ctx context.Context, b *Bus, as string, timeout time.Duration) <-chan waitResult {
	ch := make(chan waitResult, 1)
	go func() {
		msgs, err := b.Wait(ctx, as, nil, false, nil, timeout)
		ch <- waitResult{msgs, err}
	}()
	return ch
}

func fastPoll(t *testing.T) {
	t.Helper()
	old := WaitPollInterval
	WaitPollInterval = 5 * time.Millisecond
	t.Cleanup(func() { WaitPollInterval = old })
}

func TestWaitInFinalDeliversThenStops(t *testing.T) {
	fastPoll(t)
	b := newTestBus(t)
	repo := agentOn(t, b.cfg, "repo", "K1")
	api := agentOn(t, b.cfg, "api", "K2") // an old row keeps final open
	repo.GuardUpgrade()
	api.GuardUpgrade()
	if _, _, err := b.StartDrain("1"); err != nil {
		t.Fatal(err)
	}
	first, err := repo.Receive("repo", ReceiveInput{}) // hands out the drain DM
	if err != nil {
		t.Fatal(err)
	}
	sendTo(t, repo, "repo", DMChannel(CoordinatorName), "ready", nil)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	ch := guardedWait(ctx, repo, "repo", 0)
	select {
	case r := <-ch:
		t.Fatalf("wait ended while draining: %+v", r)
	case <-time.After(50 * time.Millisecond):
	}
	st, err := b.ForceDrain()
	if err != nil || st.Phase != DrainFinal {
		t.Fatalf("%+v %v", st, err)
	}
	r := <-ch
	if r.err != nil || len(r.msgs) != 1 || r.msgs[0].Subject != finalDMSubject {
		t.Fatalf("want the final DM, got %+v", r)
	}
	if res, err := repo.Receive("repo", ReceiveInput{Ack: first.Batch}); err != nil || len(res.Messages) != 1 {
		t.Fatalf("%+v %v", res, err)
	}
	start := time.Now()
	if m, err := repo.Wait(ctx, "repo", nil, false, nil, 0); !errors.Is(err, ErrUpgradeInProgress) {
		t.Fatalf("err %v %+v", err, m)
	}
	if d := time.Since(start); d > 10*WaitPollInterval+time.Second {
		t.Fatalf("took %v", d)
	}
	if _, _, err := repo.WaitAbove(ctx, "repo", nil, false, nil, 0); !errors.Is(err, ErrUpgradeInProgress) {
		t.Fatalf("WaitAbove err %v", err)
	}
	// The stop hook's one-shot form never returns it.
	b2 := otherBus(t, b.cfg)
	if msgs, err := b2.Wait(ctx, "repo", nil, false, nil, 30*time.Millisecond); err != nil || len(msgs) != 0 {
		t.Fatalf("unguarded: %v %v", msgs, err)
	}
	// repo registers again from a new process: its wait blocks, then wakes.
	time.Sleep(3 * time.Millisecond)
	re := otherBus(t, b.cfg)
	re.openedAt = st.FinalAt + 1
	if _, err := b.db.Exec("UPDATE sessions SET heartbeat=? WHERE sender='api'", st.FinalAt+5000); err != nil {
		t.Fatal(err)
	}
	later := time.UnixMilli(st.FinalAt + 5000)
	re.Now = func() time.Time { return later }
	if _, err := re.RegisterSession(RegisterOptions{Name: "repo", Context: "repo", Resume: true, SessionKey: "K1"}); err != nil {
		t.Fatal(err)
	}
	re.GuardUpgrade()
	ch = guardedWait(ctx, re, "repo", 0)
	select {
	case r := <-ch:
		t.Fatalf("a restarted agent's wait ended: %+v", r)
	case <-time.After(50 * time.Millisecond):
	}
	sendTo(t, api, "api", DMChannel("repo"), "hello", nil)
	if r := <-ch; r.err != nil || len(r.msgs) != 1 {
		t.Fatalf("restarted wait: %+v", r)
	}
	// Phase back to none: api never registered again and still stops, once it
	// has been handed its own drain and final DMs.
	got1, err := api.Receive("api", ReceiveInput{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.db.Exec("DELETE FROM sessions WHERE sender='api'"); err != nil {
		t.Fatal(err)
	}
	if got, err := re.DrainStatus(); err != nil || got.Phase != DrainNone {
		t.Fatalf("%+v %v", got, err)
	}
	// The finish DM is delivered first, like any other message.
	if m, err := api.Receive("api", ReceiveInput{Ack: got1.Batch}); err != nil || len(m.Messages) != 1 || m.Messages[0].Subject != finishedSubject {
		t.Fatalf("api finish DM: %v %v", m, err)
	}
	if _, err := api.Wait(ctx, "api", nil, false, nil, time.Second); !errors.Is(err, ErrUpgradeInProgress) {
		t.Fatalf("api after none: %v", err)
	}
}

func TestWaitAfterCancelDoesNotStop(t *testing.T) {
	fastPoll(t)
	b := newTestBus(t)
	repo := agentOn(t, b.cfg, "repo", "K1")
	repo.GuardUpgrade()
	if _, _, err := b.StartDrain("1"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.ForceDrain(); err != nil {
		t.Fatal(err)
	}
	if _, canceled, err := b.CancelDrain(); err != nil || !canceled {
		t.Fatalf("%v %v", canceled, err)
	}
	if _, err := repo.Receive("repo", ReceiveInput{}); err != nil { // the drain, final and cancel DMs
		t.Fatal(err)
	}
	if msgs, err := repo.Wait(context.Background(), "repo", nil, false, nil, 40*time.Millisecond); err != nil || len(msgs) != 0 {
		t.Fatalf("after cancel: %v %v", msgs, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	if _, _, err := repo.WaitAbove(ctx, "repo", nil, false, nil, 1<<40); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("WaitAbove after cancel: %v", err)
	}
}

func TestDrainSilencesStop(t *testing.T) {
	b := newTestBus(t)
	repo := agentOn(t, b.cfg, "repo", "K1")
	api := agentOn(t, b.cfg, "api", "K2")
	if repo.DrainSilencesStop("repo") {
		t.Fatal("silenced with no drain")
	}
	if _, _, err := b.StartDrain("1"); err != nil {
		t.Fatal(err)
	}
	if repo.DrainSilencesStop("repo") {
		t.Fatal("silenced before ready")
	}
	sendTo(t, repo, "repo", DMChannel(CoordinatorName), "ready", nil)
	if !repo.DrainSilencesStop("repo") || !repo.DrainSilencesStop("repo/impl") {
		t.Fatal("not silenced after ready")
	}
	if api.DrainSilencesStop("api") {
		t.Fatal("api has not replied")
	}
	if repo.DrainSilencesStop("stranger") {
		t.Fatal("a non-participant is silenced while draining")
	}
	st, err := b.ForceDrain()
	if err != nil {
		t.Fatal(err)
	}
	if !api.DrainSilencesStop("api") || !api.DrainSilencesStop("stranger") {
		t.Fatal("not silenced in final")
	}
	// Back to none with a new row: only an old row stays silenced.
	if _, err := b.db.Exec("DELETE FROM sessions WHERE sender='api'"); err != nil {
		t.Fatal(err)
	}
	later := time.UnixMilli(st.FinalAt + 5000)
	if _, err := b.db.Exec("UPDATE sessions SET registered_at=? WHERE sender='repo'", later.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if got, err := repo.DrainStatus(); err != nil || got.Phase != DrainNone {
		t.Fatalf("%+v %v", got, err)
	}
	if repo.DrainSilencesStop("repo") {
		t.Fatal("a restarted row is silenced")
	}
	if _, err := b.db.Exec("UPDATE sessions SET registered_at=? WHERE sender='repo'", st.FinalAt-1); err != nil {
		t.Fatal(err)
	}
	if !repo.DrainSilencesStop("repo") {
		t.Fatal("an old row is not silenced")
	}
}

// A subagent's wait stops or keeps going with its top-level parent: the
// check reads the top segment of the waiting name.
func TestWaitSubagentFollowsTopSegment(t *testing.T) {
	fastPoll(t)
	b := newTestBus(t)
	api := agentOn(t, b.cfg, "api", "K1")
	repo := agentOn(t, b.cfg, "repo", "K2")
	apiSub := otherBus(t, b.cfg)
	reg, err := apiSub.Register("impl", "api", "repo", true)
	if err != nil {
		t.Fatal(err)
	}
	repoSub := otherBus(t, b.cfg)
	regRepo, err := repoSub.Register("impl", "repo", "repo", true)
	if err != nil {
		t.Fatal(err)
	}
	if reg.Sender != "api/impl" || regRepo.Sender != "repo/impl" {
		t.Fatalf("%q %q", reg.Sender, regRepo.Sender)
	}
	apiSub.GuardUpgrade()
	repoSub.GuardUpgrade()
	if _, _, err := b.StartDrain("1"); err != nil {
		t.Fatal(err)
	}
	st, err := b.ForceDrain()
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range []struct {
		bus *Bus
		as  string
	}{{apiSub, "api/impl"}, {repoSub, "repo/impl"}, {api, "api"}, {repo, "repo"}} {
		if _, err := x.bus.Receive(x.as, ReceiveInput{}); err != nil {
			t.Fatal(err)
		}
	}
	// api never comes back; repo restarts from a new process.
	if err := api.EndSessions(); err != nil {
		t.Fatal(err)
	}
	if err := repo.EndSessions(); err != nil {
		t.Fatal(err)
	}
	if _, err := b.db.Exec("DELETE FROM sessions WHERE sender IN ('api','api/impl','repo/impl')"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(3 * time.Millisecond)
	re := otherBus(t, b.cfg)
	re.openedAt = st.FinalAt + 1
	later := time.UnixMilli(st.FinalAt + 5000)
	re.Now = func() time.Time { return later }
	if _, err := re.RegisterSession(RegisterOptions{Name: "repo", Context: "repo", Resume: true, SessionKey: "K2"}); err != nil {
		t.Fatal(err)
	}
	if got, err := re.DrainStatus(); err != nil || got.Phase != DrainNone {
		t.Fatalf("%+v %v", got, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := apiSub.Wait(ctx, "api/impl", nil, false, nil, time.Second); !errors.Is(err, ErrUpgradeInProgress) {
		t.Fatalf("subagent of a parent that never came back: %v", err)
	}
	// repo registered after final_at: its subagent keeps waiting.
	if msgs, err := repoSub.Wait(ctx, "repo/impl", nil, false, nil, 60*time.Millisecond); err != nil || len(msgs) != 0 {
		t.Fatalf("subagent of a restarted parent: %v %v", msgs, err)
	}
}

// The drain flips to final exactly between a wait's empty peek and the rest of
// its pass: the wait must deliver the final DM, not report the upgrade first.
func TestWaitFlipBetweenPeekAndStopDeliversFinalDM(t *testing.T) {
	for _, name := range []string{"Wait", "WaitAbove"} {
		t.Run(name, func(t *testing.T) {
			fastPoll(t)
			b := newTestBus(t)
			repo := agentOn(t, b.cfg, "repo", "K1")
			if _, _, err := b.StartDrain("1"); err != nil {
				t.Fatal(err)
			}
			if _, err := repo.Receive("repo", ReceiveInput{}); err != nil { // the drain DM
				t.Fatal(err)
			}
			sendTo(t, repo, "repo", DMChannel(CoordinatorName), "ready", nil)
			repo.GuardUpgrade()
			flipped := false
			repo.afterPeek = func() {
				if flipped {
					return
				}
				flipped = true
				if st, err := b.ForceDrain(); err != nil || st.Phase != DrainFinal {
					t.Errorf("%+v %v", st, err)
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			var msgs []Message
			var err error
			if name == "Wait" {
				msgs, err = repo.Wait(ctx, "repo", nil, false, nil, 0)
			} else {
				msgs, _, err = repo.WaitAbove(ctx, "repo", nil, false, nil, 0)
			}
			if err != nil || len(msgs) != 1 || msgs[0].Subject != finalDMSubject {
				t.Fatalf("want the final DM, got %v %v", msgs, err)
			}
		})
	}
}

// After a completed drain, the wait of a process that opened after the flip
// (a restarted participant, whose row may since have lapsed) behaves like any
// other wait: it is not told an upgrade is in progress.
func TestWaitAfterCompletedDrainNewProcessNotStopped(t *testing.T) {
	fastPoll(t)
	b := newTestBus(t)
	repo := agentOn(t, b.cfg, "repo", "K1")
	if _, _, err := b.StartDrain("1"); err != nil {
		t.Fatal(err)
	}
	sendTo(t, repo, "repo", DMChannel(CoordinatorName), "ready", nil)
	st, err := b.ForceDrain()
	if err != nil || st.Phase != DrainFinal {
		t.Fatalf("%+v %v", st, err)
	}
	if _, err := repo.Receive("repo", ReceiveInput{}); err != nil { // the drain and final DMs
		t.Fatal(err)
	}
	if _, err := b.db.Exec("DELETE FROM sessions WHERE sender='repo'"); err != nil {
		t.Fatal(err)
	}
	if got, err := b.DrainStatus(); err != nil || got.Phase != DrainNone {
		t.Fatalf("%+v %v", got, err)
	}
	re := otherBus(t, b.cfg)
	re.openedAt = st.FinalAt + 1
	re.GuardUpgrade()
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	// The new process is not stopped: its wait delivers the finish DM (the
	// drain's only unread message) as it would any other.
	if m, err := re.Wait(ctx, "repo", nil, false, nil, 0); err != nil || len(m) != 1 || m[0].Subject != finishedSubject {
		t.Fatalf("Wait: %v %v", m, err)
	}
	if _, _, err := re.WaitAbove(ctx, "repo", nil, false, nil, 1<<40); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("WaitAbove: %v", err)
	}
}

// Completion posts one closing line on general, once, so an agent that reads
// the stale drain notice later is released.
func TestFinishPostsClosingLine(t *testing.T) {
	b := newTestBus(t)
	first := agentOn(t, b.cfg, "first", "k1")
	if _, _, err := b.StartDrain("1"); err != nil {
		t.Fatal(err)
	}
	before := len(upgradeMsgs(t, b, "general"))
	if _, err := b.ForceDrain(); err != nil {
		t.Fatal(err)
	}
	if err := first.EndSessions(); err != nil {
		t.Fatal(err)
	}
	for range 2 { // the second reader finds nothing left to do
		if st, err := otherBus(t, b.cfg).DrainStatus(); err != nil || st.Phase != DrainNone {
			t.Fatalf("%+v %v", st, err)
		}
	}
	ms := upgradeMsgs(t, b, "general")
	if len(ms) != before+1 || ms[len(ms)-1].Subject != finishedSubject || ms[len(ms)-1].Content != finishedContent {
		t.Fatalf("general after completion: %+v", ms)
	}
}

// registerSam registers "sam" on b, keyed with key or keyless when key is "".
func registerSam(t *testing.T, b *Bus, key string) {
	t.Helper()
	var err error
	if key == "" {
		_, err = b.Register("sam", "", "repo", true)
	} else {
		_, err = b.RegisterSession(RegisterOptions{Name: "sam", Context: "repo", Resume: true, SessionKey: key})
	}
	if err != nil {
		t.Fatal(err)
	}
}

// aheadDrain forces a drain whose final_at is an hour ahead of the real
// clock, as if the clock had stepped back an hour since the flip. Bus A,
// whose clock runs an hour ahead, registers sam (keyed with key, or keyless)
// before the drain and is returned with the final status.
func aheadDrain(t *testing.T, key string) (*Bus, DrainStatus) {
	t.Helper()
	a := otherBus(t, newTestBus(t).cfg)
	a.Now = func() time.Time { return time.Now().Add(time.Hour) }
	registerSam(t, a, key)
	if _, _, err := a.StartDrain("1"); err != nil {
		t.Fatal(err)
	}
	st, err := a.ForceDrain()
	if err != nil || st.Phase != DrainFinal {
		t.Fatalf("%+v %v", st, err)
	}
	return a, st
}

func TestOpenAfterFinalNotDrainedWhenFinalAtIsAhead(t *testing.T) {
	a, st := aheadDrain(t, "K1")
	b := otherBus(t, a.cfg)
	if b.OpenedAt() <= st.FinalAt {
		t.Fatalf("openedAt %d is not after final_at %d", b.OpenedAt(), st.FinalAt)
	}
	if drainedOf(t, b) {
		t.Fatal("a process opened after the flip counts as drained")
	}
	if !drainedOf(t, a) {
		t.Fatal("the process that was open at the flip is not drained")
	}
}

// TestRegisterAfterFinalIsNotOldWhenFinalAtIsAhead covers each of the four
// registered_at writes: keyed and keyless, insert and update.
func TestRegisterAfterFinalIsNotOldWhenFinalAtIsAhead(t *testing.T) {
	for _, c := range []struct {
		name string
		key  string // key A registers sam with
		do   func(t *testing.T, a, b *Bus)
	}{
		{"keyed insert", "K1", func(t *testing.T, a, b *Bus) {
			if err := a.EndSessions(); err != nil {
				t.Fatal(err)
			}
			registerSam(t, b, "K2")
		}},
		{"keyed reuse update", "K1", func(t *testing.T, a, b *Bus) { registerSam(t, b, "K1") }},
		{"keyless insert", "", func(t *testing.T, a, b *Bus) {
			if err := a.EndSessions(); err != nil {
				t.Fatal(err)
			}
			registerSam(t, b, "")
		}},
		{"keyless update", "", func(t *testing.T, a, b *Bus) {
			if err := a.EndSessions(); err != nil {
				t.Fatal(err)
			}
			registerSam(t, b, "")
			registerSam(t, b, "")
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			a, st := aheadDrain(t, c.key)
			b := otherBus(t, a.cfg)
			c.do(t, a, b)
			var at int64
			if err := b.db.QueryRow("SELECT registered_at FROM sessions WHERE sender='sam'").Scan(&at); err != nil {
				t.Fatal(err)
			}
			if at <= st.FinalAt {
				t.Fatalf("registered_at %d is not after final_at %d", at, st.FinalAt)
			}
			got, err := b.DrainStatus()
			if err != nil {
				t.Fatal(err)
			}
			seen := false
			for _, p := range got.Participants {
				if p.Sender == "sam" {
					seen = true
					if p.Old || !p.Live {
						t.Fatalf("sam: %+v", p)
					}
				}
			}
			if !seen {
				t.Fatalf("sam is not a participant: %+v", got.Participants)
			}
			if got.Phase != DrainNone {
				t.Fatalf("phase %s, want none", got.Phase)
			}
		})
	}
}

// A completed drain keeps its final_at; a process that opens and registers
// after it while the clock is behind is clamped to final_at+1. The next
// drain must treat that process and row as old.
func TestNextDrainCoversProcessClampedByThePreviousOne(t *testing.T) {
	a, st1 := aheadDrain(t, "K1")
	if err := a.EndSessions(); err != nil {
		t.Fatal(err)
	}
	if got, err := a.DrainStatus(); err != nil || got.Phase != DrainNone || got.FinalAt != st1.FinalAt {
		t.Fatalf("drain 1 did not complete with its final_at kept: %+v %v", got, err)
	}
	p := otherBus(t, a.cfg)
	registerSam(t, p, "K2")
	if _, _, err := p.StartDrain("2"); err != nil {
		t.Fatal(err)
	}
	st2, err := p.ForceDrain()
	if err != nil || st2.Phase != DrainFinal {
		t.Fatalf("%+v %v", st2, err)
	}
	if st2.FinalAt <= st1.FinalAt {
		t.Fatalf("final_at went backward: %d then %d", st1.FinalAt, st2.FinalAt)
	}
	found := false
	for _, q := range st2.Participants {
		if q.Sender == "sam" {
			found = true
			if !q.Live || !q.Old {
				t.Fatalf("sam: %+v", q)
			}
		}
	}
	if !found {
		t.Fatalf("sam is not a participant: %+v", st2.Participants)
	}
	if !drainedOf(t, p) {
		t.Fatal("the process clamped by the previous drain is not drained by the next")
	}
}

func TestRegisteredAtUnchangedWithoutDrain(t *testing.T) {
	b := newTestBus(t)
	fixed := time.UnixMilli(1_700_000_000_000)
	b.Now = func() time.Time { return fixed }
	if _, err := b.RegisterSession(RegisterOptions{Name: "sam", Context: "repo", Resume: true, SessionKey: "K"}); err != nil {
		t.Fatal(err)
	}
	var at int64
	if err := b.db.QueryRow("SELECT registered_at FROM sessions WHERE sender='sam'").Scan(&at); err != nil {
		t.Fatal(err)
	}
	if at != fixed.UnixMilli() {
		t.Fatalf("registered_at %d, want %d", at, fixed.UnixMilli())
	}
}

// A server whose participant row was taken over by its restarted session has
// nothing left to deliver: it exits after the linger, not after 60 s (#73).
func TestDrainExitDeliveredAfterTakeover(t *testing.T) {
	b := newTestBus(t)
	a := agentOn(t, b.cfg, "Sam", "KT")
	if _, _, err := b.StartDrain("1"); err != nil {
		t.Fatal(err)
	}
	if d, dl, _, err := a.DrainExit(); err != nil || d || dl {
		t.Fatalf("draining: drained=%v delivered=%v err=%v", d, dl, err)
	}
	if _, err := b.ForceDrain(); err != nil {
		t.Fatal(err)
	}
	if d, dl, _, err := a.DrainExit(); err != nil || !d || dl {
		t.Fatalf("final, owned: drained=%v delivered=%v err=%v", d, dl, err)
	}
	time.Sleep(5 * time.Millisecond)
	nb := otherBus(t, b.cfg)
	if _, err := nb.RegisterSession(RegisterOptions{Name: "Sam", Context: "repo", Resume: true, SessionKey: "KT"}); err != nil {
		t.Fatalf("takeover in phase final: %v", err)
	}
	d, dl, left, err := a.DrainExit()
	if err != nil || !d || !dl || left <= 0 {
		t.Fatalf("after takeover: drained=%v delivered=%v left=%v err=%v", d, dl, left, err)
	}
	var key, owner string
	if err := b.db.QueryRow("SELECT session_key, owner FROM sessions WHERE sender='Sam'").Scan(&key, &owner); err != nil {
		t.Fatal(err)
	}
	if key != "KT" || owner != nb.owner {
		t.Fatalf("taken-over row: session_key=%q owner=%q, want KT and %q", key, owner, nb.owner)
	}
}

// A final DM with final_dm_seq 0 was never recorded, so it counts as
// undelivered however the cursor stands.
func TestDrainExitNotDeliveredWhenFinalDMSeqIsZero(t *testing.T) {
	b := newTestBus(t)
	a := agentOn(t, b.cfg, "Sam", "")
	if _, _, err := b.StartDrain("1"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.ForceDrain(); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Receive("Sam", ReceiveInput{}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.db.Exec("UPDATE upgrade_participants SET final_dm_seq=0"); err != nil {
		t.Fatal(err)
	}
	d, dl, left, err := a.DrainExit()
	if err != nil || !d || dl || left <= 0 {
		t.Fatalf("drained=%v delivered=%v left=%v err=%v", d, dl, left, err)
	}
}

// A recorded name whose row vanished with no successor keeps the 60 s grace.
func TestDrainExitNoRowKeepsGrace(t *testing.T) {
	b := newTestBus(t)
	a := agentOn(t, b.cfg, "Sam", "")
	if _, _, err := b.StartDrain("1"); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := a.DrainExit(); err != nil {
		t.Fatal(err)
	}
	if _, err := b.ForceDrain(); err != nil {
		t.Fatal(err)
	}
	if _, err := b.db.Exec("DELETE FROM sessions WHERE sender='Sam'"); err != nil {
		t.Fatal(err)
	}
	d, dl, left, err := a.DrainExit()
	if err != nil || !d || dl || left <= 0 {
		t.Fatalf("drained=%v delivered=%v left=%v err=%v", d, dl, left, err)
	}
}

// A row owned by another process but registered before final_at is not a
// restart: the grace stays.
func TestDrainExitForeignOlderRowKeepsGrace(t *testing.T) {
	b := newTestBus(t)
	a := agentOn(t, b.cfg, "Sam", "")
	if _, _, err := b.StartDrain("1"); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := a.DrainExit(); err != nil {
		t.Fatal(err)
	}
	if _, err := b.ForceDrain(); err != nil {
		t.Fatal(err)
	}
	if _, err := b.db.Exec("UPDATE sessions SET owner='someone-else' WHERE sender='Sam'"); err != nil {
		t.Fatal(err)
	}
	d, dl, left, err := a.DrainExit()
	if err != nil || !d || dl || left <= 0 {
		t.Fatalf("drained=%v delivered=%v left=%v err=%v", d, dl, left, err)
	}
}

// Names recorded in one drain must not leak into the next: after the old
// row is gone, the server's current row decides.
func TestDrainExitRecordedNamesResetPerDrain(t *testing.T) {
	b := newTestBus(t)
	a := agentOn(t, b.cfg, "Sam", "")
	if _, _, err := b.StartDrain("1"); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := a.DrainExit(); err != nil {
		t.Fatal(err)
	}
	if _, err := b.ForceDrain(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := b.CancelDrain(); err != nil {
		t.Fatal(err)
	}
	if _, err := b.db.Exec("DELETE FROM sessions WHERE sender='Sam'"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.RegisterSession(RegisterOptions{Name: "Tom", Context: "repo", Resume: true}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := b.StartDrain("1"); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := a.DrainExit(); err != nil {
		t.Fatal(err)
	}
	if _, err := b.ForceDrain(); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Receive("Tom", ReceiveInput{}); err != nil {
		t.Fatal(err)
	}
	d, dl, _, err := a.DrainExit()
	if err != nil || !d || !dl {
		t.Fatalf("drain 2: drained=%v delivered=%v err=%v", d, dl, err)
	}
}

// keylessDrain registers "grok" (A) and "other" (C), both keyless, starts a
// drain and, when final is set, forces it to final. C's row keeps the phase
// final once A is gone: register advances the drain first, and with one
// participant left the phase would already be none.
func keylessDrain(t *testing.T, final bool) (a, c *Bus) {
	t.Helper()
	b := newTestBus(t)
	a, c = otherBus(t, b.cfg), otherBus(t, b.cfg)
	for bb, n := range map[*Bus]string{a: "grok", c: "other"} {
		if _, err := bb.Register(n, "", "repo", true); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := a.StartDrain("1"); err != nil {
		t.Fatal(err)
	}
	if final {
		if _, err := a.ForceDrain(); err != nil {
			t.Fatal(err)
		}
	}
	return a, c
}

func TestKeylessParticipantRestartAdmittedInFinal(t *testing.T) {
	a, c := keylessDrain(t, true)
	if err := a.EndSessions(); err != nil {
		t.Fatal(err)
	}
	b := otherBus(t, c.cfg)
	if st, err := b.DrainStatus(); err != nil || st.Phase != DrainFinal {
		t.Fatalf("phase %+v %v, want final", st, err)
	}
	got, err := b.Register("grok", "", "repo", true)
	if err != nil || got.Sender != "grok" {
		t.Fatalf("restart refused or renamed: %+v %v", got, err)
	}
}

func TestKeylessRestartRefusedWhileOldRowLives(t *testing.T) {
	a, _ := keylessDrain(t, true)
	b := otherBus(t, a.cfg)
	_, err := b.Register("grok", "", "repo", true)
	wantUpgradeRefusal(t, err, DrainFinal)
	var n int
	if err := b.db.QueryRow("SELECT count(*) FROM sessions WHERE sender='grok2'").Scan(&n); err != nil || n != 0 {
		t.Fatalf("grok2 rows %d %v", n, err)
	}
}

func TestKeylessNonParticipantRefusedInFinal(t *testing.T) {
	a, _ := keylessDrain(t, true)
	if err := a.EndSessions(); err != nil {
		t.Fatal(err)
	}
	_, err := otherBus(t, a.cfg).Register("newbie", "", "repo", true)
	wantUpgradeRefusal(t, err, DrainFinal)
}

func TestKeylessRestartRefusedWhileDraining(t *testing.T) {
	a, _ := keylessDrain(t, false)
	if err := a.EndSessions(); err != nil {
		t.Fatal(err)
	}
	_, err := otherBus(t, a.cfg).Register("grok", "", "repo", true)
	wantUpgradeRefusal(t, err, DrainDraining)
}

func TestClearOnBindingOnlyKeyChecksPredecessor(t *testing.T) {
	for _, c := range []struct {
		name    string
		predOK  bool // alpha, this process's newest row, is a participant
		opts    RegisterOptions
		refused bool
	}{
		{"predecessor not a participant", false, RegisterOptions{Clear: true}, true},
		{"predecessor not a participant, clear on new key", false, RegisterOptions{ClearOnNewKey: true}, true},
		{"predecessor a participant", true, RegisterOptions{Clear: true}, false},
		{"predecessor a participant, clear on new key", true, RegisterOptions{ClearOnNewKey: true}, false},
		// During a drain a rename by a participant's key is refused even when it renames to the
		// predecessor's name: drainGate checks `o.Name != sender && (o.Rename || !live)` before
		// clearPredecessorIsParticipant. Pinned deliberately (#76).
		{"predecessor a participant, clear with rename to its own name", true, RegisterOptions{Clear: true, Rename: true, Name: "alpha"}, true},
		{"predecessor a participant, clear on new key with rename to its own name", true, RegisterOptions{ClearOnNewKey: true, Rename: true, Name: "alpha"}, true},
		{"rename names another row", true, RegisterOptions{Clear: true, Rename: true}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := newTestBus(t)
			a := agentOn(t, b.cfg, "alpha", "K0")
			agentOn(t, b.cfg, "keeper", "K1") // keeps the drain draining
			if _, _, err := a.StartDrain("1"); err != nil {
				t.Fatal(err)
			}
			// A key bound to a participant name that has no live row.
			mustExec(t, a.sqldb, "INSERT INTO upgrade_participants(sender,drain_dm_seq) VALUES('ghost',0)")
			mustExec(t, a.sqldb, "INSERT INTO session_bindings(session_key,sender,owner,binding_epoch,updated_at) VALUES('K9','ghost','',1,1)")
			if !c.predOK {
				mustExec(t, a.sqldb, "DELETE FROM upgrade_participants WHERE sender='alpha'")
			}
			o := c.opts
			o.Context, o.Resume, o.SessionKey = "repo", true, "K9"
			if o.Name == "" {
				o.Name = "ghost"
			}
			reg, err := a.RegisterSession(o)
			if c.refused {
				wantUpgradeRefusal(t, err, DrainDraining)
				var n int
				if e := a.db.QueryRow("SELECT count(*) FROM sessions WHERE sender='alpha' AND session_key='K0'").Scan(&n); e != nil || n != 1 {
					t.Fatalf("alpha was rekeyed by a refused register: %d %v", n, e)
				}
				return
			}
			if err != nil {
				t.Fatalf("admitted case refused: %v", err)
			}
			var sender string
			if e := a.db.QueryRow("SELECT sender FROM sessions WHERE session_key='K9'").Scan(&sender); e != nil {
				t.Fatal(e)
			}
			if sender != reg.Sender || sender != "alpha" {
				t.Fatalf("K9 is held by %q, registration as %q; want the predecessor alpha rekeyed", sender, reg.Sender)
			}
		})
	}
}

// A keyed participant's name stays refused for a keyless register in final:
// the name is bound to its session key, and its own --resume would then be
// refused while the keyless process holds the row.
func TestKeylessRestartRefusedForKeyedParticipantName(t *testing.T) {
	b := newTestBus(t)
	a := agentOn(t, b.cfg, "grok", "K1")
	c := otherBus(t, b.cfg)
	if _, err := c.Register("other", "", "repo", true); err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.StartDrain("1"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.ForceDrain(); err != nil {
		t.Fatal(err)
	}
	if err := a.EndSessions(); err != nil {
		t.Fatal(err)
	}
	mustExec(t, a.sqldb, "INSERT OR IGNORE INTO session_bindings(session_key,sender,owner,binding_epoch,updated_at) VALUES('K1','grok','',1,1)")
	if st, err := c.DrainStatus(); err != nil || st.Phase != DrainFinal {
		t.Fatalf("phase %+v %v, want final", st, err)
	}
	_, err := otherBus(t, b.cfg).Register("grok", "", "repo", true)
	wantUpgradeRefusal(t, err, DrainFinal)
}

// The seam cancels the drain and starts another between readDrainStatus's
// reads and its consistency check: the status must be the second drain's, with
// its participants only.
func TestReadDrainStatusDoesNotMixDrains(t *testing.T) {
	b := newTestBus(t)
	_ = agentOn(t, b.cfg, "old", "K1")
	if _, started, err := b.StartDrain("1"); err != nil || !started {
		t.Fatalf("%v %v", started, err)
	}
	fired := false
	b.afterDrainStatusRead = func() {
		if fired {
			return
		}
		fired = true
		if _, canceled, err := b.CancelDrain(); err != nil || !canceled {
			t.Errorf("cancel: %v %v", canceled, err)
		}
		if _, err := b.db.Exec("DELETE FROM sessions WHERE sender='old'"); err != nil {
			t.Error(err)
		}
		_ = agentOn(t, b.cfg, "fresh", "K2")
		if _, started, err := b.StartDrain("2"); err != nil || !started {
			t.Errorf("second start: %v %v", started, err)
		}
	}
	st, err := b.readDrainStatus()
	if err != nil {
		t.Fatal(err)
	}
	if !fired {
		t.Fatal("seam did not run")
	}
	if st.ID != 2 || len(st.Participants) != 1 || st.Participants[0].Sender != "fresh" {
		t.Fatalf("mixed or stale status: %+v", st)
	}
}

// One upgradeStop pass reads the drain row once per call site: advanceDrain's
// read, plus readDrainStatus's read and its consistency re-read when the
// phase needs the participants.
func TestUpgradeStopDrainRowReadsPerPhase(t *testing.T) {
	reads := func(b *Bus) int64 {
		t.Helper()
		before := b.drainRowReads.Load()
		b.upgradeStop("Sam")
		return b.drainRowReads.Load() - before
	}
	t.Run("none", func(t *testing.T) {
		b := newTestBus(t)
		b.GuardUpgrade()
		if n := reads(b); n != 1 {
			t.Fatalf("drain row reads = %d, want 1", n)
		}
	})
	t.Run("draining with a pending participant", func(t *testing.T) {
		b := newTestBus(t)
		agentOn(t, b.cfg, "Sam", "K1")
		if _, _, err := b.StartDrain("1"); err != nil {
			t.Fatal(err)
		}
		b.GuardUpgrade()
		if n := reads(b); n != 3 {
			t.Fatalf("drain row reads = %d, want 3", n)
		}
	})
	t.Run("final with an old row", func(t *testing.T) {
		b := newTestBus(t)
		agentOn(t, b.cfg, "Sam", "K1")
		if _, _, err := b.StartDrain("1"); err != nil {
			t.Fatal(err)
		}
		if _, err := b.ForceDrain(); err != nil {
			t.Fatal(err)
		}
		b.GuardUpgrade()
		if n := reads(b); n != 3 {
			t.Fatalf("drain row reads = %d, want 3", n)
		}
	})
}

// The drain clock stays monotonic across a canceled drain (ADR 0037 ruling
// 3): cancel folds final_at into started_at, so the next start and flip stay
// above every process that clamped to the old final_at.
func TestCancelKeepsDrainClockMonotonic(t *testing.T) {
	t.Run("cancel from final", func(t *testing.T) {
		b := newTestBus(t)
		agentOn(t, b.cfg, "Sam", "K1")
		if _, _, err := b.StartDrain("1"); err != nil {
			t.Fatal(err)
		}
		if _, err := b.ForceDrain(); err != nil {
			t.Fatal(err)
		}
		f1 := time.Now().Add(time.Hour).UnixMilli() // the clock was ahead, then stepped back
		mustExec(t, b.sqldb, "UPDATE upgrade_drain SET final_at=? WHERE id=1", f1)
		late := otherBus(t, b.cfg)
		if late.OpenedAt() != f1+1 {
			t.Fatalf("late.OpenedAt = %d, want %d", late.OpenedAt(), f1+1)
		}
		st, canceled, err := b.CancelDrain()
		if err != nil || !canceled {
			t.Fatalf("cancel: %v %v", canceled, err)
		}
		if st.FinalAt != 0 || st.EndedAt != 0 {
			t.Fatalf("after cancel: FinalAt=%d EndedAt=%d, want 0 0", st.FinalAt, st.EndedAt)
		}
		st, started, err := b.StartDrain("2")
		if err != nil || !started {
			t.Fatalf("restart: %v %v", started, err)
		}
		if st.StartedAt < f1+1 {
			t.Fatalf("StartedAt = %d, want >= %d", st.StartedAt, f1+1)
		}
		st, err = b.ForceDrain()
		if err != nil {
			t.Fatal(err)
		}
		if st.FinalAt < f1+1 || !drainedOf(t, late) {
			t.Fatalf("FinalAt = %d (want >= %d), late.DrainedErr = %v", st.FinalAt, f1+1, drainedOf(t, late))
		}
	})
	t.Run("cancel while draining", func(t *testing.T) {
		b := newTestBus(t)
		if _, _, err := b.StartDrain("1"); err != nil { // no participant: completes at once
			t.Fatal(err)
		}
		f0 := time.Now().Add(time.Hour).UnixMilli()
		mustExec(t, b.sqldb, "UPDATE upgrade_drain SET final_at=? WHERE id=1", f0)
		agentOn(t, b.cfg, "Sam", "K1")
		st, started, err := b.StartDrain("2")
		if err != nil || !started || st.StartedAt != f0+1 || st.Phase != DrainDraining {
			t.Fatalf("second drain: %+v %v %v", st, started, err)
		}
		if _, canceled, err := b.CancelDrain(); err != nil || !canceled {
			t.Fatalf("cancel: %v %v", canceled, err)
		}
		st, started, err = b.StartDrain("3")
		if err != nil || !started {
			t.Fatalf("third drain: %v %v", started, err)
		}
		if st.StartedAt <= f0 {
			t.Fatalf("StartedAt = %d, want > %d", st.StartedAt, f0)
		}
	})
}

// Only final_at moving between the reads is a straddled pass too.
func TestReadDrainStatusRetriesWhenOnlyFinalAtMoves(t *testing.T) {
	b := newTestBus(t)
	agentOn(t, b.cfg, "Sam", "K1")
	if _, _, err := b.StartDrain("1"); err != nil {
		t.Fatal(err)
	}
	st, err := b.ForceDrain()
	if err != nil || st.Phase != DrainFinal {
		t.Fatalf("%+v %v", st, err)
	}
	calls := 0
	b.afterDrainStatusRead = func() {
		calls++
		if calls == 1 {
			mustExec(t, b.sqldb, "UPDATE upgrade_drain SET final_at = final_at + 5 WHERE id=1")
		}
	}
	got, err := b.readDrainStatus()
	if err != nil {
		t.Fatal(err)
	}
	if calls != 2 || got.FinalAt != st.FinalAt+5 {
		t.Fatalf("seam ran %d times, FinalAt = %d, want 2 and %d", calls, got.FinalAt, st.FinalAt+5)
	}
}

// The documented residual (ADR 0037 ruling 3): a process whose openedAt is
// above the final_at that a stepped-back clock produced is not drained.
func TestOpenedBeforeFlipWithClockBackIsNotDrained(t *testing.T) {
	b := newTestBus(t)
	a := agentOn(t, b.cfg, "Sam", "K1")
	if _, _, err := b.StartDrain("1"); err != nil {
		t.Fatal(err)
	}
	// The stepped-back clock is what the test is about: it makes final_at the
	// clamp max(now, started_at), the residual's shape. The assertion below
	// holds for any final_at, so it does not depend on this line.
	b.Now = func() time.Time { return time.Now().Add(-time.Hour) }
	st, err := b.ForceDrain()
	if err != nil || st.FinalAt == 0 {
		t.Fatalf("%+v %v", st, err)
	}
	a.openedAt = st.FinalAt + 1
	if drainedOf(t, a) {
		t.Fatal("a process that opened above final_at must not count as drained")
	}
}

// An unknown phase in the row is the internal error readDrainRow gives; no
// ForceDrain branch of its own handles it.
func TestForceDrainUnknownPhase(t *testing.T) {
	b := newTestBus(t)
	ctx := context.Background()
	conn, err := b.sqldb.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, "PRAGMA ignore_check_constraints=1"); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, "INSERT INTO upgrade_drain(id, drain_id, phase, started_at, deadline_at, final_at, ended_at, started_build) VALUES (1, 1, 'bogus', 1, 2, 0, 0, '') ON CONFLICT(id) DO UPDATE SET phase='bogus'"); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, "PRAGMA ignore_check_constraints=0"); err != nil {
		t.Fatal(err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	_, err = b.ForceDrain()
	var be *Error
	if !errors.As(err, &be) || be.Code != "internal" || !strings.Contains(be.Message, "unknown upgrade drain phase") {
		t.Fatalf("want internal unknown-phase error, got %v", err)
	}
}

// Two processes start a drain at once with nobody to wait for: every call
// succeeds and the phase ends none. The id grows by one or two a round (the
// second start may follow the first's completion).
func TestZeroParticipantDrainConcurrentStarts(t *testing.T) {
	a := newTestBus(t)
	c := otherBus(t, a.cfg)
	lastID := int64(0)
	for round := range 20 {
		var wg sync.WaitGroup
		errs := make([]error, 2)
		for i, bb := range []*Bus{a, c} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, _, errs[i] = bb.StartDrain("1")
			}()
		}
		wg.Wait()
		for i, err := range errs {
			if err != nil {
				t.Fatalf("round %d call %d: %v", round, i, err)
			}
		}
		st, err := a.DrainStatus()
		if err != nil {
			t.Fatal(err)
		}
		if st.Phase != DrainNone {
			t.Fatalf("round %d: phase %s", round, st.Phase)
		}
		if grew := st.ID - lastID; grew < 1 || grew > 2 {
			t.Fatalf("round %d: id grew by %d", round, grew)
		}
		lastID = st.ID
	}
}

// A name registered again from a new process after final_at is not told the
// upgrade is in progress while another old row keeps the drain final; its
// WaitAbove blocks, then returns the next message.
func TestWaitAboveRestartedAgentNotStopped(t *testing.T) {
	fastPoll(t)
	b := newTestBus(t)
	_ = agentOn(t, b.cfg, "repo", "K1")
	_ = agentOn(t, b.cfg, "api", "K2") // an old row keeps final open
	apiSend := otherBus(t, b.cfg)
	if _, err := apiSend.RegisterSession(RegisterOptions{Name: "sender", Context: "repo", Resume: true, SessionKey: "K3"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := b.StartDrain("1"); err != nil {
		t.Fatal(err)
	}
	st, err := b.ForceDrain()
	if err != nil || st.Phase != DrainFinal {
		t.Fatalf("%+v %v", st, err)
	}
	time.Sleep(3 * time.Millisecond)
	re := otherBus(t, b.cfg)
	re.openedAt = st.FinalAt + 1
	later := time.UnixMilli(st.FinalAt + 5000)
	re.Now = func() time.Time { return later }
	if _, err := re.RegisterSession(RegisterOptions{Name: "repo", Context: "repo", Resume: true, SessionKey: "K1"}); err != nil {
		t.Fatal(err)
	}
	if got, err := b.DrainStatus(); err != nil || got.Phase != DrainFinal {
		t.Fatalf("api's old row must keep final: %+v %v", got, err)
	}
	var head int64
	if err := b.db.QueryRow("SELECT coalesce(max(seq),0) FROM messages").Scan(&head); err != nil {
		t.Fatal(err)
	}
	re.GuardUpgrade()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	type result struct {
		msgs []Message
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		msgs, _, err := re.WaitAbove(ctx, "repo", nil, false, nil, head)
		ch <- result{msgs, err}
	}()
	select {
	case r := <-ch:
		t.Fatalf("WaitAbove returned before any message: %+v", r)
	case <-time.After(100 * time.Millisecond):
	}
	sendTo(t, apiSend, "sender", DMChannel("repo"), "hello", nil)
	r := <-ch
	if r.err != nil || len(r.msgs) != 1 || r.msgs[0].Content != "hello" {
		t.Fatalf("want the next message, got %+v", r)
	}
}

// The drain notice says where to reply: a DM to agentbus-upgrade, not general.
func TestDrainNoticeNamesTheDMReply(t *testing.T) {
	for _, want := range []string{"sending to dm/agentbus-upgrade", "A reply on general does not count"} {
		if !strings.Contains(noticeContent, want) {
			t.Errorf("noticeContent lacks %q: %q", want, noticeContent)
		}
	}
}

func TestDrainedErrReportsReadError(t *testing.T) {
	b := newTestBus(t)
	if d, err := b.DrainedErr(); d || err != nil {
		t.Fatalf("no drain: %v, %v", d, err)
	}
	if err := b.sqldb.Close(); err != nil {
		t.Fatal(err)
	}
	if d, err := b.DrainedErr(); d || err == nil {
		t.Fatalf("closed db: drained %v err %v, want false and an error", d, err)
	}
}

// phaseFlipCtx is a ctx that ends the moment the upgrade_drain phase differs
// from `from`: a deadline that passes right after a drain transaction
// commits. Done and Err ask the database through a second handle (a WAL read,
// never blocked by the write lock).
type phaseFlipCtx struct {
	context.Context
	db      *sql.DB
	from    string
	open    chan struct{}
	closedC chan struct{}
	latched atomic.Bool // once true, Done and Err stay ended (a read error must not undo it)
}

func newPhaseFlipCtx(t *testing.T, b *Bus, from string) *phaseFlipCtx {
	t.Helper()
	dsn, err := SQLiteDSN(b.cfg.DataDirectory)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	c := &phaseFlipCtx{Context: context.Background(), db: db, from: from, open: make(chan struct{}), closedC: make(chan struct{})}
	close(c.closedC)
	return c
}

func (c *phaseFlipCtx) flipped() bool {
	if c.latched.Load() {
		return true
	}
	var phase string
	if err := c.db.QueryRow("SELECT phase FROM upgrade_drain WHERE id=1").Scan(&phase); err != nil {
		return false
	}
	if phase != c.from {
		c.latched.Store(true)
		return true
	}
	return false
}

func (c *phaseFlipCtx) Done() <-chan struct{} {
	if c.flipped() {
		return c.closedC
	}
	return c.open
}

func (c *phaseFlipCtx) Err() error {
	if c.flipped() {
		return context.DeadlineExceeded
	}
	return nil
}

// A drain wrapper whose commit landed reports success even when its view's
// deadline ends before the trailing DrainStatus read (ruling 8): the read runs
// on Background.
func TestDrainWrappersSurviveDeadlineAfterCommit(t *testing.T) {
	// A second process with a live session keeps the drain in draining.
	drainBus := func(t *testing.T) *Bus {
		b := newTestBus(t)
		agentOn(t, b.cfg, "Ann", "")
		return b
	}
	t.Run("StartDrain", func(t *testing.T) {
		b := drainBus(t)
		v := b.WithContext(newPhaseFlipCtx(t, b, "none"))
		st, started, err := v.StartDrain("1")
		if err != nil || !started || st.Phase != DrainDraining {
			t.Fatalf("StartDrain = %+v, %v, %v; want a started draining status", st, started, err)
		}
	})
	t.Run("CancelDrain", func(t *testing.T) {
		b := drainBus(t)
		if _, _, err := b.StartDrain("1"); err != nil {
			t.Fatal(err)
		}
		v := b.WithContext(newPhaseFlipCtx(t, b, "draining"))
		st, canceled, err := v.CancelDrain()
		if err != nil || !canceled || st.Phase != DrainNone {
			t.Fatalf("CancelDrain = %+v, %v, %v; want a canceled none status", st, canceled, err)
		}
	})
	t.Run("ForceDrain", func(t *testing.T) {
		b := drainBus(t)
		if _, _, err := b.StartDrain("1"); err != nil {
			t.Fatal(err)
		}
		v := b.WithContext(newPhaseFlipCtx(t, b, "draining"))
		st, err := v.ForceDrain()
		if err != nil || st.Phase != DrainFinal {
			t.Fatalf("ForceDrain = %+v, %v; want a final status", st, err)
		}
	})
}

// drainedOf is DrainedErr that fails the test on a read error.
func drainedOf(t *testing.T, b *Bus) bool {
	t.Helper()
	d, err := b.DrainedErr()
	if err != nil {
		t.Fatalf("DrainedErr: %v", err)
	}
	return d
}

// reminderDrain starts a 30 minute drain with three participants: ready
// replied, gone has no session row, pending has not replied. It returns the
// bus that started it, the status at the start and at(pct), a fresh bus whose
// clock is pct percent of the way to the deadline with every live session
// still heartbeating.
func reminderDrain(t *testing.T) (*Bus, DrainStatus, func(pct int64) *Bus) {
	t.Helper()
	b := newTestBus(t)
	ready := agentOn(t, b.cfg, "ready", "")
	agentOn(t, b.cfg, "gone", "")
	agentOn(t, b.cfg, "pending", "")
	st, _, err := b.StartDrain("1")
	if err != nil {
		t.Fatal(err)
	}
	sendTo(t, ready, "ready", "dm/agentbus-upgrade", "ok", nil)
	if _, err := b.db.Exec("DELETE FROM sessions WHERE sender='gone'"); err != nil {
		t.Fatal(err)
	}
	at := func(pct int64) *Bus {
		now := st.StartedAt + (st.DeadlineAt-st.StartedAt)*pct/100
		if _, err := b.db.Exec("UPDATE sessions SET heartbeat=?", now); err != nil {
			t.Fatal(err)
		}
		o := otherBus(t, b.cfg)
		o.Now = func() time.Time { return time.UnixMilli(now) }
		return o
	}
	return b, st, at
}

func reminders(t *testing.T, b *Bus, channel string) int {
	t.Helper()
	n := 0
	for _, m := range upgradeMsgs(t, b, channel) {
		if m.Subject == reminderSubject {
			n++
		}
	}
	return n
}

func TestDrainReminderAt75(t *testing.T) {
	b, _, at := reminderDrain(t)
	if _, err := at(74).DrainStatus(); err != nil {
		t.Fatal(err)
	}
	for _, ch := range []string{"dm/pending", "dm/ready", "dm/gone", "general"} {
		if n := reminders(t, b, ch); n != 0 {
			t.Fatalf("%s has %d reminders at 74%%", ch, n)
		}
	}
	if _, err := at(75).DrainStatus(); err != nil {
		t.Fatal(err)
	}
	for ch, want := range map[string]int{"dm/pending": 1, "dm/ready": 0, "dm/gone": 0, "general": 0} {
		if n := reminders(t, b, ch); n != want {
			t.Fatalf("%s has %d reminders at 75%%, want %d", ch, n, want)
		}
	}
	var m stored
	for _, x := range upgradeMsgs(t, b, "dm/pending") {
		if x.Subject == reminderSubject {
			m = x
		}
	}
	if m.Context != "upgrade" || !reflect.DeepEqual(m.Tags, []string{"maintenance", "upgrade"}) || !strings.Contains(m.Content, "dm/agentbus-upgrade") || !strings.Contains(m.Content, "8 minutes") {
		t.Fatalf("reminder %+v", m)
	}
}

func TestDrainReminderOnce(t *testing.T) {
	b, _, at := reminderDrain(t)
	o := at(80)
	for range 3 {
		if _, err := o.DrainStatus(); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := at(90).DrainStatus(); err != nil { // a second process
		t.Fatal(err)
	}
	if n := reminders(t, b, "dm/pending"); n != 1 {
		t.Fatalf("%d reminders, want 1", n)
	}
}

// With no reminder owed (everyone replied or gone), a poll past 75% takes no
// write lock: another connection holding it does not stop the status read.
func TestDrainReminderTakesNoLockWhenNotOwed(t *testing.T) {
	b, _, at := reminderDrain(t)
	o := at(80)
	if _, err := o.DrainStatus(); err != nil {
		t.Fatal(err)
	}
	release := holdWriteLock(t, b)
	defer release()
	if _, err := o.DrainStatus(); err != nil {
		t.Fatalf("a poll with no reminder owed needed the write lock: %v", err)
	}
}

// The reminder is optional: when it cannot get the write lock (a hook's
// short-context view loses the race), the check still answers, and the next
// advance sends the reminder once the lock is free.
func TestDrainReminderFailureNeverFailsTheCheck(t *testing.T) {
	b, _, at := reminderDrain(t)
	o := at(80)
	release := holdWriteLock(t, b)
	defer release()
	hook := o.WithContext(cancelAfter(t, 200*time.Millisecond))
	if _, err := hook.DrainStatus(); err != nil {
		t.Fatalf("DrainStatus failed because the reminder could not send: %v", err)
	}
	hook = o.WithContext(cancelAfter(t, 200*time.Millisecond))
	if _, _, err := hook.DrainAdmitsHook("no-such-key", procs.Ref{}); err != nil {
		t.Fatalf("DrainAdmitsHook failed because the reminder could not send: %v", err)
	}
	hook = o.WithContext(cancelAfter(t, 200*time.Millisecond))
	if !hook.DrainSilencesStop("ready") {
		t.Fatal("DrainSilencesStop(ready) = false because the reminder could not send")
	}
	if n := reminders(t, b, "dm/pending"); n != 0 {
		t.Fatalf("%d reminders sent while the lock was held", n)
	}
	release()
	if _, err := o.DrainStatus(); err != nil {
		t.Fatal(err)
	}
	if n := reminders(t, b, "dm/pending"); n != 1 {
		t.Fatalf("%d reminders after the lock was released, want 1", n)
	}
}

func TestDrainReminderAfterDeadlineMovedIn(t *testing.T) {
	b, st, at := reminderDrain(t)
	o := at(10)
	if _, err := o.DrainStatus(); err != nil {
		t.Fatal(err)
	}
	if n := reminders(t, b, "dm/pending"); n != 0 {
		t.Fatalf("%d reminders at 10%%", n)
	}
	now := o.nowMs()
	// 75% of started..deadline has passed at now; the deadline has not.
	mustExec(t, b.sqldb, "UPDATE upgrade_drain SET deadline_at=? WHERE id=1", st.StartedAt+(now-st.StartedAt)*4/3)
	if got, err := o.DrainStatus(); err != nil || got.Phase != DrainDraining {
		t.Fatalf("status %+v %v", got, err)
	}
	if n := reminders(t, b, "dm/pending"); n != 1 {
		t.Fatalf("%d reminders after the deadline moved in, want 1", n)
	}
}

func TestDrainReminderNoneWhenDeadlineMovedPast(t *testing.T) {
	// At now, before now, and before started_at (no division, no negative).
	for _, off := range []string{"now", "past", "before start"} {
		b, st, at := reminderDrain(t)
		o := at(10)
		deadline := map[string]int64{"now": o.nowMs(), "past": o.nowMs() - 5000, "before start": st.StartedAt - 1000}[off]
		mustExec(t, b.sqldb, "UPDATE upgrade_drain SET deadline_at=? WHERE id=1", deadline)
		if got, err := o.DrainStatus(); err != nil || got.Phase != DrainFinal {
			t.Fatalf("%s: status %+v %v", off, got, err)
		}
		if n := reminders(t, b, "dm/pending"); n != 0 {
			t.Fatalf("%s: %d reminders on a due drain", off, n)
		}
	}
}

// Review Focus 5: the participant's first drain DM is gone from messages.
func TestDrainReminderWithoutFirstDM(t *testing.T) {
	b, _, at := reminderDrain(t)
	mustExec(t, b.sqldb, "DELETE FROM messages WHERE channel='dm/pending' AND subject=?", drainDMSubject)
	o := at(80)
	for range 2 {
		if _, err := o.DrainStatus(); err != nil {
			t.Fatal(err)
		}
	}
	if n := reminders(t, b, "dm/pending"); n != 1 {
		t.Fatalf("%d reminders, want 1", n)
	}
}

func TestReminderContent(t *testing.T) {
	for left, want := range map[time.Duration]string{
		0: "Under a minute is left.", 59 * time.Second: "Under a minute is left.", time.Minute: "About 1 minute is left.",
		89 * time.Second: "About 1 minute is left.", 7*time.Minute + 29*time.Second: "About 7 minutes are left.",
	} {
		c := reminderContent(left)
		if !strings.Contains(c, "upgrade. "+want+" At the deadline") || !strings.Contains(c, "whether or not you have replied") || !strings.Contains(c, "dm/agentbus-upgrade") {
			t.Errorf("reminderContent(%v) = %q, want %q", left, c, want)
		}
	}
}

func TestDrainFinishDMs(t *testing.T) {
	b := newTestBus(t)
	first := agentOn(t, b.cfg, "first", "k1")
	agentOn(t, b.cfg, "second", "k2")
	if _, _, err := b.StartDrain("1"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.ForceDrain(); err != nil {
		t.Fatal(err)
	}
	if err := first.EndSessions(); err != nil {
		t.Fatal(err)
	}
	if _, err := b.db.Exec("DELETE FROM sessions"); err != nil {
		t.Fatal(err)
	}
	if st, err := otherBus(t, b.cfg).DrainStatus(); err != nil || st.Phase != DrainNone {
		t.Fatalf("%+v %v", st, err)
	}
	for _, ch := range []string{"dm/first", "dm/second", "general"} {
		n := 0
		for _, m := range upgradeMsgs(t, b, ch) {
			if m.Subject == finishedSubject && m.Content == finishedContent && reflect.DeepEqual(m.Tags, []string{"maintenance", "upgrade"}) {
				n++
			}
		}
		if n != 1 {
			t.Fatalf("%s has %d finish messages, want 1", ch, n)
		}
	}
}

func phaseOf(t *testing.T, b *Bus) string {
	t.Helper()
	var phase string
	if err := b.db.QueryRow("SELECT phase FROM upgrade_drain WHERE id=1").Scan(&phase); err != nil {
		t.Fatal(err)
	}
	return phase
}

func finalDMCount(t *testing.T, b *Bus, channel string) int {
	t.Helper()
	var n int
	if err := b.db.QueryRow("SELECT count(*) FROM messages WHERE channel=? AND subject=?", channel, finalDMSubject).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// Fails without the advance in Open: the phase stays draining, B is drained,
// and the re-registered row is old.
func TestOpenAfterDeadlineFlipsAndIsNotDrained(t *testing.T) {
	a := newTestBus(t)
	p := agentOn(t, a.cfg, "repo", "K1")
	if _, _, err := a.StartDrain("1"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.Exec("UPDATE upgrade_drain SET deadline_at=?", time.Now().UnixMilli()-1); err != nil {
		t.Fatal(err)
	}
	if got := phaseOf(t, a); got != string(DrainDraining) {
		t.Fatalf("phase %q before the open", got)
	}
	b := otherBus(t, a.cfg)
	if got := phaseOf(t, b); got != string(DrainFinal) {
		t.Fatalf("phase %q after Open, want final", got)
	}
	if n := finalDMCount(t, b, "dm/repo"); n != 1 {
		t.Fatalf("%d final DMs", n)
	}
	var finalAt int64
	if err := b.db.QueryRow("SELECT final_at FROM upgrade_drain WHERE id=1").Scan(&finalAt); err != nil || b.OpenedAt() <= finalAt {
		t.Fatalf("OpenedAt=%d final_at=%d err=%v", b.OpenedAt(), finalAt, err)
	}
	if d, _, _, err := b.DrainExit(); err != nil || d {
		t.Fatalf("B drained=%v err=%v", d, err)
	}
	if d, _, left, err := p.DrainExit(); err != nil || !d || left <= 0 {
		t.Fatalf("participant drained=%v left=%v err=%v", d, left, err)
	}
	c := otherBus(t, a.cfg)
	if d, _, _, err := c.DrainExit(); err != nil || d {
		t.Fatalf("C drained=%v err=%v", d, err)
	}
	if n := finalDMCount(t, c, "dm/repo"); n != 1 {
		t.Fatalf("%d final DMs after the third open", n)
	}
	if _, err := b.RegisterSession(RegisterOptions{Name: "repo", Context: "repo", Resume: true, SessionKey: "K1"}); err != nil {
		t.Fatal(err)
	}
	st, err := b.DrainStatus()
	if err != nil || len(st.Participants) != 1 || st.Participants[0].Old || st.Phase != DrainNone {
		t.Fatalf("%+v %v", st, err)
	}
}

// Fails without the advance in Open: B is drained.
func TestOpenWithNobodyPendingFlipsAndIsNotDrained(t *testing.T) {
	a := newTestBus(t)
	p := agentOn(t, a.cfg, "repo", "K1")
	if _, _, err := a.StartDrain("1"); err != nil {
		t.Fatal(err)
	}
	if err := p.EndSessions(); err != nil {
		t.Fatal(err)
	}
	b := otherBus(t, a.cfg)
	if got := phaseOf(t, b); got != string(DrainNone) {
		t.Fatalf("phase %q after Open, want none", got)
	}
	if d, _, _, err := b.DrainExit(); err != nil || d {
		t.Fatalf("B drained=%v err=%v", d, err)
	}
	if n := finalDMCount(t, b, "dm/repo"); n != 1 {
		t.Fatalf("%d final DMs", n)
	}
	var n int
	if err := b.db.QueryRow("SELECT count(*) FROM messages WHERE channel='dm/repo' AND subject=?", finishedSubject).Scan(&n); err != nil || n != 1 {
		t.Fatalf("%d finish messages err=%v", n, err)
	}
}

func TestOpenSurvivesAFailedAdvance(t *testing.T) {
	a := newTestBus(t)
	agentOn(t, a.cfg, "repo", "K1")
	if _, _, err := a.StartDrain("1"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.Exec("UPDATE upgrade_drain SET deadline_at=?", time.Now().UnixMilli()-1); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.Exec("CREATE TRIGGER fail_drain BEFORE UPDATE ON upgrade_drain BEGIN SELECT RAISE(ABORT,'boom'); END"); err != nil {
		t.Fatal(err)
	}
	b := otherBus(t, a.cfg)
	if got := phaseOf(t, b); got != string(DrainDraining) {
		t.Fatalf("phase %q, want draining", got)
	}
	// A later advance retries: the process is then drained, as before Open advanced.
	if _, err := a.db.Exec("DROP TRIGGER fail_drain"); err != nil {
		t.Fatal(err)
	}
	if d, _, _, err := b.DrainExit(); err != nil || !d {
		t.Fatalf("after the retry drained=%v err=%v", d, err)
	}
}
