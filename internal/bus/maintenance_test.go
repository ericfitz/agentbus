package bus

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// waitEmbed blocks until any in-flight embedSoon background pass has
// finished, so tests can assert on committed embeddings deterministically.
func (b *Bus) waitEmbed() {
	b.embedMu.Lock()
	b.embedMu.Unlock() //nolint:staticcheck // SA2001: intentional barrier, not a critical section
}

func fill(t *testing.T, b *Bus, as, ch string, n int, size int) {
	t.Helper()
	for i := 0; i < n; i++ {
		b.limits = newLimiter(b.cfg) // never rate limit in tests
		if _, err := b.Send(as, SendInput{Channel: ch, Content: strings.Repeat("x", size)}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAgeCleanupRecordsBoundary(t *testing.T) {
	b := newTestBus(t)
	sam := reg(t, b, "Sam")
	_, _ = b.CreateChannel(sam, "dev", "ordinary")
	_, _ = b.CreateChannel(sam, "mem", "memory")
	fill(t, b, sam, "dev", 3, 10)
	_, _ = b.Send(sam, SendInput{Channel: "mem", Content: "keep me"})
	b.Now = func() time.Time { return time.Now().Add(169 * time.Hour) }
	_, _ = b.Send(sam, SendInput{Channel: "dev", Content: "fresh"})
	b.Tick(context.Background())
	var n int64
	if err := b.db.QueryRow("SELECT count(*) FROM messages WHERE channel='dev'").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("aged rows not removed: %d", n)
	}
	var ev int64
	if err := b.db.QueryRow("SELECT evicted_before_seq FROM channels WHERE name='dev'").Scan(&ev); err != nil {
		t.Fatal(err)
	}
	if ev != 4 {
		t.Fatalf("evicted_before_seq=%d", ev)
	}
	if err := b.db.QueryRow("SELECT count(*) FROM messages WHERE channel='mem'").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatal("memory must survive age cleanup")
	}
}

func TestTombstonePurgeAndStaleSessions(t *testing.T) {
	b := newTestBus(t)
	sam := reg(t, b, "Sam")
	_, _ = b.CreateChannel(sam, "mem", "memory")
	c, _ := b.Send(sam, SendInput{Channel: "mem", Content: "v1"})
	_, _ = b.EditMemory(sam, EditInput{ID: *c.MemoryID, Content: "v2"})
	b.Tick(context.Background())
	var n int
	if err := b.db.QueryRow("SELECT count(*) FROM messages WHERE memory_id=?", *c.MemoryID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatal("young tombstone purged")
	}
	b.Now = func() time.Time { return time.Now().Add(73 * time.Hour) }
	b.Tick(context.Background())
	if err := b.db.QueryRow("SELECT count(*) FROM messages WHERE memory_id=?", *c.MemoryID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatal("old tombstone not purged")
	}
	if err := b.db.QueryRow("SELECT count(*) FROM sessions").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatal("stale session not removed")
	}
}

func TestCapacityEvictionAndExhaustion(t *testing.T) {
	b := newTestBus(t)
	b.cfg.SQLiteBudgetMiB = 64 // minimum; usage is measured in pages so we shrink via a test hook
	sam := reg(t, b, "Sam")
	_, _ = b.CreateChannel(sam, "dev", "ordinary")
	_, _ = b.CreateChannel(sam, "mem", "memory")
	fill(t, b, sam, "dev", 200, 4000)
	before, _ := b.Usage()
	b.budgetOverride = before / 2
	if err := b.checkCapacity(); err != nil {
		t.Fatalf("inline eviction must succeed: %v", err)
	}
	after, _ := b.Usage()
	if after >= before {
		t.Fatalf("no eviction: %d -> %d", before, after)
	}
	var ev int64
	if err := b.db.QueryRow("SELECT evicted_before_seq FROM channels WHERE name='dev'").Scan(&ev); err != nil {
		t.Fatal(err)
	}
	if ev == 0 {
		t.Fatal("eviction must record channel boundary")
	}
	// Fill the budget with memories, which cannot be evicted.
	for i := 0; i < 50; i++ {
		b.limits = newLimiter(b.cfg)
		_, _ = b.Send(sam, SendInput{Channel: "mem", Content: strings.Repeat("m", 4000)})
	}
	b.budgetOverride = 4096
	err := b.checkCapacity()
	if err == nil || !strings.Contains(err.Error(), "capacity_exhausted") {
		t.Fatalf("want capacity_exhausted, got %v", err)
	}
	b.Tick(context.Background())
	var notice string
	if err := b.db.QueryRow("SELECT message FROM notices WHERE kind='capacity'").Scan(&notice); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(notice, "sqlite_budget_mib") || !strings.Contains(notice, b.cfg.Path) {
		t.Fatalf("notice missing budget or config path: %q", notice)
	}
	b.budgetOverride = 0
	b.Tick(context.Background())
	var n int
	if err := b.db.QueryRow("SELECT count(*) FROM notices").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatal("notice must clear when under budget")
	}
}

// T10.1: a capacity sweep must start only once usage exceeds the budget
// itself, not merely the (lower) target it sweeps down to; otherwise every
// tick at, say, 90% budget evicts fresh ordinary messages for no reason.
func TestCapacitySweepOnlyWhenOverBudget(t *testing.T) {
	b := newTestBus(t)
	sam := reg(t, b, "Sam")
	_, _ = b.CreateChannel(sam, "dev", "ordinary")
	fill(t, b, sam, "dev", 50, 4000)
	before, err := b.Usage()
	if err != nil {
		t.Fatal(err)
	}
	// Usage sits between target (75% of budget by default) and budget: the
	// old target-based check would sweep here, but usage never exceeded budget.
	b.budgetOverride = before + before/10
	b.Tick(context.Background())
	var n int
	if err := b.db.QueryRow("SELECT count(*) FROM messages WHERE channel='dev'").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 50 {
		t.Fatalf("sweep must not run under budget: dev rows=%d", n)
	}
	// Push usage over budget: a sweep must now run, down toward target.
	b.budgetOverride = before - before/10
	b.Tick(context.Background())
	if err := b.db.QueryRow("SELECT count(*) FROM messages WHERE channel='dev'").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n >= 50 {
		t.Fatal("sweep must evict once usage exceeds budget")
	}
}

