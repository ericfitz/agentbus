package tui

import (
	"context"
	"database/sql"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/ericfitz/agentbus/internal/bus"
	"github.com/ericfitz/agentbus/internal/config"
	"github.com/muesli/termenv"
)

// onMemory opens dev-notes with a three-revision memory plus an ordinary
// memory, and puts the stream cursor on the three-revision one.
func onMemory(t *testing.T) (f *fixture, id int64) {
	t.Helper()
	return onMemoryWith(t, testConfig(t))
}

// onMemoryWith is onMemory on a caller-shaped config.
func onMemoryWith(t *testing.T, cfg config.Config) (f *fixture, id int64) {
	t.Helper()
	f = newFixtureWith(t, cfg)
	first := f.agentSend(t, "dev-notes", "Release v1")
	f.agentSend(t, "dev-notes", "Reviewer checklist")
	for _, c := range []string{"Release v2", "Release v3"} {
		if _, err := f.ab.EditMemory(f.sam, bus.EditInput{ID: *first.MemoryID, Content: c}); err != nil {
			t.Fatal(err)
		}
	}
	f.key("esc")
	for i, c := range f.m.channels {
		if c.Name == "dev-notes" {
			f.run(f.m.selectChannel(i))
		}
	}
	f.run(f.m.loadHistory("dev-notes", nil))
	for _, r := range f.m.rows("dev-notes") {
		if r.msg.MemoryID != nil && *r.msg.MemoryID == *first.MemoryID {
			f.m.placeCursor(r.msg.Seq)
		}
	}
	if r, ok := f.m.cursorRow(); !ok || r.msg.Content != "Release v3" {
		t.Fatalf("cursor not on the edited memory: %+v", r)
	}
	return f, *first.MemoryID
}

func (f *fixture) streamHas(t *testing.T, want ...string) {
	t.Helper()
	v := ansi.Strip(f.m.renderStream())
	for _, w := range want {
		if !strings.Contains(v, w) {
			t.Fatalf("stream lacks %q:\n%s", w, v)
		}
	}
}

// . steps to older versions and , to newer, stopping at both ends;
// the row starts on the latest version.
func TestMemoryVersionsStepOlderAndNewer(t *testing.T) {
	f, _ := onMemory(t)
	f.key(",")
	f.streamHas(t, "Release v3", " r3")
	f.key(".")
	f.streamHas(t, "Release v2", " r2 · 3 kept")
	f.key(".")
	f.streamHas(t, "Release v1", " r1 · 3 kept")
	f.key(".")
	f.streamHas(t, "Release v1", " r1 · 3 kept")
	f.key(",")
	f.streamHas(t, "Release v2", " r2 · 3 kept")
	f.key(",")
	f.key(",")
	f.streamHas(t, "Release v3", " r3 · 3 kept")
}

// Any other key (here, moving the cursor away and back) returns the row to
// its latest version.
func TestMemoryVersionResetsOnOtherKeys(t *testing.T) {
	f, _ := onMemory(t)
	f.key(".")
	f.streamHas(t, "Release v2", " r2 · 3 kept")
	f.key("down")
	f.key("up")
	f.key("down")
	if r, _ := f.m.cursorRow(); r.msg.MemoryID == nil {
		t.Fatal("cursor left the memory channel")
	}
	f.key("up")
	f.streamHas(t, "Release v3", " r3")
	if strings.Contains(ansi.Strip(f.m.renderStream()), "kept") {
		t.Fatal("version view must reset to latest")
	}
}

// The version keys do nothing on an ordinary message, and m no longer opens
// a memory browser.
func TestVersionKeysIgnoreOrdinaryRowsAndMIsGone(t *testing.T) {
	f := newFixture(t)
	a := f.agentSend(t, "dev", "hello")
	f.key("esc")
	f.run(f.m.loadHistory("dev", nil))
	for i, c := range f.m.channels {
		if c.Name == "dev" {
			f.run(f.m.selectChannel(i))
		}
	}
	f.m.placeCursor(a.Seq)
	f.key(".")
	if f.m.mem.seq != 0 {
		t.Fatal(". on an ordinary message must not start a version view")
	}
	f.key("m")
	if f.m.mode != modeNormal {
		t.Fatalf("m must not open an overlay, mode=%v", f.m.mode)
	}
}

// TestMemoryVersionLabelUsesTheRealRevision (ADR 0011 decision 5): once the
// tombstone purge has removed revision 1, the memory's one surviving row is
// revision 2 and stepping reads "r2 · 1 kept", not "r1 of 1".
func TestMemoryVersionLabelUsesTheRealRevision(t *testing.T) {
	cfg := testConfig(t)
	cfg.TombstoneMinHours = -1 // every tombstone is old enough on the next tick (config is not validated here)
	f := newFixtureWith(t, cfg)
	first := f.agentSend(t, "dev-notes", "Release v1")
	if _, err := f.ab.EditMemory(f.sam, bus.EditInput{ID: *first.MemoryID, Content: "Release v2"}); err != nil {
		t.Fatal(err)
	}
	// Whichever of the two buses holds the maintenance lease runs the purge.
	f.ab.Tick(context.Background())
	f.c.b.Tick(context.Background())
	revs, err := f.c.b.MemoryRevisions(f.c.as, *first.MemoryID)
	if err != nil || len(revs) != 1 {
		t.Fatalf("fixture: want one surviving revision, got %d (%v)", len(revs), err)
	}
	f.key("esc")
	for i, c := range f.m.channels {
		if c.Name == "dev-notes" {
			f.run(f.m.selectChannel(i))
		}
	}
	f.run(f.m.loadHistory("dev-notes", nil))
	f.m.placeCursor(revs[0].Seq)
	f.key(".")
	f.streamHas(t, "Release v2", " r2 · 1 kept")
	if s := ansi.Strip(f.m.renderStream()); strings.Contains(s, "r1") {
		t.Fatalf("the label must not count positions:\n%s", s)
	}
}

