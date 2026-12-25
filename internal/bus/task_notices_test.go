package bus

import (
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"
)

// taskNotices reads dm/<as> and returns the bus's task notices in it.
func taskNotices(t *testing.T, b *Bus, as string) []Message {
	t.Helper()
	r, err := b.Receive(as, ReceiveInput{})
	if err != nil {
		t.Fatal(err)
	}
	var out []Message
	for _, m := range r.Messages {
		if m.Sender == TaskSenderName || m.Type == TaskAssignedType {
			if m.Sender != TaskSenderName || m.Type != TaskAssignedType || m.Channel != DMChannel(as) {
				t.Fatalf("notice = %+v", m)
			}
			out = append(out, m)
		}
	}
	return out
}

func update(t *testing.T, b *Bus, as string, p TaskPatch) {
	t.Helper()
	if _, err := b.TaskUpdate(as, p); err != nil {
		t.Fatal(err)
	}
}

func TestTaskNotices(t *testing.T) {
	const kimList = agentListPrefix + "Kim"
	str := func(s string) *string { return &s }
	cases := []struct {
		name     string
		list     string
		standing bool
		writes   func(t *testing.T, b *Bus, list string)
		kim      int
	}{
		{"assigned in an ordinary list", "tasks/work", false, func(t *testing.T, b *Bus, list string) {
			tk := mustCreate(t, b, TaskCreateInput{Channel: list, Subject: "s"})
			update(t, b, "Sam", TaskPatch{ID: tk.ID, Owner: str("Kim")})
		}, 1},
		{"created in Kim's standing list", kimList, true, func(t *testing.T, b *Bus, list string) {
			mustCreate(t, b, TaskCreateInput{Channel: list, Subject: "s"})
		}, 1},
		{"created in a non-standing list of that name", kimList, false, func(t *testing.T, b *Bus, list string) {
			mustCreate(t, b, TaskCreateInput{Channel: list, Subject: "s"})
		}, 0},
		{"reopened in Kim's standing list", kimList, true, func(t *testing.T, b *Bus, list string) {
			tk := mustCreate(t, b, TaskCreateInput{Channel: list, Subject: "s"})
			update(t, b, "Kim", TaskPatch{ID: tk.ID, Status: str("completed"), Result: "done"})
			update(t, b, "Sam", TaskPatch{ID: tk.ID, Status: str("pending")})
		}, 2}, // created, then reopened
		{"Kim creates and claims in her own list", kimList, true, func(t *testing.T, b *Bus, list string) {
			tk, err := b.TaskCreate("Kim", TaskCreateInput{Channel: list, Subject: "s"})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := b.TaskClaim("Kim", tk.ID, 0, ""); err != nil {
				t.Fatal(err)
			}
		}, 0},
		{"edit and completion of Kim's task", kimList, true, func(t *testing.T, b *Bus, list string) {
			tk, err := b.TaskCreate("Kim", TaskCreateInput{Channel: list, Subject: "s"})
			if err != nil {
				t.Fatal(err)
			}
			update(t, b, "Sam", TaskPatch{ID: tk.ID, Description: str("more")})
			update(t, b, "Sam", TaskPatch{ID: tk.ID, Status: str("completed"), Result: "done"})
		}, 0},
		{"keyed retry of an assignment", "tasks/work", false, func(t *testing.T, b *Bus, list string) {
			tk := mustCreate(t, b, TaskCreateInput{Channel: list, Subject: "s"})
			p := TaskPatch{ID: tk.ID, Owner: str("Kim"), IdempotencyKey: "k"}
			update(t, b, "Sam", p)
			update(t, b, "Sam", p)
		}, 1},
		{"created and claimed by Sam in Kim's list, then released", kimList, true, func(t *testing.T, b *Bus, list string) {
			tk := mustCreate(t, b, TaskCreateInput{Channel: list, Subject: "s", Claim: true})
			if got := taskNotices(t, b, "Kim"); len(got) != 0 {
				t.Fatalf("Sam's own task was announced to Kim: %+v", got)
			}
			if _, err := b.TaskRelease("Sam", tk.ID, ""); err != nil {
				t.Fatal(err)
			}
		}, 1},
		{"assigned to the human", "tasks/work", false, func(t *testing.T, b *Bus, list string) {
			tk := mustCreate(t, b, TaskCreateInput{Channel: list, Subject: "s"})
			update(t, b, "Sam", TaskPatch{ID: tk.ID, Owner: str("Human")})
		}, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			b := newTestBus(t)
			b.cfg.TUIName = "Human"
			for _, n := range []string{"Sam", "Kim", "Human"} {
				reg(t, b, n)
			}
			var err error
			if c.standing {
				_, err = b.CreateStandingList("Sam", c.list, "")
			} else {
				_, err = b.CreateChannel("Sam", c.list, "memory")
			}
			if err != nil {
				t.Fatal(err)
			}
			c.writes(t, b, c.list)
			if got := taskNotices(t, b, "Kim"); len(got) != c.kim {
				t.Fatalf("Kim got %d notices, want %d: %+v", len(got), c.kim, got)
			}
			for _, n := range []string{"Sam", "Human"} {
				if got := taskNotices(t, b, n); len(got) != 0 {
					t.Fatalf("%s got notices: %+v", n, got)
				}
			}
		})
	}
}

func TestTaskNoticeContent(t *testing.T) {
	b := newTestBus(t)
	reg(t, b, "Sam")
	reg(t, b, "Kim")
	_, _ = b.CreateChannel("Sam", "tasks/work", "memory")
	long := strings.Repeat("x", 200) // alone as long as a whole notice subject may be
	tk := mustCreate(t, b, TaskCreateInput{Subject: long})
	owner := "Kim"
	update(t, b, "Sam", TaskPatch{ID: tk.ID, Owner: &owner})
	got := taskNotices(t, b, "Kim")
	if len(got) != 1 {
		t.Fatalf("notices = %+v", got)
	}
	m, id := got[0], strconv.FormatInt(tk.ID, 10)
	if !strings.HasPrefix(m.Subject, "Task "+id+" is yours: xx") || utf8.RuneCountInString(m.Subject) > maxSubjectRunes {
		t.Fatalf("subject = %q", m.Subject)
	}
	for _, want := range []string{"tasks/work", "Sam", "task_get", id} {
		if !strings.Contains(m.Content, want) {
			t.Fatalf("content lacks %q: %q", want, m.Content)
		}
	}
	if m.Metadata["task"] != id || m.Metadata["list"] != "tasks/work" {
		t.Fatalf("metadata = %v", m.Metadata)
	}
	// A notice never reopens a closed Codex thread.
	if n, err := b.UnreceivedPeerDMs("Sam"); err != nil || n != 0 {
		t.Fatal(n, err)
	}
	tk2 := mustCreate(t, b, TaskCreateInput{Subject: "again"})
	update(t, b, "Sam", TaskPatch{ID: tk2.ID, Owner: &owner})
	if n, err := b.UnreceivedPeerDMs("Kim"); err != nil || n != 0 {
		t.Fatalf("a task notice counted as a peer DM: %d %v", n, err)
	}
}

func TestTaskNoticeNamesReserved(t *testing.T) {
	b := newTestBus(t)
	reg(t, b, "Sam")
	_, _ = b.CreateChannel("Sam", "dev", "ordinary")
	_, err := b.Register(TaskSenderName, "", "repo", true)
	wantCode(t, err, "validation")
	_, err = b.Send("Sam", SendInput{Channel: "dev", Content: "c", Type: TaskAssignedType})
	wantCode(t, err, "validation")
}