// A5: evictToBudget's sweep loop must also stop when ctx is done, not only
// when the wall-clock deadline passes; otherwise Tick on a canceled ctx (a
// client disconnect mid-sweep) still runs a full chunk-and-vacuum cycle
// before the next deadline check catches it. A canceled ctx with a distant
// deadline and data that would otherwise require a multi-chunk sweep to
// reach target must make evictToBudget return immediately, deleting
// nothing, rather than relying on timing to observe "mid-sweep".
func TestEvictToBudgetStopsPromptlyWhenCtxDone(t *testing.T) {
	b := newTestBus(t)
	sam := reg(t, b, "Sam")
	if _, err := b.CreateChannel(sam, "dev", "ordinary"); err != nil {
		t.Fatal(err)
	}
	const total = 3000 // several cleanupChunk(1000)-sized chunks
	tx, err := b.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < total; i++ {
		if _, err := tx.Exec("INSERT INTO messages(channel,sender,context,created_at,type,content) VALUES('dev',?,'ctx',?,'','x')",
			sam, i); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	b.budgetOverride = 1 // unreachable target: an unbounded sweep would evict everything

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // done before the sweep starts, standing in for "canceled mid-sweep"

	start := time.Now()
	if err := b.evictToBudget(ctx, time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("evictToBudget with a done ctx took %v, want < 1s", elapsed)
	}
	var n int
	if err := b.db.QueryRow("SELECT count(*) FROM messages WHERE channel='dev'").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != total {
		t.Fatalf("evictToBudget must not delete anything once ctx is done: %d of %d rows remain", n, total)
	}
}

// T10.2: every cleanup statement deletes at most cleanupChunk rows per
// transaction. Exercise deleteChunk directly, the primitive shared by the
// stale-sessions and receipts Tick steps.
func TestDeleteChunkCapsAtCleanupChunk(t *testing.T) {
	b := newTestBus(t)
	sam := reg(t, b, "Sam")
	past := b.nowMs() - 1000
	tx, err := b.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2001; i++ {
		if _, err := tx.Exec("INSERT INTO receipts(sender,key,fingerprint,result,expires_at) VALUES(?,?,?,?,?)",
			sam, fmt.Sprintf("k%d", i), "fp", "{}", past); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	chunks := 0
	for {
		n, err := b.deleteChunk("receipts", "expires_at < ?", []any{b.nowMs()})
		if err != nil {
			t.Fatal(err)
		}
		if n > cleanupChunk {
			t.Fatalf("chunk deleted %d rows, want <= %d", n, cleanupChunk)
		}
		if n == 0 {
			break
		}
		chunks++
	}
	if chunks < 3 {
		t.Fatalf("expected at least 3 chunks for 2001 rows, got %d", chunks)
	}
	var remaining int
	if err := b.db.QueryRow("SELECT count(*) FROM receipts").Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 0 {
		t.Fatalf("receipts not fully cleaned: %d remain", remaining)
	}
}

// T10.2: Tick actually wires the receipts step through the chunked delete.
func TestTickCleansExpiredReceipts(t *testing.T) {
	b := newTestBus(t)
	sam := reg(t, b, "Sam")
	if _, err := b.db.Exec("INSERT INTO receipts(sender,key,fingerprint,result,expires_at) VALUES(?,?,?,?,?)",
		sam, "k", "fp", "{}", b.nowMs()-1000); err != nil {
		t.Fatal(err)
	}
	b.Tick(context.Background())
	var n int
	if err := b.db.QueryRow("SELECT count(*) FROM receipts").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatal("expired receipt not cleaned by Tick")
	}
}

// T10.3: Tick derives a context bound to its deadline and passes it through
// to embedBatch, so a hung embedding HTTP call is cancelled near the
// deadline instead of running for up to embedRequestTimeout (30s).
func TestTickDeadlinePropagatesToEmbedding(t *testing.T) {
	// The handler blocks on an explicit release, not on r.Context().Done():
	// whether an abandoned client request promptly cancels the server-side
	// request context is a detail of the local network stack, not something
	// this test should depend on. The client side still enforces ctx's
	// deadline on its own, independent of the server, which is what this
	// test actually verifies via the elapsed-time assertion below.
	reached := make(chan struct{})
	var reachedOnce sync.Once
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reachedOnce.Do(func() { close(reached) })
		<-release
	}))
	defer srv.Close()
	defer close(release)
	b := newEmbedBus(t, srv.URL)
	sam := reg(t, b, "Sam")
	_, _ = b.CreateChannel(sam, "mem", "memory")
	res, err := b.db.Exec("INSERT INTO messages(channel,sender,context,created_at,type,content,revision) VALUES('mem',?,'x',?,'','hello',1)",
		sam, b.nowMs())
	if err != nil {
		t.Fatal(err)
	}
	seq, err := res.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.db.Exec("UPDATE messages SET memory_id=? WHERE seq=?", seq, seq); err != nil {
		t.Fatal(err)
	}
	b.cfg.CleanupIntervalSeconds = 1 // deadline = 500ms
	start := time.Now()
	b.Tick(context.Background())
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Tick did not honor its deadline via context: elapsed=%v", elapsed)
	}
	select {
	case <-reached:
	default:
		t.Fatal("Tick returned without the embeddings step ever calling the endpoint")
	}
}

// T10.4: the tick must not reap idle subscriptions itself, since that erases
// the evidence Receive needs to report them as expired. Before the fix, Tick
// deleted the row first and Receive silently saw nothing.
func TestTickDoesNotReapSubscriptionsBeforeReceiveReportsExpiry(t *testing.T) {
	b := newTestBus(t)
	sam := reg(t, b, "Sam")
	_, _ = b.CreateChannel(sam, "dev", "ordinary")
	if err := b.Subscribe(sam, "dev", "now"); err != nil {
		t.Fatal(err)
	}
	b.Now = func() time.Time { return time.Now().Add(time.Duration(b.cfg.CursorIdleHours+1) * time.Hour) }
	// A live agent heartbeats independently of its subscription cursors;
	// refresh it so the far-future clock only ages out the subscription,
	// not the session itself (which Tick's own stale-session step reaps).
	if err := b.Heartbeat(); err != nil {
		t.Fatal(err)
	}
	b.Tick(context.Background())
	res, err := b.Receive(sam, ReceiveInput{})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, ch := range res.Expired {
		if ch == "dev" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected dev in Expired after Tick + Receive, got %+v", res.Expired)
	}
	// The DM inbox subscription never idle-expires (its own test covers
	// that); exclude it here so this assertion still checks only "dev".
	var n int
	if err := b.db.QueryRow("SELECT count(*) FROM subscriptions WHERE sender=? AND channel<>?", sam, DMChannel(sam)).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatal("Receive must delete the subscription it reported as expired")
	}
}