// The revision indicator rides the header line (after the sender, before the
// tag chips), not the end of the content, and the content line stays clean.
func TestMemoryRevisionIndicatorIsOnTheHeader(t *testing.T) {
	f, _ := onMemory(t)
	for _, tc := range []struct{ keys, label string }{{"", "r3"}, {".", "r2 · 3 kept"}} {
		if tc.keys != "" {
			f.key(tc.keys)
		}
		var head, body string
		for _, l := range strings.Split(ansi.Strip(f.m.renderStream()), "\n") {
			switch {
			case strings.Contains(l, "Sam"):
				head = l
			case strings.Contains(l, "Release v"):
				body = l
			}
		}
		if !strings.HasSuffix(strings.TrimRight(head, " "), "Sam  "+tc.label+" · served 0 · used 0") {
			t.Fatalf("header %q must end with the sender then %q", head, tc.label)
		}
		if strings.Contains(body, " r") && strings.Contains(body, tc.label) {
			t.Fatalf("content line %q must not carry the indicator", body)
		}
	}
}

// The indicator keeps the memory color on the header.
func TestMemoryRevisionIndicatorKeepsMemColor(t *testing.T) {
	prev := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.ANSI)
	t.Cleanup(func() { lipgloss.SetColorProfile(prev) })
	f, _ := onMemory(t)
	// The selected row re-applies its background after each reset, so match
	// the color's opening sequence plus the label.
	open, _, _ := strings.Cut(f.m.theme.Style(f.m.theme.Mem).Render("\x00"), "\x00")
	if open == "" || !strings.Contains(f.m.renderStream(), open+"r3") {
		t.Fatalf("header lost the memory color on r3: %q", f.m.renderStream())
	}
}

