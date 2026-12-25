package bus

import (
	"context"
	"testing"
	"time"
)

// pastTaskExpiry moves the bus clock past task_expiry_hours.
func pastTaskExpiry(b *Bus) time.Time {
	at := time.Now().Add(time.Duration(b.cfg.TaskExpiryHours+1) * time.Hour)
	b.Now = func() time.Time { return at }
	return at
}

func TestStandingListSurvivesExpiry(t *testing.T) {
	b := newTestBus(t)
	sam := reg(t, b, "Sam")
	c, err := b.CreateStandingList(sam, "tasks/repo-x", "")
	if err != nil || !c.Standing || c.Kind != "memory" {
		t.Fatalf("CreateStandingList = %+v, %v", c, err)
	}
	_, _ = b.CreateChannel(sam, "tasks/work", "memory")
	kept := mustCreate(t, b, TaskCreateInput{Channel: "tasks/repo-x", Subject: "keep"})
	mustCreate(t, b, TaskCreateInput{Channel: "tasks/work", Subject: "drop"})
	pastTaskExpiry(b)
	b.Tick(context.Background())
	if kind, _ := b.ChannelKind("tasks/work"); kind != "" {
		t.Fatal("an ordinary stale task list must still expire")
	}
	if ts, err := loadTasks(b.db, "tasks/repo-x"); err != nil || taskByID(ts, kept.ID) == nil {
		t.Fatalf("standing list's task is gone: %v, %v", ts, err)
	}
	chans, err := b.ListChannels(sam)
	if err != nil {
		t.Fatal(err)
	}
	for _, ch := range chans {
		if ch.Standing != (ch.Name == "tasks/repo-x") {
			t.Fatalf("ListChannels standing flag wrong: %+v", ch)
		}
	}
}

// The flag can be set after taskExpiry selected the list; setting it writes no
// message, so only the check inside deleteChannel saves the list.
func TestExpiryRechecksStandingInsideDelete(t *testing.T) {
	b := newTestBus(t)
	sam := reg(t, b, "Sam")
	_, _ = b.CreateChannel(sam, "tasks/work", "memory")
	tk := mustCreate(t, b, TaskCreateInput{Channel: "tasks/work", Subject: "ship it"})
	cutoff := pastTaskExpiry(b).UnixMilli() - int64(b.cfg.TaskExpiryHours)*3_600_000
	if _, err := b.CreateStandingList(sam, "tasks/work", ""); err != nil {
		t.Fatal(err)
	}
	if err := b.expireStaleChannels(context.Background(), []string{"tasks/work"}, cutoff); err != nil {
		t.Fatal(err)
	}
	if ts, err := loadTasks(b.db, "tasks/work"); err != nil || taskByID(ts, tk.ID) == nil {
		t.Fatalf("list made standing was expired: %v, %v", ts, err)
	}
}

func TestStandingListDropsOldCompletedTasks(t *testing.T) {
	b := newTestBus(t)
	sam := reg(t, b, "Sam")
	if _, err := b.CreateStandingList(sam, "tasks/work", ""); err != nil {
		t.Fatal(err)
	}
	add := func(subject string, parent int64) int64 {
		return mustCreate(t, b, TaskCreateInput{Subject: subject, Parent: parent}).ID
	}
	complete := func(id int64) {
		st := "completed"
		if _, err := b.TaskUpdate(sam, TaskPatch{ID: id, Status: &st, Result: "done"}); err != nil {
			t.Fatal(err)
		}
	}
	old, open, recent := add("old", 0), add("open", 0), add("recent", 0)
	held := add("held", 0)
	sub := add("open sub", held)
	parent := add("parent", 0)
	child := add("child", parent)
	for _, id := range []int64{old, held, parent, child} {
		complete(id)
	}
	pastTaskExpiry(b)
	complete(recent)
	b.Tick(context.Background())
	b.Tick(context.Background())
	ts, err := loadTasks(b.db, "tasks/work")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{old, parent, child} {
		if taskByID(ts, id) != nil {
			t.Errorf("old completed task %d is still there", id)
		}
	}
	for _, id := range []int64{open, recent, held, sub} {
		if taskByID(ts, id) == nil {
			t.Errorf("task %d must stay", id)
		}
	}
}

// A list the cleanup emptied must not be reaped: recreated without the flag,
// it would later expire with open tasks.
func TestEmptyStandingListIsNotReaped(t *testing.T) {
	b := newTestBus(t)
	sam := reg(t, b, "Sam")
	if _, err := b.CreateStandingList(sam, "tasks/work", ""); err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(emptyChannelGrace + time.Hour)
	b.Now = func() time.Time { return at }
	if err := b.reapEmptyChannels(); err != nil {
		t.Fatal(err)
	}
	if kind, _ := b.ChannelKind("tasks/work"); kind != "memory" {
		t.Fatal("empty standing list was reaped")
	}
}

// An old completed parent with a live subtask is kept, so it must not make
// every tick take the write lock.
func TestStandingCleanupIgnoresHeldParent(t *testing.T) {
	b := newTestBus(t)
	sam := reg(t, b, "Sam")
	if _, err := b.CreateStandingList(sam, "tasks/work", ""); err != nil {
		t.Fatal(err)
	}
	held := mustCreate(t, b, TaskCreateInput{Subject: "held"}).ID
	mustCreate(t, b, TaskCreateInput{Subject: "open sub", Parent: held})
	update(t, b, sam, TaskPatch{ID: held, Status: new("completed"), Result: "done"})
	pastTaskExpiry(b)
	names, err := b.standingListsDue(b.nowMs())
	if err != nil || len(names) != 0 {
		t.Fatalf("due = %v, %v; want none", names, err)
	}
}