// Close must cancel an in-flight background embedSoon pass instead of waiting
// out the request timeout, and must not return while that goroutine can still
// touch the database.
func TestCloseCancelsBackgroundEmbedding(t *testing.T) {
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseHandler := func() { releaseOnce.Do(func() { close(release) }) }
	cancelled := make(chan struct{})
	var cancelledOnce sync.Once
	entered := make(chan struct{})
	var enteredOnce sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The server notices the client's abort only once it has read the
		// request body.
		_, _ = io.Copy(io.Discard, r.Body)
		enteredOnce.Do(func() { close(entered) })
		select {
		case <-release:
		case <-r.Context().Done():
			cancelledOnce.Do(func() { close(cancelled) })
		}
		w.WriteHeader(500)
	}))
	// Deferred LIFO: the handler is released before srv.Close waits on it.
	defer srv.Close()
	defer releaseHandler()
	b := newEmbedBus(t, srv.URL)
	sam := reg(t, b, "Sam")
	_, _ = b.CreateChannel(sam, "mem", "memory")
	if _, err := b.Send(sam, SendInput{Channel: "mem", Content: "hello"}); err != nil {
		t.Fatal(err)
	}
	// The pass is in flight once the endpoint holds a request; without this
	// wait Close could win the race and the test would prove nothing.
	deadline := time.Now().Add(2 * time.Second)
	for b.embedMu.TryLock() {
		b.embedMu.Unlock()
		if time.Now().After(deadline) {
			t.Fatal("no embedding pass started")
		}
		time.Sleep(time.Millisecond)
	}
	// Close must also find the request on the wire, or the server never
	// sees an abort to report.
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("the embedding request never reached the endpoint")
	}
	done := make(chan struct{})
	go func() {
		_ = b.Close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second): // the request timeout is 30 s
		t.Fatal("Close did not cancel the in-flight embedding pass")
	}
	// The pass was cancelled, not released; the server sees the client's
	// abort a moment later.
	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("the in-flight request was released, not cancelled")
	}
}

// Close must not close the database while an embedding pass holds embedMu
// (#55). Holding the mutex here stands in for an in-flight pass.
func TestCloseWaitsForEmbedMu(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(500) }))
	defer srv.Close()
	b := newEmbedBus(t, srv.URL)
	b.embedMu.Lock()
	closeDone := make(chan struct{})
	go func() {
		_ = b.Close()
		close(closeDone)
	}()
	select {
	case <-closeDone:
		b.embedMu.Unlock()
		t.Fatal("Close returned while embedMu was held")
	case <-time.After(200 * time.Millisecond):
	}
	b.embedMu.Unlock()
	select {
	case <-closeDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not finish after embedMu was released")
	}
}

// Close must also cancel the embedding pass a maintenance tick is running,
// not only the embedSoon pass (#55). The default interval is 60 s, so neither
// the tick deadline (30 s) nor embedRequestTimeout (30 s) can free Close here.
func TestCloseCancelsTickEmbeddingPass(t *testing.T) {
	var hold atomic.Bool
	held := make(chan struct{})
	var heldOnce sync.Once
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseHandler := func() { releaseOnce.Do(func() { close(release) }) }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hold.Load() {
			heldOnce.Do(func() { close(held) })
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}
		w.WriteHeader(500)
	}))
	defer srv.Close()
	defer releaseHandler()
	b := newEmbedBus(t, srv.URL)
	sam := reg(t, b, "Sam")
	_, _ = b.CreateChannel(sam, "mem", "memory")
	if _, err := b.Send(sam, SendInput{Channel: "mem", Content: "hello"}); err != nil {
		t.Fatal(err)
	}
	b.waitEmbed() // the embedSoon pass Send started has ended (500 at once)
	hold.Store(true)

	tickDone := make(chan struct{})
	go func() {
		b.Tick(context.Background())
		close(tickDone)
	}()
	select {
	case <-held:
	case <-time.After(5 * time.Second):
		t.Fatal("the tick's embedding pass never reached the endpoint")
	}
	closeDone := make(chan struct{})
	go func() {
		_ = b.Close()
		close(closeDone)
	}()
	for _, w := range []struct {
		name string
		ch   chan struct{}
	}{{"Close", closeDone}, {"Tick", tickDone}} {
		select {
		case <-w.ch:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s did not finish: Close must cancel the tick's embedding pass", w.name)
		}
	}
}

// A4: Tick's embeddings step must not run concurrently with a background
// embedSoon pass (they can otherwise both call the embedding endpoint for
// overlapping batches, doubling HTTP cost for no benefit). With a blocked
// fake endpoint, trigger embedSoon then Tick and assert only one request
// reaches the handler while it's held open.
func TestTickSkipsEmbeddingsWhileEmbedSoonHoldsEmbedMu(t *testing.T) {
	reached := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseHandler := func() { releaseOnce.Do(func() { close(release) }) }
	var reqCount atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqCount.Add(1)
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
	defer releaseHandler()
	b := newEmbedBus(t, srv.URL)
	sam := reg(t, b, "Sam")
	_, _ = b.CreateChannel(sam, "mem", "memory")

	// Hold embedMu while sending so Send's own embedSoon call no-ops; the
	// explicit embedSoon call below is then the one holding embedMu for the
	// blocked HTTP call.
	b.embedMu.Lock()
	_, err := b.Send(sam, SendInput{Channel: "mem", Content: "roses are red"})
	b.embedMu.Unlock() //nolint:staticcheck // SA2001: intentional barrier, not a critical section
	if err != nil {
		t.Fatal(err)
	}

	b.embedSoon()
	select {
	case <-reached:
	case <-time.After(10 * time.Second):
		t.Fatal("embedSoon's HTTP call never reached the handler")
	}

	b.Tick(context.Background())
	if n := reqCount.Load(); n != 1 {
		t.Fatalf("Tick must not call the embedding endpoint while embedSoon holds embedMu: request count = %d, want 1", n)
	}

	releaseHandler()
	b.waitEmbed() // let embedSoon's goroutine finish before the test ends
}

// TestTaskExpiryDeletesStaleChannelWithItsTasks (ADR 0013): a task channel
// whose last activity is older than task_expiry_hours is deleted whole
// once the tick runs past the cutoff, tasks included.
func TestTaskExpiryDeletesStaleChannelWithItsTasks(t *testing.T) {
	b := newTestBus(t)
	sam := reg(t, b, "Sam")
	_, _ = b.CreateChannel(sam, "tasks/work", "memory")
	tk := mustCreate(t, b, TaskCreateInput{Channel: "tasks/work", Subject: "ship it"})
	b.Now = func() time.Time { return time.Now().Add(time.Duration(b.cfg.TaskExpiryHours+1) * time.Hour) }
	b.Tick(context.Background())
	if kind, _ := b.ChannelKind("tasks/work"); kind != "" {
		t.Fatal("a stale task channel must be deleted by the tick")
	}
	var n int
	if err := b.db.QueryRow("SELECT count(*) FROM messages WHERE memory_id=?", tk.ID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatal("a deleted task channel's tasks must be deleted with it")
	}
}