// rawDB opens a second connection to cfg's database, for tests that read
// memory_access, which the bus does not export.
func rawDB(t *testing.T, cfg config.Config) *sql.DB {
	t.Helper()
	dsn, err := bus.SQLiteDSN(cfg.DataDirectory)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// TestTUIReadsDoNotCountServes (#53): the TUI's search overlay and version
// stepping read memories without counting a serve.
func TestTUIReadsDoNotCountServes(t *testing.T) {
	f, id := onMemory(t)
	f.key("/")
	f.key("Release")
	f.key("enter")
	if len(f.m.search.hits) == 0 {
		t.Fatalf("search found nothing: err=%v", f.m.search.err)
	}
	f.key("esc")
	f.key(".")
	var n int
	if err := rawDB(t, f.c.cfg).QueryRow("SELECT served_count FROM memory_access WHERE memory_id=?", id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("TUI reads counted %d serves, want 0", n)
	}
}

// TestTUIShowsPrunedMemoryInChannelAndSearch (#53): pruning hides a memory
// from agents only; the human TUI still lists it in its channel and finds it
// in search.
func TestTUIShowsPrunedMemoryInChannelAndSearch(t *testing.T) {
	f, id := onMemory(t)
	if _, err := rawDB(t, f.c.cfg).Exec("UPDATE memory_access SET pruned_at=?, pruned_reason='noise' WHERE memory_id=?", time.Now().UnixMilli(), id); err != nil {
		t.Fatal(err)
	}
	// A fresh model, so the stream cannot be satisfied by rows loaded before
	// the prune.
	g := &fixture{c: f.c, ab: f.ab, sam: f.sam}
	g.m = New(f.c, LoadTheme(f.c.cfg, io.Discard))
	g.m.width, g.m.height = 100, 32
	g.run(g.m.Init())
	g.key("i")
	g.key("esc")
	for i, c := range g.m.channels {
		if c.Name == "dev-notes" {
			g.run(g.m.selectChannel(i))
		}
	}
	g.run(g.m.loadHistory("dev-notes", nil))
	g.streamHas(t, "Release v3")

	g.key("/")
	g.key("Release")
	g.key("enter")
	found := false
	for _, h := range g.m.search.hits {
		if h.MemoryID != nil && *h.MemoryID == id {
			found = true
		}
	}
	if !found {
		t.Fatalf("search lost the pruned memory: hits=%d err=%v", len(g.m.search.hits), g.m.search.err)
	}
}

// otherMemory is the id of dev-notes' second memory (the one under no
// cursor in onMemory).
func otherMemory(t *testing.T, f *fixture, id int64) int64 {
	t.Helper()
	for _, r := range f.m.rows("dev-notes") {
		if r.msg.MemoryID != nil && *r.msg.MemoryID != id {
			return *r.msg.MemoryID
		}
	}
	t.Fatal("no second memory")
	return 0
}

func (f *fixture) reloadMem(t *testing.T) {
	t.Helper()
	f.run(f.m.loadHistory("dev-notes", nil))
	f.run(f.m.loadMemStats("dev-notes"))
}

func rawExec(t *testing.T, f *fixture, q string, args ...any) {
	t.Helper()
	if _, err := rawDB(t, f.c.cfg).Exec(q, args...); err != nil {
		t.Fatal(err)
	}
}

func TestMemoryHeaderShowsCounts(t *testing.T) {
	f, id := onMemory(t)
	f.streamHas(t, "served 0 · used 0")
	rawExec(t, f, "UPDATE memory_access SET served_count=12, used_count=2 WHERE memory_id=?", id)
	f.run(f.m.loadMemStats("dev-notes"))
	f.streamHas(t, "r3 · served 12 · used 2")
	rawExec(t, f, "UPDATE memory_access SET served_count=13 WHERE memory_id=?", id)
	f.send(statusTickMsg{})
	f.streamHas(t, "served 13 · used 2")
	f.key(".")
	f.streamHas(t, "r2 · 3 kept · served 13 · used 2")
}

func TestMemoryHeaderShowsIncorrect(t *testing.T) {
	f, id := onMemory(t)
	if _, err := f.ab.MemoryFeedback(f.sam, []bus.FeedbackItem{{MemoryID: id, Verdict: "INCORRECT"}}); err != nil {
		t.Fatal(err)
	}
	f.run(f.m.loadMemStats("dev-notes"))
	f.streamHas(t, "incorrect by Sam")
}

func TestPrunedMemoryShownDimmedAndLabeled(t *testing.T) {
	prev := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.ANSI)
	t.Cleanup(func() { lipgloss.SetColorProfile(prev) })
	f, id := onMemory(t)
	other := otherMemory(t, f, id)
	dimOpen, _, _ := strings.Cut(f.m.theme.Style(f.m.theme.Dim).Render("\x00"), "\x00")
	if dimOpen == "" || strings.Contains(f.m.renderStream(), dimOpen+"Reviewer checklist") {
		t.Fatalf("an unpruned row must not be dim: %q", f.m.renderStream())
	}
	rawExec(t, f, "UPDATE memory_access SET pruned_at=?, pruned_reason='noise' WHERE memory_id=?", time.Now().UnixMilli(), other)
	f.reloadMem(t)
	f.streamHas(t, "pruned (noise)")
	if !strings.Contains(f.m.renderStream(), dimOpen+"Reviewer checklist") {
		t.Fatalf("pruned row text lacks the dim color: %q", f.m.renderStream())
	}
	if n := strings.Count(ansi.Strip(f.m.renderStream()), "pruned ("); n != 1 {
		t.Fatalf("want exactly one pruned label, got %d", n)
	}
}

func (f *fixture) pruneMem(t *testing.T, id int64) {
	t.Helper()
	rawExec(t, f, "UPDATE memory_access SET pruned_at=?, pruned_reason='noise' WHERE memory_id=?", time.Now().UnixMilli(), id)
	f.run(f.m.loadMemStats("dev-notes"))
	f.streamHas(t, "pruned (noise)")
}

func (f *fixture) flagMem(t *testing.T, id int64) {
	t.Helper()
	if _, err := f.ab.MemoryFeedback(f.sam, []bus.FeedbackItem{{MemoryID: id, Verdict: "INCORRECT"}}); err != nil {
		t.Fatal(err)
	}
	f.run(f.m.loadMemStats("dev-notes"))
	f.streamHas(t, "incorrect by")
}

func TestRestoreKey(t *testing.T) {
	f, id := onMemory(t)
	f.key("R")
	if f.m.mode != modeNormal || !strings.Contains(f.m.toast, "restore: memory #") || !strings.Contains(f.m.toast, "is not pruned") || strings.Contains(ansi.Strip(f.m.View()), "restore memory #") {
		t.Fatalf("unpruned: mode=%v toast=%q", f.m.mode, f.m.toast)
	}
	f.pruneMem(t, id)
	f.key("R")
	if f.m.mode != modeConfirmMemory || !strings.Contains(ansi.Strip(f.m.View()), "restore memory #") {
		t.Fatalf("R: mode=%v view=%s", f.m.mode, f.m.View())
	}
	f.key("n")
	if f.m.mode != modeNormal {
		t.Fatalf("n: mode=%v", f.m.mode)
	}
	var at sql.NullInt64
	if err := rawDB(t, f.c.cfg).QueryRow("SELECT pruned_at FROM memory_access WHERE memory_id=?", id).Scan(&at); err != nil || !at.Valid {
		t.Fatalf("cancel restored the memory: pruned_at=%v err=%v", at, err)
	}
	if _, err := f.ab.GetMemory(f.sam, id); err == nil {
		t.Fatal("cancel restored the memory")
	}
	f.key("R")
	f.key("y")
	if f.m.mode != modeNormal {
		t.Fatalf("y: mode=%v", f.m.mode)
	}
	if _, err := f.ab.GetMemory(f.sam, id); err != nil {
		t.Fatalf("restore did not unprune: %v", err)
	}
	if !strings.Contains(f.m.toast, "restored memory #") {
		t.Fatalf("toast=%q", f.m.toast)
	}
	if strings.Contains(ansi.Strip(f.m.renderStream()), "pruned") {
		t.Fatalf("stream still pruned:\n%s", ansi.Strip(f.m.renderStream()))
	}
}

