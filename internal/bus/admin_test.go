package bus

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestResetWipesAndLiveProcessGetsNotRegistered(t *testing.T) {
	b := newTestBus(t)
	sam := reg(t, b, "Sam")
	_, _ = b.CreateChannel(sam, "dev", "ordinary")
	first, err := b.Send(sam, SendInput{Channel: "dev", Content: "x"})
	if err != nil {
		t.Fatal(err)
	}
	// A memory-kind send gets a memory_access row (ADR 0013); Reset must
	// clear that table too (review finding #3).
	if _, err := b.Send(sam, SendInput{Channel: "memory", Content: "m"}); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, b, "SELECT count(*) FROM memory_access"); n == 0 {
		t.Fatal("memory_access should be populated before reset")
	}
	admin, _ := openSynced(b.cfg, b.log)
	defer func() { _ = admin.Close() }()
	if n, _ := admin.LiveSessionCount(); n != 1 {
		t.Fatal(n)
	}
	if err := admin.Reset(); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, b, "SELECT count(*) FROM memory_access"); n != 0 {
		t.Fatal("Reset must clear memory_access")
	}
	if _, err := b.Send(sam, SendInput{Channel: "dev", Content: "y"}); err == nil || !strings.Contains(err.Error(), "not_registered") {
		t.Fatalf("live process must lose registration after reset with not_registered, got %v", err)
	}
	r, _ := b.Register("Sam", "", "", true)
	if r.Sender != "Sam" || r.Resumed || len(filterDMPending(r.Pending)) != 0 {
		t.Fatalf("%+v", r)
	}
	_, _ = b.CreateChannel("Sam", "dev", "ordinary")
	s, _ := b.Send("Sam", SendInput{Channel: "dev", Content: "z"})
	// seq must stay monotonic across a reset (A13.1): it is never reused, so
	// an in-flight embedding HTTP call from another process keyed by seq
	// cannot land its old vector on an unrelated new message. It must NOT
	// restart at 1.
	if s.Seq <= first.Seq {
		t.Fatalf("sequence must stay monotonic after reset: pre-reset seq %d, post-reset seq %d", first.Seq, s.Seq)
	}
	st, _ := b.StatusReport()
	if len(st.Sessions) != 1 || len(filterDMChannels(st.Channels)) != 1+len(DefaultChannels) || st.UsageBytes <= 0 {
		t.Fatalf("%+v", st)
	}
}

// TestStatusReportEmbeddingBacklogZeroWithNoEmbedder covers the minor
// fold-in: with no embedder configured, backlog must report 0, not a count
// of every live memory (which querying with model="" would give, since no
// embeddings row is ever inserted under that key).
func TestStatusReportEmbeddingBacklogZeroWithNoEmbedder(t *testing.T) {
	b := newTestBus(t)
	sam := reg(t, b, "Sam")
	_, _ = b.CreateChannel(sam, "mem", "memory")
	if _, err := b.Send(sam, SendInput{Channel: "mem", Content: "roses are red"}); err != nil {
		t.Fatal(err)
	}
	st, err := b.StatusReport()
	if err != nil {
		t.Fatal(err)
	}
	if st.EmbeddingBacklog != 0 {
		t.Fatalf("embedding backlog with no embedder configured must be 0, got %d", st.EmbeddingBacklog)
	}
}

// TestStatusReportLastActivityForTaskChannelsOnly (ADR 0013): the channel
// list's last_activity is populated only for a task channel, tracks its
// newest revision, and is absent (the zero value, omitted by omitempty)
// for an ordinary or plain memory channel.
func TestStatusReportLastActivityForTaskChannelsOnly(t *testing.T) {
	b := newTestBus(t)
	sam := reg(t, b, "Sam")
	_, _ = b.CreateChannel(sam, "dev", "ordinary")
	_, _ = b.CreateChannel(sam, "tasks/work", "memory")
	tk := mustCreate(t, b, TaskCreateInput{Channel: "tasks/work", Subject: "ship it"})

	st, err := b.StatusReport()
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]Channel{}
	for _, c := range st.Channels {
		byName[c.Name] = c
	}
	if byName["dev"].LastActivity != 0 {
		t.Fatalf("an ordinary channel must not carry last_activity: %+v", byName["dev"])
	}
	first := byName["tasks/work"].LastActivity
	if first == 0 {
		t.Fatal("a task channel must carry last_activity")
	}
	// Zero out the channel's own created_at directly: with the messages
	// column correctly resolved (not the same-named channels column an
	// unqualified reference could shadow), last_activity is still the
	// task's own created_at/tombstone_at, unchanged by this.
	if _, err := b.db.Exec("UPDATE channels SET created_at=0 WHERE name='tasks/work'"); err != nil {
		t.Fatal(err)
	}
	st, err = b.StatusReport()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range st.Channels {
		if c.Name == "tasks/work" && c.LastActivity != first {
			t.Fatalf("last_activity must come from messages.created_at, not resolve to the zeroed channels.created_at: got %d, want %d", c.LastActivity, first)
		}
	}

	b.Now = func() time.Time { return time.Now().Add(time.Hour) }
	if _, err := b.TaskClaim(sam, tk.ID, 0, ""); err != nil {
		t.Fatal(err)
	}
	st, err = b.StatusReport()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range st.Channels {
		if c.Name == "tasks/work" {
			if c.LastActivity <= first {
				t.Fatalf("last_activity must advance on a task write: was %d, now %d", first, c.LastActivity)
			}
			return
		}
	}
	t.Fatal("tasks/work missing from channel list")
}