// TestTaskExpirySurvivesRecentLeaseRenewal (ADR 0013): a claim (a lease
// renewal) writes a new revision, so a channel with one recent enough
// survives even though it was created well over task_expiry_hours ago.
func TestTaskExpirySurvivesRecentLeaseRenewal(t *testing.T) {
	b := newTestBus(t)
	sam := reg(t, b, "Sam")
	_, _ = b.CreateChannel(sam, "tasks/work", "memory")
	tk := mustCreate(t, b, TaskCreateInput{Channel: "tasks/work", Subject: "ship it"})
	almostExpired := time.Duration(b.cfg.TaskExpiryHours-1) * time.Hour
	b.Now = func() time.Time { return time.Now().Add(almostExpired) }
	if _, err := b.TaskClaim(sam, tk.ID, 0, ""); err != nil {
		t.Fatal(err)
	}
	// Past the channel's creation time plus task_expiry_hours, but not past
	// the claim's own activity plus task_expiry_hours.
	b.Now = func() time.Time { return time.Now().Add(almostExpired + 2*time.Hour) }
	b.Tick(context.Background())
	if kind, _ := b.ChannelKind("tasks/work"); kind == "" {
		t.Fatal("a task channel with a recent lease renewal must survive expiry")
	}
}

// TestTaskExpiryLiveSubscriberDoesNotSaveExpiredChannel (ADR 0013): unlike
// DeleteChannel's own refusal, task expiry deletes a channel even with a
// live subscriber, since a running TUI subscribes to every channel.
func TestTaskExpiryLiveSubscriberDoesNotSaveExpiredChannel(t *testing.T) {
	b := newTestBus(t)
	sam := reg(t, b, "Sam")
	_, _ = b.CreateChannel(sam, "tasks/work", "memory")
	mustCreate(t, b, TaskCreateInput{Channel: "tasks/work", Subject: "ship it"})
	if err := b.Subscribe(sam, "tasks/work", "now"); err != nil {
		t.Fatal(err)
	}
	b.Now = func() time.Time { return time.Now().Add(time.Duration(b.cfg.TaskExpiryHours+1) * time.Hour) }
	if err := b.Heartbeat(); err != nil { // keep Sam's session live, like a running TUI
		t.Fatal(err)
	}
	b.Tick(context.Background())
	if kind, _ := b.ChannelKind("tasks/work"); kind != "" {
		t.Fatal("a live subscriber must not keep an expired task channel alive")
	}
}

// TestTaskExpiryZeroDisables (ADR 0013): task_expiry_hours=0 means task
// channels never expire.
func TestTaskExpiryZeroDisables(t *testing.T) {
	b := newTestBus(t)
	b.cfg.TaskExpiryHours = 0
	sam := reg(t, b, "Sam")
	_, _ = b.CreateChannel(sam, "tasks/work", "memory")
	mustCreate(t, b, TaskCreateInput{Channel: "tasks/work", Subject: "ship it"})
	b.Now = func() time.Time { return time.Now().Add(100_000 * time.Hour) }
	b.Tick(context.Background())
	if kind, _ := b.ChannelKind("tasks/work"); kind == "" {
		t.Fatal("task_expiry_hours=0 must disable task expiry")
	}
}

// TestTaskExpiryRecheckInsideTransactionSurvivesRaceWithFreshActivity (ADR
// 0013, review finding #1): taskExpiry's selection query runs outside a
// transaction, so a task write can commit in the gap between that selection
// and deleteChannel's own delete. deleteChannel must re-check the channel's
// activity against the same cutoff inside its own transaction and refuse to
// delete (without error) once it is no longer stale.
func TestTaskExpiryRecheckInsideTransactionSurvivesRaceWithFreshActivity(t *testing.T) {
	b := newTestBus(t)
	sam := reg(t, b, "Sam")
	_, _ = b.CreateChannel(sam, "tasks/work", "memory")
	mustCreate(t, b, TaskCreateInput{Channel: "tasks/work", Subject: "ship it"})
	// A cutoff in the past, as if taskExpiry had selected this channel using
	// a snapshot taken before the task write above landed.
	cutoff := b.nowMs() - 1000
	if _, deleted, err := b.deleteChannel("tasks/work", "", cutoff); err != nil || deleted {
		t.Fatalf("fresh activity after selection must save the channel: deleted=%v err=%v", deleted, err)
	}
	if kind, _ := b.ChannelKind("tasks/work"); kind == "" {
		t.Fatal("channel with recent activity must survive expiry")
	}
}

// TestTaskExpirySkipsNotFoundAndContinues (review finding #2): a channel
// deleted concurrently between taskExpiry's selection and its own expiry
// (deleteChannel returns not_found) must be skipped, not abort the rest of
// the batch.
func TestTaskExpirySkipsNotFoundAndContinues(t *testing.T) {
	b := newTestBus(t)
	sam := reg(t, b, "Sam")
	_, _ = b.CreateChannel(sam, "tasks/work", "memory")
	mustCreate(t, b, TaskCreateInput{Channel: "tasks/work", Subject: "ship it"})
	b.Now = func() time.Time { return time.Now().Add(time.Duration(b.cfg.TaskExpiryHours+1) * time.Hour) }
	cutoff := b.nowMs()
	// "tasks/gone" was selected as stale but no longer exists by the time its
	// own expiry runs.
	if err := b.expireStaleChannels(context.Background(), []string{"tasks/gone", "tasks/work"}, cutoff); err != nil {
		t.Fatalf("not_found for one channel must not abort the rest: %v", err)
	}
	if kind, _ := b.ChannelKind("tasks/work"); kind != "" {
		t.Fatal("a later channel in the list must still expire despite an earlier not_found")
	}
}

// TestMemoryExpiryTombstonesOldSurvivesRecentAndSkipsTasks (ADR 0013): a
// memory whose accessed_at is older than memory_expiry_hours is tombstoned
// at the tick, dropping its memory_access row with it; one created near
// the tick's cutoff survives; a task, which never gets a memory_access row,
// is untouched.
func TestMemoryExpiryTombstonesOldSurvivesRecentAndSkipsTasks(t *testing.T) {
	b := newTestBus(t)
	b.cfg.TaskExpiryHours = 0 // isolate memory expiry from task expiry, tested on its own above
	sam := reg(t, b, "Sam")
	_, _ = b.CreateChannel(sam, "mem", "memory")
	_, _ = b.CreateChannel(sam, "tasks/work", "memory")
	old, err := b.Send(sam, SendInput{Channel: "mem", Content: "forget me"})
	if err != nil {
		t.Fatal(err)
	}
	tk := mustCreate(t, b, TaskCreateInput{Channel: "tasks/work", Subject: "ship it"})

	expiry := time.Duration(b.cfg.MemoryExpiryHours) * time.Hour
	b.Now = func() time.Time { return time.Now().Add(expiry - time.Hour) } // just inside the window
	recent, err := b.Send(sam, SendInput{Channel: "mem", Content: "remember me"})
	if err != nil {
		t.Fatal(err)
	}

	b.Now = func() time.Time { return time.Now().Add(expiry + time.Hour) } // old is now stale; recent is not
	if err := b.Heartbeat(); err != nil {                                  // keep Sam registered past the clock jump
		t.Fatal(err)
	}
	b.Tick(context.Background())

	if _, err := b.GetMemory(sam, *old.MemoryID); err == nil {
		t.Fatal("an old, never-touched memory must be tombstoned by expiry")
	}
	var n int
	if err := b.db.QueryRow("SELECT count(*) FROM memory_access WHERE memory_id=?", *old.MemoryID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatal("an expired memory's memory_access row must be removed")
	}
	if _, err := b.GetMemory(sam, *recent.MemoryID); err != nil {
		t.Fatalf("a memory created near the tick's cutoff must survive expiry: %v", err)
	}
	if _, err := b.TaskGet(sam, tk.ID); err != nil {
		t.Fatalf("a task must be untouched by memory expiry: %v", err)
	}
}