func TestClearFlagKey(t *testing.T) {
	f, id := onMemory(t)
	f.key("f")
	if f.m.mode != modeNormal || !strings.Contains(f.m.toast, "clear flag: memory #") || !strings.Contains(f.m.toast, "is not flagged incorrect") || strings.Contains(ansi.Strip(f.m.View()), "clear the incorrect flag") {
		t.Fatalf("unflagged: mode=%v toast=%q", f.m.mode, f.m.toast)
	}
	f.flagMem(t, id)
	incorrectAt := func() sql.NullInt64 {
		var at sql.NullInt64
		if err := rawDB(t, f.c.cfg).QueryRow("SELECT incorrect_at FROM memory_access WHERE memory_id=?", id).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}
	f.key("f")
	if f.m.mode != modeConfirmMemory || !strings.Contains(ansi.Strip(f.m.View()), "clear the incorrect flag on memory #") {
		t.Fatalf("f: mode=%v view=%s", f.m.mode, f.m.View())
	}
	f.key("n")
	if f.m.mode != modeNormal || !incorrectAt().Valid {
		t.Fatalf("n: mode=%v incorrect_at=%v", f.m.mode, incorrectAt())
	}
	f.key("f")
	f.key("y")
	if f.m.mode != modeNormal || incorrectAt().Valid {
		t.Fatalf("y: mode=%v incorrect_at=%v", f.m.mode, incorrectAt())
	}
	if strings.Contains(ansi.Strip(f.m.renderStream()), "incorrect") {
		t.Fatal("stream still shows the flag")
	}
}

func TestRestoreAndClearPromptWithoutLoadedStats(t *testing.T) {
	for _, key := range []string{"R", "f"} {
		f, _ := onMemory(t)
		delete(f.m.memStats, "dev-notes")
		f.key(key)
		if f.m.mode != modeConfirmMemory {
			t.Fatalf("%s: mode=%v toast=%q", key, f.m.mode, f.m.toast)
		}
	}
}

func TestRestoreConfirmAfterMemoryDeleted(t *testing.T) {
	f, id := onMemory(t)
	f.pruneMem(t, id)
	f.key("R")
	if f.m.mode != modeConfirmMemory {
		t.Fatalf("mode=%v", f.m.mode)
	}
	if err := f.ab.DeleteMemoryAny(f.sam, id); err != nil {
		t.Fatal(err)
	}
	f.key("y")
	if f.m.mode != modeNormal || !strings.HasPrefix(f.m.toast, "restore:") {
		t.Fatalf("mode=%v toast=%q", f.m.mode, f.m.toast)
	}
}

func TestRestoreAndClearDeniedByHookToast(t *testing.T) {
	cfg := testConfig(t)
	cfg.InspectionCommand = []string{hookScriptTUI(t, `if grep -q -e restore_memory -e clear_memory_incorrect; then
  echo '{"allow": false, "reason": "no way"}'
else
  echo '{"allow": true}'
fi
`)}
	f, id := onMemoryWith(t, cfg)
	f.pruneMem(t, id)
	f.key("R")
	f.key("y")
	if !strings.Contains(f.m.toast, "rejected by inspection hook") {
		t.Fatalf("restore toast=%q", f.m.toast)
	}
	if _, err := f.ab.GetMemory(f.sam, id); err == nil {
		t.Fatal("denied restore unpruned the memory")
	}
	f2, id2 := onMemoryWith(t, cfg)
	f2.flagMem(t, id2)
	f2.key("f")
	f2.key("y")
	if !strings.Contains(f2.m.toast, "rejected by inspection hook") {
		t.Fatalf("clear toast=%q", f2.m.toast)
	}
	var at sql.NullInt64
	if err := rawDB(t, f2.c.cfg).QueryRow("SELECT incorrect_at FROM memory_access WHERE memory_id=?", id2).Scan(&at); err != nil || !at.Valid {
		t.Fatalf("denied clear removed the flag: %v err=%v", at, err)
	}
}

