package tui

import (
	"strconv"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
	"github.com/ericfitz/agentbus/internal/bus"
)

// ownedTask has the agent create a task in ch and assign it to the human.
func (f *fixture) ownedTask(t *testing.T, ch, subject, desc string) bus.Task {
	t.Helper()
	tk, err := f.ab.TaskCreate(f.sam, bus.TaskCreateInput{Channel: ch, Subject: subject, Description: desc})
	if err != nil {
		t.Fatal(err)
	}
	owner := f.c.as
	if _, err := f.ab.TaskUpdate(f.sam, bus.TaskPatch{ID: tk.ID, Owner: &owner}); err != nil {
		t.Fatal(err)
	}
	return tk
}

// waitingFixture has two lists, each holding tasks assigned to the human.
func waitingFixture(t *testing.T) (f *fixture, a1, a2, b1 bus.Task) {
	t.Helper()
	f = newFixture(t)
	for _, ch := range []string{"tasks/alpha", "tasks/beta"} {
		if _, err := f.ab.CreateChannel(f.sam, ch, "memory"); err != nil {
			t.Fatal(err)
		}
	}
	b1 = f.ownedTask(t, "tasks/beta", "sign the build", "")
	a1 = f.ownedTask(t, "tasks/alpha", "approve the push", "run: git push origin main")
	a2 = f.ownedTask(t, "tasks/alpha", "plug in the board", "")
	f.run(f.m.statusCmd())
	f.key("esc")
	return f, a1, a2, b1
}

func (f *fixture) screen() string { return ansi.Strip(f.m.View()) }

// inOrder reports whether each of want appears in s after the one before it.
func inOrder(s string, want ...string) bool {
	for _, w := range want {
		i := strings.Index(s, w)
		if i < 0 {
			return false
		}
		s = s[i+len(w):]
	}
	return true
}

func TestWaitingListsOwnedTasksByList(t *testing.T) {
	f, _, _, _ := waitingFixture(t)
	f.key("w")
	if f.m.mode != modeWaiting {
		t.Fatalf("w opens the view, mode=%v", f.m.mode)
	}
	if s := f.screen(); !inOrder(s, "tasks/alpha", "approve the push", "plug in the board", "tasks/beta", "sign the build") {
		t.Errorf("view:\n%s", s)
	}
	for _, k := range []string{"esc", "w"} {
		f.key(k)
		if f.m.mode != modeNormal {
			t.Fatalf("%s closes", k)
		}
		f.key("w")
	}
}

func TestWaitingShowsAndHidesDescription(t *testing.T) {
	f, _, _, _ := waitingFixture(t)
	f.key("w")
	if strings.Contains(f.screen(), "git push") {
		t.Fatal("description shown before →")
	}
	f.key("right")
	if !strings.Contains(f.screen(), "run: git push origin main") {
		t.Errorf("→:\n%s", f.screen())
	}
	f.key("left")
	if strings.Contains(f.screen(), "git push") {
		t.Errorf("←:\n%s", f.screen())
	}
}

func TestWaitingLongListAndDescriptionStayReachable(t *testing.T) {
	f, _, _, _ := waitingFixture(t)
	var long []string
	for i := range 40 {
		long = append(long, "step "+strconv.Itoa(i)+".")
	}
	f.ownedTask(t, "tasks/beta", "long one", strings.Join(long, "\n"))
	f.send(tea.WindowSizeMsg{Width: 80, Height: 14})
	f.key("w")
	for range 3 {
		f.key("down")
	}
	if !strings.Contains(f.screen(), "long one") {
		t.Fatalf("cursor row not in view:\n%s", f.screen())
	}
	f.key("right")
	seen := f.screen()
	for range 45 {
		f.key("down")
		seen += f.screen()
	}
	for _, l := range long {
		if !strings.Contains(seen, l) {
			t.Fatalf("%q never shown", l)
		}
	}
	for range 45 {
		f.key("up")
	}
	if s := f.screen(); !inOrder(s, "tasks/alpha", "approve the push") {
		t.Errorf("top not reachable:\n%s", s)
	}
}

func TestWaitingSpaceAsksThenCompletes(t *testing.T) {
	f, a1, a2, _ := waitingFixture(t)
	f.key("w")
	f.key(" ")
	ask := "mark task " + itoa(a1.ID) + " completed? y/n"
	if !strings.Contains(f.screen(), ask) {
		t.Fatalf("no question:\n%s", f.screen())
	}
	f.key("n")
	if got := f.task(t, a1.ID); got.Status != "pending" || strings.Contains(f.screen(), ask) {
		t.Fatalf("n changes nothing: %+v\n%s", got, f.screen())
	}
	f.key("down")
	f.key(" ")
	f.key("y")
	if got := f.task(t, a2.ID); got.Status != "completed" {
		t.Fatalf("y completes: %+v", got)
	}
	if s := f.screen(); strings.Contains(s, "plug in the board") || !strings.Contains(s, "approve the push") {
		t.Errorf("completed task stays:\n%s", s)
	}
}