// TestMemoryExpiryRecentlyFetchedSurvives (ADR 0013): touching accessed_at
// (as get_memory or a search hit does through TouchMemoryAccess) resets a
// memory's expiry clock even though it was created long ago.
func TestMemoryExpiryRecentlyFetchedSurvives(t *testing.T) {
	b := newTestBus(t)
	sam := reg(t, b, "Sam")
	_, _ = b.CreateChannel(sam, "mem", "memory")
	c, err := b.Send(sam, SendInput{Channel: "mem", Content: "old but touched"})
	if err != nil {
		t.Fatal(err)
	}
	expiry := time.Duration(b.cfg.MemoryExpiryHours) * time.Hour
	b.Now = func() time.Time { return time.Now().Add(expiry - time.Hour) }
	if err := b.TouchMemoryAccess([]int64{*c.MemoryID}); err != nil {
		t.Fatal(err)
	}
	b.Now = func() time.Time { return time.Now().Add(expiry + time.Hour) }
	if err := b.Heartbeat(); err != nil { // keep Sam registered past the clock jump
		t.Fatal(err)
	}
	b.Tick(context.Background())
	if _, err := b.GetMemory(sam, *c.MemoryID); err != nil {
		t.Fatalf("a recently fetched memory must survive expiry: %v", err)
	}
}

// TestMemoryExpiryZeroDisables (ADR 0013): memory_expiry_hours=0 means
// memories never expire.
func TestMemoryExpiryZeroDisables(t *testing.T) {
	b := newTestBus(t)
	b.cfg.MemoryExpiryHours = 0
	sam := reg(t, b, "Sam")
	_, _ = b.CreateChannel(sam, "mem", "memory")
	c, err := b.Send(sam, SendInput{Channel: "mem", Content: "never expires"})
	if err != nil {
		t.Fatal(err)
	}
	b.Now = func() time.Time { return time.Now().Add(1_000_000 * time.Hour) }
	if err := b.Heartbeat(); err != nil { // keep Sam registered past the clock jump
		t.Fatal(err)
	}
	b.Tick(context.Background())
	if _, err := b.GetMemory(sam, *c.MemoryID); err != nil {
		t.Fatalf("memory_expiry_hours=0 must disable memory expiry: %v", err)
	}
}

func TestLeaseAllowsOneProcess(t *testing.T) {
	b := newTestBus(t)
	other, _ := openSynced(b.cfg, b.log)
	defer func() { _ = other.Close() }()
	if !b.takeLease() {
		t.Fatal("first take must succeed")
	}
	if other.takeLease() {
		t.Fatal("second process must not take a live lease")
	}
	if !b.takeLease() {
		t.Fatal("owner may renew")
	}
	other.Now = func() time.Time { return time.Now().Add(3 * time.Minute) }
	if !other.takeLease() {
		t.Fatal("expired lease must be takeable")
	}
}

// hygieneTick moves the clock to t0+d, keeps Sam's session alive past the
// jump and runs one maintenance tick.
func hygieneTick(t *testing.T, b *Bus, t0 time.Time, d time.Duration) {
	t.Helper()
	clockAt(b, t0, d)
	if err := b.Heartbeat(); err != nil {
		t.Fatal(err)
	}
	b.Tick(context.Background())
}

// isPruned reports whether memory id's row is soft-pruned, with its reason.
func isPruned(t *testing.T, b *Bus, id int64) (bool, string) {
	t.Helper()
	s := stats(t, b, id)
	if s.PrunedAt == nil {
		if s.PrunedReason != nil {
			t.Fatalf("memory %d: pruned_reason set without pruned_at: %+v", id, s)
		}
		return false, ""
	}
	if s.PrunedReason == nil {
		t.Fatalf("memory %d: pruned_at set without pruned_reason: %+v", id, s)
	}
	return true, *s.PrunedReason
}

const hygH = time.Hour

// TestNoisePrune (#53, defaults): a never-used memory served 20 times is
// soft-pruned once its 720 h grace is strictly over, and stays searchable
// to the TUI.
func TestNoisePrune(t *testing.T) {
	b, sam, _ := memBus(t)
	t0 := time.Unix(1_800_000_000, 0)
	clockAt(b, t0, 0)
	id := remember(t, b, sam, "noisecorn fact")
	setAccess(t, b, id, "served_count=20, used_count=0")
	before := stats(t, b, id)

	hygieneTick(t, b, t0, 720*hygH)
	if p, _ := isPruned(t, b, id); p {
		t.Fatal("grace_from < now-720h is strict: must not prune at exactly 720 h")
	}
	hygieneTick(t, b, t0, 721*hygH)
	s := stats(t, b, id)
	if s.PrunedAt == nil || *s.PrunedAt != t0.Add(721*hygH).UnixMilli() || s.PrunedReason == nil || *s.PrunedReason != "noise" {
		t.Fatalf("want pruned now with reason noise: %+v", s)
	}
	if s.AccessedAt != before.AccessedAt {
		t.Fatalf("pruning must not touch accessed_at: %d -> %d", before.AccessedAt, s.AccessedAt)
	}
	if _, err := b.GetMemory(sam, id); err == nil || !strings.Contains(err.Error(), "not_found") {
		t.Fatalf("GetMemory of a pruned memory must be not_found, got %v", err)
	}
	r, err := b.SearchAll(sam, SearchInput{Query: "noisecorn"})
	if err != nil || !hasHit(r.Hits, id) {
		t.Fatalf("SearchAll must still find a pruned memory (FTS row kept): %+v %v", r.Hits, err)
	}
	var live int
	if err := b.db.QueryRow("SELECT count(*) FROM messages WHERE memory_id=? AND tombstone=0", id).Scan(&live); err != nil || live != 1 {
		t.Fatalf("the message row must stay live: %d %v", live, err)
	}
}