// hookScriptTUI writes an inspection hook script (skipped on Windows).
func hookScriptTUI(t *testing.T, body string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("inspection command fixtures are /bin/sh scripts")
	}
	p := filepath.Join(t.TempDir(), "hook.sh")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0o700); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestDeleteMemoryKeyConfirms(t *testing.T) {
	for _, pruned := range []bool{false, true} {
		f, id := onMemory(t)
		if pruned {
			rawExec(t, f, "UPDATE memory_access SET pruned_at=?, pruned_reason='noise' WHERE memory_id=?", time.Now().UnixMilli(), id)
			f.run(f.m.loadMemStats("dev-notes"))
		}
		f.key("x")
		if f.m.mode != modeConfirmMemory || !strings.Contains(f.m.View(), "PERMANENTLY") || !strings.Contains(ansi.Strip(f.m.View()), `"Release v3"`) {
			t.Fatalf("x: mode=%v view=%s", f.m.mode, f.m.View())
		}
		f.key("n")
		if f.m.mode != modeNormal {
			t.Fatalf("n: mode=%v", f.m.mode)
		}
		if !pruned {
			if _, err := f.ab.GetMemory(f.sam, id); err != nil {
				t.Fatalf("cancel deleted the memory: %v", err)
			}
		}
		f.key("x")
		f.key("y")
		if f.m.mode != modeNormal {
			t.Fatalf("y: mode=%v", f.m.mode)
		}
		if _, err := f.ab.GetMemory(f.sam, id); err == nil {
			t.Fatal("memory survived the delete")
		}
		for _, r := range f.m.rows("dev-notes") {
			if r.msg.MemoryID != nil && *r.msg.MemoryID == id {
				t.Fatalf("row of the deleted memory remains: %+v", r.msg)
			}
		}
		var n int
		if err := rawDB(t, f.c.cfg).QueryRow("SELECT COUNT(*) FROM messages WHERE memory_id=? AND tombstone=0", id).Scan(&n); err != nil || n != 0 {
			t.Fatalf("live rows=%d err=%v", n, err)
		}
		if !strings.Contains(f.m.toast, "deleted memory #") {
			t.Fatalf("toast=%q", f.m.toast)
		}
	}
}

func TestMemoryKeysIgnoredOffMemoryRows(t *testing.T) {
	f := newFixture(t)
	a := f.agentSend(t, "dev", "hello")
	f.key("esc")
	f.run(f.m.loadHistory("dev", nil))
	for i, c := range f.m.channels {
		if c.Name == "dev" {
			f.run(f.m.selectChannel(i))
		}
	}
	f.m.placeCursor(a.Seq)
	for _, k := range []string{"x", "R", "f"} {
		f.key(k)
		if f.m.mode != modeNormal || f.m.toast != "" {
			t.Fatalf("%s on a chat row: mode=%v toast=%q", k, f.m.mode, f.m.toast)
		}
	}
	f.m.cursor = -1
	for _, k := range []string{"x", "R", "f"} {
		f.key(k)
		if f.m.mode != modeNormal {
			t.Fatalf("%s with no cursor: mode=%v", k, f.m.mode)
		}
	}

	// A task-list pane and a tag pane hold no memory rows either.
	if _, err := f.ab.CreateChannel(f.sam, "tasks/work", "memory"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.ab.TaskCreate(f.sam, bus.TaskCreateInput{Channel: "tasks/work", Subject: "a"}); err != nil {
		t.Fatal(err)
	}
	f.run(f.m.statusCmd())
	f.key("esc")
	f.selectTaskChannel(t, "tasks/work")
	f.key("tab")
	for _, k := range []string{"x", "R", "f"} {
		f.key(k)
		if f.m.mode != modeNormal || f.m.toast != "" {
			t.Fatalf("%s in a task list: mode=%v toast=%q", k, f.m.mode, f.m.toast)
		}
	}
	// A tag pane lists tagged memories from memory channels; its rows carry
	// memory ids but the pane is read-only.
	if _, err := f.ab.Send(f.sam, bus.SendInput{Channel: "dev-notes", Content: "tagged memory", Tags: []string{"docs"}}); err != nil {
		t.Fatal(err)
	}
	f.followTags(t, []string{"docs"})
	f.key("esc")
	for downs := 0; !isTagPane(f.m.selName()); downs++ {
		if downs > len(f.m.railPositions()) {
			t.Fatalf("down never reached the tag set, at %q", f.m.selName())
		}
		f.key("down")
	}
	f.run(f.m.loadHistory("dev-notes", nil))
	f.m.refreshStream()
	f.key("tab")
	if r, ok := f.m.cursorRow(); !ok || r.msg.MemoryID == nil {
		t.Fatalf("setup: tag pane cursor not on a memory row: %+v", r)
	}
	for _, k := range []string{"x", "R", "f"} {
		f.key(k)
		if f.m.mode != modeNormal || f.m.toast != "" {
			t.Fatalf("%s in a tag pane: mode=%v toast=%q", k, f.m.mode, f.m.toast)
		}
	}
}

func TestMemTitleCutsByColumns(t *testing.T) {
	wide := memTitle(bus.Message{Subject: strings.Repeat("世", 30)})
	if w := lipgloss.Width(wide); w > 40 {
		t.Fatalf("wide title is %d columns: %q", w, wide)
	}
	cut41 := memTitle(bus.Message{Subject: strings.Repeat("a", 41)})
	if lipgloss.Width(cut41) != 40 || !strings.HasSuffix(cut41, "…") {
		t.Fatalf("41 letters: %q", cut41)
	}
	same := strings.Repeat("a", 40)
	if got := memTitle(bus.Message{Subject: same}); got != same {
		t.Fatalf("40 letters changed: %q", got)
	}
}

// An unrecognized action must not run a delete or do nothing quietly: the
// zero value is invalid, and an unknown one toasts and leaves the prompt.
func TestConfirmMemoryRejectsUnknownAction(t *testing.T) {
	if memAction(0) == memDelete {
		t.Fatal("the zero memAction must not mean delete")
	}
	f, id := onMemory(t)
	for _, a := range []memAction{0, 99} {
		f.m.confirmMem.id, f.m.confirmMem.ch, f.m.confirmMem.action = id, "dev-notes", a
		f.m.mode = modeConfirmMemory
		f.m.toast = ""
		f.key("y")
		if f.m.mode != modeNormal || !strings.Contains(f.m.toast, "unknown") {
			t.Fatalf("action %d: mode=%v toast=%q", a, f.m.mode, f.m.toast)
		}
		if _, err := f.ab.GetMemory(f.sam, id); err != nil {
			t.Fatalf("action %d deleted the memory: %v", a, err)
		}
	}
}

// The state markers precede the counts, so a narrow pane keeps them.
func TestMemoryHeaderKeepsStateWhenNarrow(t *testing.T) {
	f, id := onMemory(t)
	if _, err := f.ab.MemoryFeedback(f.sam, []bus.FeedbackItem{{MemoryID: id, Verdict: "INCORRECT"}}); err != nil {
		t.Fatal(err)
	}
	rawExec(t, f, "UPDATE memory_access SET pruned_at=?, pruned_reason='noise' WHERE memory_id=?", time.Now().UnixMilli(), id)
	f.run(f.m.loadMemStats("dev-notes"))
	f.m.width = 70
	f.m.layout()
	f.m.refreshStream()
	f.streamHas(t, "pruned (")
	for _, l := range strings.Split(ansi.Strip(f.m.renderStream()), "\n") {
		if strings.Contains(l, "pruned (") && strings.Contains(l, "served") {
			t.Fatalf("pane not narrow enough to truncate the counts: %q", l)
		}
	}
}

// A custom icon_map override of memory_pruned shows in the header.
func TestMemoryPrunedIconOverride(t *testing.T) {
	t.Cleanup(func() { setIcons(emojiIcons) })
	f, id := onMemory(t)
	rawExec(t, f, "UPDATE memory_access SET pruned_at=?, pruned_reason='noise' WHERE memory_id=?", time.Now().UnixMilli(), id)
	cfg := config.Default()
	cfg.IconMap = map[string]string{"memory_pruned": "Z"}
	var warn strings.Builder
	LoadIcons(cfg, &warn)
	if warn.Len() != 0 {
		t.Fatalf("warn=%q", warn.String())
	}
	f.run(f.m.loadMemStats("dev-notes"))
	f.streamHas(t, "Z  pruned (noise)")
}

// press feeds one key through Update without running the returned command,
// so a test can see what Update itself does and what it hands back.
func (f *fixture) press(k string) tea.Cmd {
	next, cmd := f.m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(k)})
	f.m = next.(Model)
	return cmd
}