// TestResetDoesNotLetInFlightEmbeddingLandOnAReusedSeq is the regression for
// A13.1: seq must not be reused across Reset, or an embedding HTTP call that
// started before the reset (keyed only by seq) could install its vector on
// an unrelated post-reset message that happened to get the same seq.
func TestResetDoesNotLetInFlightEmbeddingLandOnAReusedSeq(t *testing.T) {
	reached := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseHandler := func() { releaseOnce.Do(func() { close(release) }) }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(reached)
		<-release
		var req struct {
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		var data []map[string]any
		for i := range req.Input {
			data = append(data, map[string]any{"index": i, "embedding": []float64{1, 0, 0}})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer srv.Close()
	// Guarantee the handler unblocks even if an assertion below fails
	// (t.Fatal) before the normal release point below: deferred LIFO, this
	// runs BEFORE srv.Close (which waits for in-flight requests), so a
	// failure path cannot hang the test forever.
	defer releaseHandler()
	b := newEmbedBus(t, srv.URL)
	sam := reg(t, b, "Sam")
	_, _ = b.CreateChannel(sam, "mem", "memory")

	// Hold embedMu so Send's own background embedSoon pass no-ops; the test
	// drives embedBatch directly so it controls exactly when the HTTP call
	// starts relative to Reset below.
	b.embedMu.Lock()
	first, err := b.Send(sam, SendInput{Channel: "mem", Content: "roses are red"})
	b.embedMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}

	type result struct {
		n   int
		err error
	}
	done := make(chan result, 1)
	go func() {
		n, err := b.embedBatch(context.Background())
		done <- result{n, err}
	}()
	select { // the batch's HTTP call for first.Seq is now blocked mid-flight
	case <-reached:
	case <-time.After(10 * time.Second):
		t.Fatal("embedBatch's HTTP call never reached the handler")
	}

	admin, err := openSynced(b.cfg, b.log)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = admin.Close() }()
	if err := admin.Reset(); err != nil {
		t.Fatal(err)
	}
	sam2, err := b.Register("Sam", "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.CreateChannel(sam2.Sender, "mem", "memory"); err != nil {
		t.Fatal(err)
	}
	// Also hold embedMu here: the first embedBatch call is still blocked
	// mid-request (not holding embedMu itself, since the test invoked it
	// directly rather than through embedSoon), so this Send's own
	// embedSoon would otherwise race a second concurrent request into the
	// same single-shot HTTP handler.
	b.embedMu.Lock()
	second, err := b.Send(sam2.Sender, SendInput{Channel: "mem", Content: "violets are blue"})
	b.embedMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if second.Seq <= first.Seq {
		t.Fatalf("seq must not be reused across Reset: pre-reset seq %d, post-reset seq %d", first.Seq, second.Seq)
	}

	releaseHandler()
	var r result
	select {
	case r = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("embedBatch did not return after the handler was released")
	}
	if r.err != nil {
		t.Fatal(r.err)
	}

	// The in-flight batch targeted only first.Seq, which Reset deleted, so
	// its INSERT...SELECT...WHERE EXISTS liveness guard must have skipped it
	// (0 rows actually inserted), and the second message must have no
	// embedding row from it.
	if r.n != 0 {
		t.Fatalf("in-flight batch for a reset-deleted seq must insert nothing, got n=%d", r.n)
	}
	var n int
	if err := b.db.QueryRow("SELECT count(*) FROM embeddings WHERE seq=?", second.Seq).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatal("the new post-reset message must not carry the old in-flight batch's vector")
	}
}