// TestNoiseNeedsServesAndZeroUsed: too few serves, or any USED report,
// protects a memory.
func TestNoiseNeedsServesAndZeroUsed(t *testing.T) {
	b, sam, _ := memBus(t)
	t0 := time.Unix(1_800_000_000, 0)
	clockAt(b, t0, 0)
	few := remember(t, b, sam, "few serves")
	used := remember(t, b, sam, "used once")
	setAccess(t, b, few, "served_count=19, used_count=0")
	setAccess(t, b, used, "served_count=500, used_count=1")
	hygieneTick(t, b, t0, 721*hygH)
	for name, id := range map[string]int64{"19 serves": few, "used once": used} {
		if p, _ := isPruned(t, b, id); p {
			t.Errorf("%s must not be pruned", name)
		}
	}
}

// TestNoiseCountsServesSinceGraceStart: serves before grace_served_base do
// not count.
func TestNoiseCountsServesSinceGraceStart(t *testing.T) {
	b, sam, _ := memBus(t)
	t0 := time.Unix(1_800_000_000, 0)
	clockAt(b, t0, 0)
	nineteen := remember(t, b, sam, "nineteen since")
	twenty := remember(t, b, sam, "twenty since")
	setAccess(t, b, nineteen, "served_count=34, grace_served_base=15")
	setAccess(t, b, twenty, "served_count=35, grace_served_base=15")
	hygieneTick(t, b, t0, 721*hygH)
	if p, _ := isPruned(t, b, nineteen); p {
		t.Error("19 serves since the grace start must not prune")
	}
	if p, r := isPruned(t, b, twenty); !p || r != "noise" {
		t.Errorf("20 serves since the grace start must prune as noise: %v %q", p, r)
	}
}

// TestIncorrectPrune: the boundaries of the incorrect rule.
func TestIncorrectPrune(t *testing.T) {
	t0 := time.Unix(1_800_000_000, 0)
	f := t0.Add(hygH).UnixMilli() // flag time F
	cases := []struct {
		name   string
		served int
		usedAt any // nil or ms
		now    time.Duration
		want   bool
	}{
		{"16 serves 337h", 16, nil, 338 * hygH, true},
		{"15 serves is not more than 5", 15, nil, 338 * hygH, false},
		{"336h exactly", 16, nil, 337 * hygH, false},
		{"used_at == F", 16, f, 338 * hygH, false},
		{"used_at == F-1", 16, f - 1, 338 * hygH, true},
		{"used_at == F+1", 16, f + 1, 338 * hygH, false},
		{"no serve since the flag", 10, nil, 5001 * hygH, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			b, sam, _ := memBus(t)
			clockAt(b, t0, 0)
			id := remember(t, b, sam, "flagged fact")
			// Keep the noise rule out of the way: it is tested on its own.
			b.cfg.MemoryNoiseServes = 0
			used := 1
			if c.usedAt == nil {
				used = 0
			}
			setAccess(t, b, id, "served_count=?, used_count=?, used_at=?, incorrect_at=?, incorrect_by='Kim', incorrect_served_base=10", c.served, used, c.usedAt, f)
			hygieneTick(t, b, t0, c.now)
			p, r := isPruned(t, b, id)
			if p != c.want || (p && r != "incorrect") {
				t.Fatalf("pruned=%v reason=%q, want pruned=%v (reason incorrect)", p, r, c.want)
			}
		})
	}
}

// TestBothRulesMatchReasonIncorrect: a row eligible for both rules is
// attributed to the incorrect rule, which runs first.
func TestBothRulesMatchReasonIncorrect(t *testing.T) {
	b, sam, _ := memBus(t)
	t0 := time.Unix(1_800_000_000, 0)
	clockAt(b, t0, 0)
	id := remember(t, b, sam, "both rules")
	f := t0.Add(hygH).UnixMilli()
	setAccess(t, b, id, "served_count=30, used_count=0, incorrect_at=?, incorrect_by='Kim', incorrect_served_base=10", f)
	hygieneTick(t, b, t0, 1000*hygH)
	if p, r := isPruned(t, b, id); !p || r != "incorrect" {
		t.Fatalf("want pruned as incorrect, got %v %q", p, r)
	}
}

// TestHygieneZeroDisables: either key of a rule at 0 turns that rule off and
// leaves the other running.
func TestHygieneZeroDisables(t *testing.T) {
	for _, tc := range []struct {
		name         string
		set          func(*Bus)
		noiseSurvive bool
	}{
		{"noise grace 0", func(b *Bus) { b.cfg.MemoryNoiseGraceHours = 0 }, true},
		{"noise serves 0", func(b *Bus) { b.cfg.MemoryNoiseServes = 0 }, true},
		{"incorrect hours 0", func(b *Bus) { b.cfg.MemoryIncorrectPruneHours = 0 }, false},
		{"incorrect serves 0", func(b *Bus) { b.cfg.MemoryIncorrectPruneServes = 0 }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, sam, _ := memBus(t)
			t0 := time.Unix(1_800_000_000, 0)
			clockAt(b, t0, 0)
			noise := remember(t, b, sam, "noise row")
			incorrect := remember(t, b, sam, "incorrect row")
			setAccess(t, b, noise, "served_count=20, used_count=0")
			f := t0.Add(hygH).UnixMilli()
			setAccess(t, b, incorrect, "served_count=16, used_count=1, used_at=?, incorrect_at=?, incorrect_by='Kim', incorrect_served_base=10", f-1, f)
			tc.set(b)
			hygieneTick(t, b, t0, 721*hygH)
			np, _ := isPruned(t, b, noise)
			ip, _ := isPruned(t, b, incorrect)
			if np == tc.noiseSurvive || ip != tc.noiseSurvive {
				t.Fatalf("noise pruned=%v incorrect pruned=%v with %s", np, ip, tc.name)
			}
		})
	}
}

// TestHygieneSecondTickIsNoop: a pruned row is never re-pruned, so its
// timestamp and reason stay.
func TestHygieneSecondTickIsNoop(t *testing.T) {
	b, sam, _ := memBus(t)
	t0 := time.Unix(1_800_000_000, 0)
	clockAt(b, t0, 0)
	id := remember(t, b, sam, "prune once")
	setAccess(t, b, id, "served_count=20")
	hygieneTick(t, b, t0, 721*hygH)
	first := stats(t, b, id)
	if first.PrunedAt == nil {
		t.Fatal("setup: not pruned")
	}
	hygieneTick(t, b, t0, 722*hygH)
	second := stats(t, b, id)
	if *second.PrunedAt != *first.PrunedAt || *second.PrunedReason != *first.PrunedReason {
		t.Fatalf("second tick changed the prune: %+v -> %+v", first, second)
	}
}