// hookMarkerScript logs each inspected tool name to a file it returns, and
// allows everything.
func hookMarkerScript(t *testing.T) (cmd, marker string) {
	t.Helper()
	marker = filepath.Join(t.TempDir(), "calls")
	return hookScriptTUI(t, `cat >> '`+marker+`'
echo >> '`+marker+`'
echo '{"allow": true}'
`), marker
}

func hookCalls(t *testing.T, marker, tool string) int {
	t.Helper()
	b, err := os.ReadFile(marker)
	if err != nil {
		if os.IsNotExist(err) {
			return 0
		}
		t.Fatal(err)
	}
	return strings.Count(string(b), tool)
}

// ADR 0013 decision 9: with stats loaded, R on a memory that is not pruned
// and f on one that is not flagged toast at once, with no prompt, no bus
// call and so no inspection hook.
func TestRestoreAndClearEarlyReturnMakesNoBusCall(t *testing.T) {
	cfg := testConfig(t)
	hook, marker := hookMarkerScript(t)
	cfg.InspectionCommand = []string{hook}
	f, id := onMemoryWith(t, cfg)
	f.run(f.m.loadMemStats("dev-notes"))
	for _, tc := range []struct{ key, tool string }{{"R", "restore_memory"}, {"f", "clear_memory_incorrect"}} {
		cmd := f.press(tc.key)
		if cmd != nil {
			f.run(cmd)
		}
		if f.m.mode != modeNormal || f.m.memBusy || f.m.toast == "" {
			t.Fatalf("%s: mode=%v busy=%v toast=%q", tc.key, f.m.mode, f.m.memBusy, f.m.toast)
		}
		f.key("y") // there is no prompt to answer
		if n := hookCalls(t, marker, tc.tool); n != 0 {
			t.Fatalf("%s reached the bus: %d hook calls", tc.key, n)
		}
	}
	if _, err := f.ab.GetMemory(f.sam, id); err != nil {
		t.Fatal(err)
	}
}

// Stats say pruned but the bus disagrees by the time y lands: the bus's
// refusal reaches the toast and nothing else changes.
func TestRestoreWithStaleStatsShowsBusError(t *testing.T) {
	f, id := onMemory(t)
	f.pruneMem(t, id)
	f.key("R")
	if f.m.mode != modeConfirmMemory {
		t.Fatalf("mode=%v", f.m.mode)
	}
	rawExec(t, f, "UPDATE memory_access SET pruned_at=NULL, pruned_reason=NULL WHERE memory_id=?", id)
	f.key("y")
	if f.m.mode != modeNormal || !strings.HasPrefix(f.m.toast, "restore:") || strings.Contains(f.m.toast, "restored memory") {
		t.Fatalf("mode=%v toast=%q", f.m.mode, f.m.toast)
	}
	if _, err := f.ab.GetMemory(f.sam, id); err != nil {
		t.Fatalf("memory not live: %v", err)
	}
}