func TestStatusReportMaintenance(t *testing.T) {
	b := newTestBus(t)
	b.SetLeaseIdentity(LeaseKindMCP, "1.23.0")
	other, _ := openSynced(b.cfg, b.log)
	defer func() { _ = other.Close() }()

	st, err := b.StatusReport()
	if err != nil {
		t.Fatal(err)
	}
	if m := st.Maintenance; m.HolderKind != "" || m.Self || m.IntervalSeconds != b.cfg.CleanupIntervalSeconds {
		t.Fatalf("unheld lease: %+v", m)
	}

	b.Tick(context.Background())
	st, _ = b.StatusReport()
	m := st.Maintenance
	if m.HolderKind != "mcp" || m.HolderVersion != "1.23.0" || m.HolderPID != int64(os.Getpid()) || !m.Self {
		t.Fatalf("holder view: %+v", m)
	}
	if m.LastTickAt == 0 || m.ExpiresAt <= m.LastTickAt {
		t.Fatalf("times: %+v", m)
	}
	st, _ = other.StatusReport()
	if o := st.Maintenance; o.Self || o.HolderKind != "mcp" || o.HolderVersion != "1.23.0" {
		t.Fatalf("other bus view: %+v", o)
	}

	// A binary that does not know schema 16 rewrites owner only.
	if _, err := b.db.Exec("UPDATE leases SET owner='old-binary' WHERE name='maintenance'"); err != nil {
		t.Fatal(err)
	}
	st, _ = b.StatusReport()
	if m := st.Maintenance; m.HolderKind != "unknown" || m.HolderVersion != "" || m.HolderPID != 0 || m.Self {
		t.Fatalf("stale holder_owner must report unknown: %+v", m)
	}
}

// TestStatusReportCountIncludesPruned (#56, ADR 0033 item 21): the human
// count (TUI header, agentbus status, channel-delete prompts) keeps pruned
// memories, unlike the agent-facing list_channels count.
func TestStatusReportCountIncludesPruned(t *testing.T) {
	b, sam, _ := memBus(t)
	a, c := remember(t, b, sam, "a"), remember(t, b, sam, "c")
	remember(t, b, sam, "d")
	count := func() int64 {
		st, err := b.StatusReport()
		if err != nil {
			t.Fatal(err)
		}
		for _, ch := range st.Channels {
			if ch.Name == "mem" {
				return ch.Messages
			}
		}
		t.Fatal("mem channel not listed")
		return 0
	}
	pruneRaw(t, b, a, "noise")
	if n := count(); n != 3 {
		t.Fatalf("after prune: %d, want 3", n)
	}
	if err := b.DeleteMemory(sam, c, ""); err != nil {
		t.Fatal(err)
	}
	if n := count(); n != 2 {
		t.Fatalf("after delete: %d, want 2", n)
	}
}

// TestResetClearsBindingsAndHandoffs: Reset wipes the session-key tables.
func TestResetClearsBindingsAndHandoffs(t *testing.T) {
	b := newTestBus(t)
	mustExec(t, b.sqldb, "INSERT INTO session_bindings(session_key,sender,owner,binding_epoch,updated_at) VALUES('K','Sam','o',1,1)")
	mustExec(t, b.sqldb, "INSERT INTO hook_handoffs(session_key,harness_pid,harness_start,authorized_root,suggested_name,created_at,expires_at) VALUES('K',1,1,?,'Sam',1,2)", testRoot())
	if err := b.Reset(); err != nil {
		t.Fatal(err)
	}
	for _, tbl := range []string{"session_bindings", "hook_handoffs"} {
		if n := countRows(t, b, "SELECT count(*) FROM "+tbl); n != 0 {
			t.Fatalf("%s has %d rows after Reset, want 0", tbl, n)
		}
	}
}

func TestResetClearsDrain(t *testing.T) {
	b := newTestBus(t)
	mustExec(t, b.sqldb, "UPDATE upgrade_drain SET drain_id=2, phase='final', started_at=1, deadline_at=2, final_at=3, ended_at=4, started_build='x'")
	mustExec(t, b.sqldb, "INSERT INTO upgrade_participants(sender,drain_dm_seq,final_dm_seq) VALUES('Sam',1,2)")
	if err := b.Reset(); err != nil {
		t.Fatal(err)
	}
	var phase, build string
	var started, deadline, final, ended int64
	if err := b.db.QueryRow("SELECT phase, started_at, deadline_at, final_at, ended_at, started_build FROM upgrade_drain").Scan(&phase, &started, &deadline, &final, &ended, &build); err != nil {
		t.Fatal(err)
	}
	if phase != "none" || started != 0 || deadline != 0 || final != 0 || ended != 0 || build != "" {
		t.Fatalf("drain not cleared: %q %d %d %d %d %q", phase, started, deadline, final, ended, build)
	}
	if n := countRows(t, b, "SELECT count(*) FROM upgrade_participants"); n != 0 {
		t.Fatalf("participants = %d", n)
	}
}