// TestHygienePrunesMoreThanOneChunk: more than cleanupChunk eligible rows
// are all pruned in a single tick.
func TestHygienePrunesMoreThanOneChunk(t *testing.T) {
	b, sam, _ := memBus(t)
	t0 := time.Unix(1_800_000_000, 0)
	clockAt(b, t0, 0)
	remember(t, b, sam, "anchor")
	tx, err := b.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 1001; i++ {
		if _, err := tx.Exec("INSERT INTO memory_access (memory_id, accessed_at, served_count, grace_from) VALUES (?, ?, 20, 1)", 100000+i, t0.UnixMilli()); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	hygieneTick(t, b, t0, 721*hygH)
	var left int
	if err := b.db.QueryRow("SELECT count(*) FROM memory_access WHERE pruned_at IS NULL AND memory_id>100000").Scan(&left); err != nil || left != 0 {
		t.Fatalf("unpruned eligible rows left: %d %v", left, err)
	}
}

// TestPrunedMemoryStillExpiresAtOneYear: pruning does not exempt a memory
// from ADR 0013's expiry.
func TestPrunedMemoryStillExpiresAtOneYear(t *testing.T) {
	b, sam, _ := memBus(t)
	t0 := time.Unix(1_800_000_000, 0)
	clockAt(b, t0, 0)
	id := remember(t, b, sam, "expire after prune")
	setAccess(t, b, id, "served_count=20")
	hygieneTick(t, b, t0, 721*hygH)
	if p, _ := isPruned(t, b, id); !p {
		t.Fatal("setup: not pruned")
	}
	hygieneTick(t, b, t0, 8761*hygH)
	var n, tomb int
	if err := b.db.QueryRow("SELECT count(*) FROM memory_access WHERE memory_id=?", id).Scan(&n); err != nil || n != 0 {
		t.Fatalf("memory_access row must be gone: %d %v", n, err)
	}
	if err := b.db.QueryRow("SELECT tombstone FROM messages WHERE memory_id=?", id).Scan(&tomb); err != nil || tomb != 1 {
		t.Fatalf("message must be tombstoned: %d %v", tomb, err)
	}
}

// TestEditRestartsNoiseGrace: an edit restarts both the grace clock and the
// serve baseline.
func TestEditRestartsNoiseGrace(t *testing.T) {
	b, sam, _ := memBus(t)
	t0 := time.Unix(1_800_000_000, 0)
	clockAt(b, t0, 0)
	id := remember(t, b, sam, "edit me")
	setAccess(t, b, id, "served_count=20")
	e := 719 * hygH
	clockAt(b, t0, e)
	if _, err := b.EditMemory(sam, EditInput{ID: id, Content: "edited"}); err != nil {
		t.Fatal(err)
	}
	hygieneTick(t, b, t0, 721*hygH)
	if p, _ := isPruned(t, b, id); p {
		t.Fatal("grace restarts at the edit: not prunable at t0+721h")
	}
	hygieneTick(t, b, t0, e+721*hygH)
	if p, _ := isPruned(t, b, id); p {
		t.Fatal("the edit reset grace_served_base: no new serves, so not prunable")
	}
	for i := 0; i < 20; i++ {
		if err := b.TouchMemoryAccess([]int64{id}); err != nil {
			t.Fatal(err)
		}
	}
	hygieneTick(t, b, t0, e+722*hygH)
	if p, r := isPruned(t, b, id); !p || r != "noise" {
		t.Fatalf("20 serves since the edit must prune as noise: %v %q", p, r)
	}
}

// TestTickBackfillsZeroGraceFrom (#58 item 1): a row an old binary wrote with
// grace_from=0 gets its grace started by the tick instead of being pruned.
func TestTickBackfillsZeroGraceFrom(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(*Bus)
	}{
		{"default rules", func(*Bus) {}},
		{"rules disabled", func(b *Bus) {
			b.cfg.MemoryNoiseGraceHours = 0
			b.cfg.MemoryIncorrectPruneHours = 0
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, sam, _ := memBus(t)
			t0 := time.Unix(1_800_000_000, 0)
			clockAt(b, t0, 0)
			tc.set(b)
			id := remember(t, b, sam, "row an old binary wrote")
			setAccess(t, b, id, "grace_from=0, grace_served_base=0, served_count=25")
			hygieneTick(t, b, t0, hygH)
			s := stats(t, b, id)
			if s.PrunedAt != nil || s.GraceFrom != t0.Add(hygH).UnixMilli() || s.GraceServedBase != 25 {
				t.Fatalf("after the first tick: %+v", s)
			}
			hygieneTick(t, b, t0, 2*hygH)
			s2 := stats(t, b, id)
			if s2.GraceFrom != s.GraceFrom || s2.GraceServedBase != s.GraceServedBase {
				t.Fatalf("second tick changed the backfill: %+v -> %+v", s, s2)
			}
		})
	}
}