// The f variant of TestRestoreConfirmAfterMemoryDeleted.
func TestClearFlagConfirmAfterMemoryDeleted(t *testing.T) {
	f, id := onMemory(t)
	f.flagMem(t, id)
	f.key("f")
	if f.m.mode != modeConfirmMemory {
		t.Fatalf("mode=%v", f.m.mode)
	}
	if err := f.ab.DeleteMemoryAny(f.sam, id); err != nil {
		t.Fatal(err)
	}
	f.key("y")
	if f.m.mode != modeNormal || !strings.HasPrefix(f.m.toast, "clear flag:") {
		t.Fatalf("mode=%v toast=%q", f.m.mode, f.m.toast)
	}
}

// The delete prompt is only for memDelete; an unknown action renders a
// neutral line that never says delete.
func TestConfirmMemoryLineByAction(t *testing.T) {
	f, id := onMemory(t)
	f.m.confirmMem.id, f.m.confirmMem.ch, f.m.confirmMem.title = id, "dev-notes", "T"
	for _, tc := range []struct {
		a    memAction
		want string
		not  string
	}{
		{memDelete, "PERMANENTLY", ""},
		{memRestore, "restore memory #", "PERMANENTLY"},
		{memClearFlag, "clear the incorrect flag", "PERMANENTLY"},
		{memActionNone, "unknown memory action", "PERMANENTLY"},
		{memAction(99), "unknown memory action", "PERMANENTLY"},
	} {
		f.m.confirmMem.action = tc.a
		got := ansi.Strip(f.m.confirmMemoryLine())
		if !strings.Contains(got, tc.want) || (tc.not != "" && strings.Contains(got, tc.not)) || (tc.a != memDelete && strings.Contains(got, "delete")) {
			t.Fatalf("action %d: %q", tc.a, got)
		}
	}
}

// A memory channel literally named "tags:..." is legal; R, f and x must stay
// off its rows. The isTagPane guard in cursorMemory is redundant here (the
// cursor row lookup already fails for that name), so this pins the outcome
// and cannot mutation-test the guard itself.
func TestCursorMemoryRefusesTagPaneNamedChannel(t *testing.T) {
	f := newFixture(t)
	if _, err := f.ab.CreateChannel(f.sam, "tags:docs", "memory"); err != nil {
		t.Fatal(err)
	}
	msg := f.agentSend(t, "tags:docs", "lookalike")
	f.key("esc")
	f.run(f.m.statusCmd())
	f.moveTo(t, "tags:docs")
	f.run(f.m.loadHistory("tags:docs", nil))
	f.m.placeCursor(msg.Seq)
	if !f.m.memoryChannel("tags:docs") {
		t.Fatal("setup: not a memory channel")
	}
	if _, ok := f.m.cursorMemory(); ok {
		t.Fatal("cursorMemory accepted a channel named like a tag pane")
	}
}