func TestWaitingKeepsTaskAndDraftAcrossRefresh(t *testing.T) {
	f := newFixture(t)
	ts := f.openTasks(t, "drafted", "waiting")
	owner := f.c.as
	if _, err := f.ab.TaskUpdate(f.sam, bus.TaskPatch{ID: ts[1].ID, Owner: &owner}); err != nil {
		t.Fatal(err)
	}
	f.run(f.m.loadTasks("tasks/work"))
	f.key("up")
	f.key(" ") // draft on the first task
	draft := f.m.draft
	if draft.id != ts[0].ID {
		t.Fatalf("draft %+v", draft)
	}
	f.key("w")
	f.key(" ")
	// A new row sorts ahead of the one asked about.
	if _, err := f.ab.CreateChannel(f.sam, "tasks/aaa", "memory"); err != nil {
		t.Fatal(err)
	}
	f.ownedTask(t, "tasks/aaa", "newer", "")
	f.send(statusTickMsg{})
	f.key("y")
	if got := f.task(t, ts[1].ID); got.Status != "completed" {
		t.Fatalf("the asked task is completed: %+v", got)
	}
	if f.m.draft != draft || f.task(t, ts[0].ID).Status != "pending" {
		t.Errorf("draft %+v, want %+v unsaved", f.m.draft, draft)
	}
}

func TestWaitingEnterGoesToTheTask(t *testing.T) {
	f, _, _, b1 := waitingFixture(t)
	f.key("w")
	f.key("down")
	f.key("down")
	f.key("enter")
	if f.m.mode != modeNormal || f.m.selName() != "tasks/beta" {
		t.Fatalf("mode=%v channel=%q", f.m.mode, f.m.selName())
	}
	if tk, ok := f.m.cursorTask(); !ok || tk.ID != b1.ID {
		t.Errorf("cursor %+v %v", tk, ok)
	}
}

func TestWaitingEmpty(t *testing.T) {
	f := newFixture(t)
	f.key("esc")
	f.key("w")
	f.key(" ")
	f.key("enter")
	if !strings.Contains(f.screen(), "nothing is waiting on you") {
		t.Errorf("view:\n%s", f.screen())
	}
}

func TestWaitingDeletedTaskToastsAndDrops(t *testing.T) {
	f, a1, _, _ := waitingFixture(t)
	f.key("w")
	if _, err := f.ab.TaskUpdate(f.sam, bus.TaskPatch{ID: a1.ID, Delete: true, Force: true}); err != nil {
		t.Fatal(err)
	}
	f.key(" ")
	f.key("y")
	if f.m.toast == "" {
		t.Error("no toast")
	}
	f.send(statusTickMsg{})
	if strings.Contains(f.screen(), "approve the push") {
		t.Errorf("row stays:\n%s", f.screen())
	}
}

func TestWaitingDescriptionSaysWhoUpdated(t *testing.T) {
	f, _, _, _ := waitingFixture(t)
	f.key("w")
	f.key("right")
	if s := f.screen(); !inOrder(s, "git push origin main", "updated by Sam", "plug in the board") {
		t.Errorf("view:\n%s", s)
	}
}

// agentbus tui --as <other> still shows what agents assign to tui_name.
func TestWaitingIncludesTheConfiguredName(t *testing.T) {
	f, _, _, _ := waitingFixture(t)
	f.c.cfg.TUIName = f.sam
	if _, err := f.ab.TaskCreate(f.sam, bus.TaskCreateInput{Channel: "tasks/beta", Subject: "for the configured name", Claim: true}); err != nil {
		t.Fatal(err)
	}
	f.key("w")
	if s := f.screen(); !inOrder(s, "approve the push", "sign the build", "for the configured name") {
		t.Errorf("view:\n%s", s)
	}
}

// The human's own in-progress task, held by a second agentbus TUI under
// tui_name, can still be marked done from this one.
func TestWaitingCompletesInProgressTaskOfTheConfiguredName(t *testing.T) {
	f, _, _, _ := waitingFixture(t)
	f.c.cfg.TUIName = f.sam
	if _, err := f.ab.CreateChannel(f.sam, "tasks/aaa", "memory"); err != nil {
		t.Fatal(err)
	}
	tk, err := f.ab.TaskCreate(f.sam, bus.TaskCreateInput{Channel: "tasks/aaa", Subject: "in progress", Claim: true})
	if err != nil {
		t.Fatal(err)
	}
	f.key("w")
	f.key(" ")
	f.key("y")
	if got := f.task(t, tk.ID); got.Status != "completed" {
		t.Fatalf("not completed: %+v, toast %q", got, f.m.toast)
	}
}