// TestMemoryHygieneStopsOnCancelledContext: a cancelled context ends the
// rule loops without error and without pruning (#58 item 11).
func TestMemoryHygieneStopsOnCancelledContext(t *testing.T) {
	b, sam, _ := memBus(t)
	t0 := time.Unix(1_800_000_000, 0)
	clockAt(b, t0, 0)
	id := remember(t, b, sam, "noise row")
	setAccess(t, b, id, "served_count=20, used_count=0")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := b.memoryHygiene(ctx, t0.Add(721*hygH).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if p, _ := isPruned(t, b, id); p {
		t.Fatal("a cancelled context must not prune")
	}
}

// TestSweepOrphanMemoryAccess (#61): a memory_access row whose memory_id has
// no message is removed; rows of live, pruned and tombstoned-with-message
// memories stay; a second sweep changes nothing.
func TestSweepOrphanMemoryAccess(t *testing.T) {
	b, sam, _ := memBus(t)
	t0 := time.Unix(1_800_000_000, 0)
	clockAt(b, t0, 0)
	live := remember(t, b, sam, "live")
	pruned := remember(t, b, sam, "pruned")
	setAccess(t, b, pruned, "pruned_at=5, pruned_reason='noise'")
	tomb := remember(t, b, sam, "tombstoned")
	if err := b.DeleteMemory(sam, tomb, ""); err != nil {
		t.Fatal(err)
	}
	// Tombstoning dropped its row; a stray row for a tombstoned memory that
	// still has its message must also survive.
	if _, err := b.db.Exec("INSERT INTO memory_access(memory_id, accessed_at, grace_from) VALUES(?,1,1)", tomb); err != nil {
		t.Fatal(err)
	}
	const orphanID = 987654
	if _, err := b.db.Exec("INSERT INTO memory_access(memory_id, accessed_at, grace_from) VALUES(?,1,1)", orphanID); err != nil {
		t.Fatal(err)
	}
	count := func() (n, orphans int) {
		if err := b.db.QueryRow("SELECT count(*), count(*) FILTER (WHERE memory_id=?) FROM memory_access", orphanID).Scan(&n, &orphans); err != nil {
			t.Fatal(err)
		}
		return
	}
	if err := b.sweepOrphanMemoryAccess(context.Background()); err != nil {
		t.Fatal(err)
	}
	n, o := count()
	if o != 0 || n != 3 {
		t.Fatalf("after sweep: %d rows, %d orphans, want 3 and 0", n, o)
	}
	stats(t, b, live)
	stats(t, b, pruned)
	stats(t, b, tomb)
	if err := b.sweepOrphanMemoryAccess(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n2, _ := count(); n2 != n {
		t.Fatalf("second sweep changed row count %d -> %d", n, n2)
	}
}

// TestTickSweepsOrphanMemoryAccess: the maintenance tick runs the sweep.
func TestTickSweepsOrphanMemoryAccess(t *testing.T) {
	b, _, _ := memBus(t)
	t0 := time.Unix(1_800_000_000, 0)
	clockAt(b, t0, 0)
	if _, err := b.db.Exec("INSERT INTO memory_access(memory_id, accessed_at, grace_from) VALUES(987654,1,1)"); err != nil {
		t.Fatal(err)
	}
	hygieneTick(t, b, t0, hygH)
	var n int
	if err := b.db.QueryRow("SELECT count(*) FROM memory_access WHERE memory_id=987654").Scan(&n); err != nil || n != 0 {
		t.Fatalf("orphan rows after tick: %d err=%v", n, err)
	}
}

// TestSweepOrphanMemoryAccessIdleTakesNoWrite: with nothing to delete the
// sweep only reads, so it succeeds while another connection holds the write
// lock; with an orphan present the same call blocks on the lock until it is
// released, proving the check is meaningful.
func TestSweepOrphanMemoryAccessIdleTakesNoWrite(t *testing.T) {
	b, sam, _ := memBus(t)
	remember(t, b, sam, "live")
	ctx := context.Background()
	c, err := b.sqldb.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if _, err := c.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = c.ExecContext(ctx, "ROLLBACK") }()
	if err := b.sweepOrphanMemoryAccess(ctx); err != nil {
		t.Fatalf("idle sweep must not need the write lock: %v", err)
	}
	// The orphan is invisible to the sweep until committed; commit, then
	// re-take the lock so the delete has to wait for it.
	if _, err := c.ExecContext(ctx, "INSERT INTO memory_access(memory_id, accessed_at, grace_from) VALUES(987654,1,1)"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ExecContext(ctx, "COMMIT"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- b.sweepOrphanMemoryAccess(ctx) }()
	select {
	case err := <-done:
		t.Fatalf("sweep with an orphan finished while the write lock was held: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if _, err := c.ExecContext(ctx, "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var n int
	if err := b.db.QueryRow("SELECT count(*) FROM memory_access WHERE memory_id=987654").Scan(&n); err != nil || n != 0 {
		t.Fatalf("orphan rows after sweep: %d err=%v", n, err)
	}
}

// TestSweepOrphanMemoryAccessCanceledContextDeletesNothing: a tick whose
// context is already done stops before the first chunk (loopChunks), leaving
// the orphan for the next tick; the same sweep with a live context removes it.
func TestSweepOrphanMemoryAccessCanceledContextDeletesNothing(t *testing.T) {
	b, _, _ := memBus(t)
	if _, err := b.db.Exec("INSERT INTO memory_access(memory_id, accessed_at, grace_from) VALUES(987654,1,1)"); err != nil {
		t.Fatal(err)
	}
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := b.sweepOrphanMemoryAccess(cctx); err != nil {
		t.Fatalf("a canceled sweep stops quietly: %v", err)
	}
	count := func() (n int) {
		if err := b.db.QueryRow("SELECT count(*) FROM memory_access WHERE memory_id=987654").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if count() != 1 {
		t.Fatal("a canceled sweep deleted the orphan")
	}
	if err := b.sweepOrphanMemoryAccess(context.Background()); err != nil || count() != 0 {
		t.Fatalf("live sweep: err=%v rows=%d", err, count())
	}
}

// TestBackfillGraceFromIdleTakesNoWrite (#62 item 1): with no
// grace_from=0 row the backfill is read-only, so backfillGraceFrom
// succeeds while another connection holds the write lock; with such a row
// it blocks on the lock until released, proving the check is meaningful.
func TestBackfillGraceFromIdleTakesNoWrite(t *testing.T) {
	b, sam, _ := memBus(t)
	id := remember(t, b, sam, "live")
	ctx := context.Background()
	c, err := b.sqldb.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if _, err := c.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = c.ExecContext(ctx, "ROLLBACK") }()
	if err := b.backfillGraceFrom(b.nowMs()); err != nil {
		t.Fatalf("idle backfill must not need the write lock: %v", err)
	}
	if _, err := c.ExecContext(ctx, "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	setAccess(t, b, id, "grace_from=0")
	if _, err := c.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- b.backfillGraceFrom(b.nowMs()) }()
	select {
	case err := <-done:
		t.Fatalf("backfill with a grace_from=0 row finished while the write lock was held: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if _, err := c.ExecContext(ctx, "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if g := stats(t, b, id).GraceFrom; g == 0 {
		t.Fatal("backfill did not set grace_from")
	}
}

// TestTickPrunesHandoffsAndBindings: expired handoffs go; a binding idle past
// cursor_idle_hours goes unless a session row still holds its key.
func TestTickPrunesHandoffsAndBindings(t *testing.T) {
	b := newTestBus(t)
	now := b.nowMs()
	old := now - int64(b.cfg.CursorIdleHours+1)*3_600_000
	ho := "INSERT INTO hook_handoffs(session_key,harness_pid,harness_start,authorized_root,suggested_name,created_at,expires_at) VALUES(?,1,1,'/r','Sam',1,?)"
	mustExec(t, b.sqldb, ho, "expired", now-1000)
	mustExec(t, b.sqldb, ho, "fresh", now+3_600_000)
	bi := "INSERT INTO session_bindings(session_key,sender,owner,binding_epoch,updated_at) VALUES(?,'Sam','o',1,?)"
	mustExec(t, b.sqldb, bi, "stale", old)
	mustExec(t, b.sqldb, bi, "held", old)
	mustExec(t, b.sqldb, bi, "recent", now)
	mustExec(t, b.sqldb, "INSERT INTO sessions(sender,context,owner,heartbeat,registered_at,session_key) VALUES('Holder','c','o',?,?,'held')", now, now)
	b.Tick(context.Background())
	if n := countRows(t, b, "SELECT count(*) FROM hook_handoffs WHERE session_key='expired'"); n != 0 {
		t.Fatal("expired handoff survived")
	}
	if n := countRows(t, b, "SELECT count(*) FROM hook_handoffs WHERE session_key='fresh'"); n != 1 {
		t.Fatal("unexpired handoff was pruned")
	}
	if n := countRows(t, b, "SELECT count(*) FROM session_bindings WHERE session_key='stale'"); n != 0 {
		t.Fatal("idle unheld binding survived")
	}
	for _, k := range []string{"held", "recent"} {
		if n := countRows(t, b, "SELECT count(*) FROM session_bindings WHERE session_key=?", k); n != 1 {
			t.Fatalf("binding %q was pruned", k)
		}
	}
}