// Update must hand the bus call (and so the inspection hook) to a command
// instead of running it inline, and ignore further memory keys until the
// result is applied.
func TestMemoryActionRunsOffTheUpdateLoop(t *testing.T) {
	for _, tc := range []struct {
		name, key, tool string
		setup           func(*fixture, *testing.T, int64)
		done            func(*testing.T, *fixture, int64)
	}{
		{"restore", "R", "restore_memory", (*fixture).pruneMem, func(t *testing.T, f *fixture, id int64) {
			if _, err := f.ab.GetMemory(f.sam, id); err != nil {
				t.Fatalf("restore not applied: %v", err)
			}
		}},
		{"clear flag", "f", "clear_memory_incorrect", (*fixture).flagMem, func(t *testing.T, f *fixture, id int64) {
			if strings.Contains(ansi.Strip(f.m.renderStream()), "incorrect by") {
				t.Fatal("flag still shown")
			}
		}},
		{"delete", "x", "delete_memory", func(*fixture, *testing.T, int64) {}, func(t *testing.T, f *fixture, id int64) {
			if _, err := f.ab.GetMemory(f.sam, id); err == nil {
				t.Fatal("memory survived the delete")
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			release := filepath.Join(t.TempDir(), "release")
			cfg := testConfig(t)
			cfg.InspectionCommand = []string{hookScriptTUI(t, `in=$(cat)
case "$in" in *`+tc.tool+`*)
  i=0
  while [ ! -f '`+release+`' ] && [ $i -lt 200 ]; do sleep 0.05; i=$((i+1)); done ;;
esac
echo '{"allow": true}'
`)}
			f, id := onMemoryWith(t, cfg)
			tc.setup(f, t, id)
			f.key(tc.key)
			if f.m.mode != modeConfirmMemory {
				t.Fatalf("mode=%v", f.m.mode)
			}
			start := time.Now()
			cmd := f.press("y")
			if d := time.Since(start); d > 2*time.Second {
				t.Fatalf("Update blocked %v on the hook", d)
			}
			if cmd == nil || f.m.mode != modeNormal || !f.m.memBusy {
				t.Fatalf("cmd=%v mode=%v busy=%v", cmd != nil, f.m.mode, f.m.memBusy)
			}
			// Another memory key while one is pending is refused, not queued.
			if again := f.press(tc.key); again != nil && f.m.mode == modeConfirmMemory {
				t.Fatal("a second action opened a prompt while one was pending")
			}
			if f.m.mode != modeNormal || !strings.Contains(f.m.toast, "still running") {
				t.Fatalf("mode=%v toast=%q", f.m.mode, f.m.toast)
			}
			done := make(chan tea.Msg, 1)
			go func() { done <- cmd() }()
			select {
			case <-done:
				t.Fatal("the command finished before the hook was released")
			case <-time.After(200 * time.Millisecond):
			}
			if err := os.WriteFile(release, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			var res tea.Msg
			select {
			case res = <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("the command never finished")
			}
			if _, ok := res.(memActionMsg); !ok {
				t.Fatalf("result %T", res)
			}
			f.send(res)
			if f.m.memBusy {
				t.Fatal("still busy after the result")
			}
			tc.done(t, f, id)
			if !strings.Contains(f.m.toast, "memory #") || strings.Contains(f.m.toast, "still running") {
				t.Fatalf("toast=%q", f.m.toast)
			}
		})
	}
}

// The delete result lands after the user moved to a task list: the cursor
// there must keep pointing at its task (the clamp once used the message rows
// of the selected pane, which are empty for a task list, and set -1).
func TestMemoryDeleteResultKeepsCursorOnOtherPane(t *testing.T) {
	f, id := onMemory(t)
	if _, err := f.ab.CreateChannel(f.sam, "tasks/work", "memory"); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"a", "b", "c"} {
		if _, err := f.ab.TaskCreate(f.sam, bus.TaskCreateInput{Channel: "tasks/work", Subject: s}); err != nil {
			t.Fatal(err)
		}
	}
	f.key("x")
	cmd := f.press("y")
	if cmd == nil || !f.m.memBusy {
		t.Fatal("setup: delete not pending")
	}
	f.key("esc")
	f.run(f.m.statusCmd())
	f.moveTo(t, "tasks/work")
	f.key("tab")
	f.key("down")
	want := f.m.cursor
	task, ok := f.m.cursorTask()
	if !ok || want < 0 {
		t.Fatalf("setup: cursor=%d ok=%v", want, ok)
	}
	f.send(cmd())
	if f.m.cursor != want {
		t.Fatalf("cursor moved from %d to %d", want, f.m.cursor)
	}
	if got, ok := f.m.cursorTask(); !ok || got.ID != task.ID {
		t.Fatalf("cursor task %v ok=%v, want %d", got.ID, ok, task.ID)
	}
	if _, err := f.ab.GetMemory(f.sam, id); err == nil {
		t.Fatal("memory not deleted")
	}
}

// y on an unknown memory action runs nothing: no command, not busy, a toast.
func TestConfirmYOnUnknownMemoryActionIsRefused(t *testing.T) {
	for _, a := range []memAction{memActionNone, memAction(99)} {
		f, id := onMemory(t)
		f.m.confirmMem.id, f.m.confirmMem.ch, f.m.confirmMem.title, f.m.confirmMem.action = id, "dev-notes", "T", a
		f.m.mode = modeConfirmMemory
		cmd := f.press("y")
		if f.m.memBusy || f.m.mode != modeNormal {
			t.Fatalf("action %d: busy=%v mode=%v", a, f.m.memBusy, f.m.mode)
		}
		if cmd != nil {
			if _, isAct := cmd().(memActionMsg); isAct {
				t.Fatalf("action %d ran a bus call", a)
			}
		}
		if !strings.Contains(f.m.toast, "unknown memory action") {
			t.Fatalf("action %d: toast=%q", a, f.m.toast)
		}
		if _, err := f.ab.GetMemory(f.sam, id); err != nil {
			t.Fatalf("action %d touched the memory: %v", a, err)
		}
	}
}

// Quitting while a memory action runs is refused once (toast), then allowed.
func TestQuitWhileMemoryActionPendingWarnsOnce(t *testing.T) {
	for _, k := range []string{"q", "ctrl+c"} {
		f, _ := onMemory(t)
		f.m.memBusy = true
		press := func() tea.Msg {
			var msg tea.KeyMsg
			if k == "ctrl+c" {
				msg = tea.KeyMsg{Type: tea.KeyCtrlC}
			} else {
				msg = tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(k)}
			}
			next, cmd := f.m.Update(msg)
			f.m = next.(Model)
			if cmd == nil {
				return nil
			}
			return cmd()
		}
		if _, quit := press().(tea.QuitMsg); quit {
			t.Fatalf("%s quit at once with an action pending", k)
		}
		if !strings.Contains(f.m.toast, "still running") {
			t.Fatalf("%s: toast=%q", k, f.m.toast)
		}
		if _, quit := press().(tea.QuitMsg); !quit {
			t.Fatalf("%s: second quit refused", k)
		}
	}
	f, _ := onMemory(t)
	if cmd := f.press("q"); cmd == nil {
		t.Fatal("idle q did not quit")
	} else if _, ok := cmd().(tea.QuitMsg); !ok {
		t.Fatal("idle q did not quit")
	}
}
