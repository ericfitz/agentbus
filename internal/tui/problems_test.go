package tui

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/ericfitz/agentbus/internal/bus"
	"github.com/ericfitz/agentbus/internal/mcpserver"
)

var t0 = time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)

// healthyFixture is a fixture with an injected clock at t0, a TUI that
// started long ago, and a healthy lease (20 s interval, ticked just now).
func healthyFixture(t *testing.T) (*fixture, *time.Time) {
	t.Helper()
	f := newFixture(t)
	clk := t0
	f.m.now = func() time.Time { return clk }
	f.m.startedAt = t0.Add(-time.Hour)
	f.m.width = 100
	f.m.mode = modeNormal
	f.m.status = bus.Status{Maintenance: bus.Maintenance{
		HolderKind: "tui", HolderVersion: "1.23.0", HolderPID: 42, Self: true,
		IntervalSeconds: 20, ExpiresAt: t0.Add(40 * time.Second).UnixMilli(), LastTickAt: t0.UnixMilli(),
	}}
	f.m.statusErr, f.m.receiveErr = nil, nil
	// newFixture's first refresh ran on the wall clock. Its tracking state
	// would put backlogSince in this fake clock's future once the real time
	// passes t0, so start the fake clock with none.
	f.m.lastRefreshAt, f.m.backlogSince, f.m.wakeAt = time.Time{}, time.Time{}, time.Time{}
	f.m.backlogSeen, f.m.backlogLast = false, 0
	return f, &clk
}

func names(ps []problem) string {
	var n []string
	for _, p := range ps {
		n = append(n, p.name)
	}
	return strings.Join(n, ",")
}

func bar(f *fixture) string { return ansi.Strip(f.m.renderStatusBar()) }

func TestProblemsNone(t *testing.T) {
	f, _ := healthyFixture(t)
	if ps := f.m.problems(f.m.clock()); len(ps) != 0 {
		t.Fatalf("problems: %v", ps)
	}
	if b := bar(f); !strings.Contains(b, "● ok") {
		t.Fatalf("bar: %q", b)
	}
}

func TestProblemsEmbeddingFailing(t *testing.T) {
	f, _ := healthyFixture(t)
	f.m.c.cfg.EmbeddingEndpoint = "http://embeddings.invalid"
	f.m.status.EmbeddingError = "boom"
	if got := names(f.m.problems(f.m.clock())); got != "embedding" {
		t.Fatalf("problems: %q", got)
	}
	if b := bar(f); !strings.Contains(b, "▲ embedding failing · h for health") {
		t.Fatalf("bar: %q", b)
	}
	f.m.status.EmbeddingError = ""
	f.m.search.semanticDown = true
	if b := bar(f); !strings.Contains(b, "▲ embedding unreachable · h for health") {
		t.Fatalf("bar: %q", b)
	}
}

// statusWith builds a status message stamped with the fixture model's next
// request number, as statusCmd stamps its own.
func statusWith(f *fixture, m bus.Maintenance, backlog int64) statusMsg {
	f.m.statusReq++
	return statusMsg{st: bus.Status{EmbeddingBacklog: backlog, Maintenance: m}, req: f.m.statusReq}
}

func TestProblemsBacklogDraining(t *testing.T) {
	f, clk := healthyFixture(t)
	mt := f.m.status.Maintenance
	f.m.onStatus(statusWith(f, mt, 10))
	*clk = clk.Add(4 * time.Minute)
	f.m.onStatus(statusWith(f, mt, 5))
	*clk = clk.Add(4 * time.Minute) // 8 min since first sample, 4 since the decrease
	mt.ExpiresAt, mt.LastTickAt = clk.Add(time.Minute).UnixMilli(), clk.UnixMilli()
	f.m.onStatus(statusWith(f, mt, 5))
	if ps := f.m.problems(f.m.clock()); len(ps) != 0 {
		t.Fatalf("problems: %v", ps)
	}
}

func TestProblemsBacklogStuck(t *testing.T) {
	f, clk := healthyFixture(t)
	mt := f.m.status.Maintenance
	f.m.onStatus(statusWith(f, mt, 10))
	for range 11 { // 30 s refreshes (under 2 intervals) keep the lease fresh and are no wake
		*clk = clk.Add(30 * time.Second)
		mt.ExpiresAt, mt.LastTickAt = clk.Add(time.Minute).UnixMilli(), clk.UnixMilli()
		f.m.onStatus(statusWith(f, mt, 10))
	}
	if got := names(f.m.problems(f.m.clock())); got != "backlog" {
		t.Fatalf("problems: %q", got)
	}
}

func TestProblemsMaintenanceExpired(t *testing.T) {
	f, clk := healthyFixture(t)
	*clk = clk.Add(5 * time.Minute)
	if got := names(f.m.problems(f.m.clock())); got != "maintenance" {
		t.Fatalf("problems: %q", got)
	}
	if b := bar(f); !strings.Contains(b, "no maintenance holder") {
		t.Fatalf("bar: %q", b)
	}
	// Alive lease whose holder stopped ticking.
	f.m.status.Maintenance.ExpiresAt = clk.Add(time.Hour).UnixMilli()
	if b := bar(f); !strings.Contains(b, "maintenance stalled") {
		t.Fatalf("bar: %q", b)
	}
}

func TestProblemsMaintenanceGraceAfterStart(t *testing.T) {
	f, clk := healthyFixture(t)
	*clk = clk.Add(5 * time.Minute)
	f.m.startedAt = clk.Add(-10 * time.Second) // under one 20 s interval
	if ps := f.m.problems(f.m.clock()); len(ps) != 0 {
		t.Fatalf("problems: %v", ps)
	}
	*clk = clk.Add(11 * time.Second)
	if got := names(f.m.problems(f.m.clock())); got != "maintenance" {
		t.Fatalf("after grace: %q", got)
	}
}

func TestProblemsMaintenanceGraceAfterWake(t *testing.T) {
	f, clk := healthyFixture(t)
	mt := f.m.status.Maintenance
	f.m.onStatus(statusWith(f, mt, 0))
	*clk = clk.Add(10 * time.Minute)   // asleep: refresh gap far over 2 intervals
	f.m.onStatus(statusWith(f, mt, 0)) // lease is now stale
	if ps := f.m.problems(f.m.clock()); len(ps) != 0 {
		t.Fatalf("problems right after wake: %v", ps)
	}
	*clk = clk.Add(21 * time.Second)
	if got := names(f.m.problems(f.m.clock())); got != "maintenance" {
		t.Fatalf("one interval after wake: %q", got)
	}
}

func TestProblemsSeveral(t *testing.T) {
	f, _ := healthyFixture(t)
	f.m.width = 140 // the summary shrinks before the hints do
	f.m.c.cfg.EmbeddingEndpoint = "http://embeddings.invalid"
	f.m.status.EmbeddingError = "boom"
	f.m.status.Notice = "disk nearly full"
	if b := bar(f); !strings.Contains(b, "▲ 2 problems: embedding, notice · h for health") {
		t.Fatalf("bar: %q", b)
	}
}

func TestProblemsOrderAndStatusReceive(t *testing.T) {
	f, _ := healthyFixture(t)
	f.m.status.Notice = "x"
	f.m.statusErr = errBoom
	f.m.receiveErr = errBoom
	if got := names(f.m.problems(f.m.clock())); got != "notice,status,receive" {
		t.Fatalf("problems: %q", got)
	}
}

type boomErr struct{}

func (boomErr) Error() string { return "boom" }

var errBoom = boomErr{}

func TestStatusBarHintOrderFixed(t *testing.T) {
	f, _ := healthyFixture(t)
	hints := []string{"h health", "? help", "/ search", "q quit"}
	check := func() {
		t.Helper()
		b := bar(f)
		last := -1
		for _, w := range hints {
			i := strings.Index(b, w)
			if i <= last {
				t.Fatalf("width %d: hint %q out of order or missing in %q", f.m.width, w, b)
			}
			last = i
		}
	}
	for _, w := range []int{140, 120, 80, 60, 40} {
		f.m.width = w
		check()
	}
	f.m.status.Notice = "x"
	f.m.receiveErr = errBoom
	for _, w := range []int{140, 120, 80, 60, 40} {
		f.m.width = w
		check()
	}
	// At width 20 the row is cut by design (renderStatusBar): the hints still
	// present stay in the fixed order and "h health" comes first.
	f.m.width = 20
	b := bar(f)
	if !strings.Contains(b, "h health") {
		t.Fatalf("width 20: %q lost the first hint", b)
	}
	last := -1
	for _, w := range hints {
		i := strings.Index(b, w)
		if i < 0 {
			continue
		}
		if i <= last {
			t.Fatalf("width 20: hint %q out of order in %q", w, b)
		}
		last = i
	}
}

func TestStatusBarNarrowStaysOneRow(t *testing.T) {
	f, _ := healthyFixture(t)
	f.m.status.Notice = "x"
	f.m.statusErr = errBoom
	f.m.receiveErr = errBoom
	for _, w := range []int{120, 80, 60, 40, 20} {
		f.m.width = w
		r := f.m.renderStatusBar()
		if strings.Contains(r, "\n") || lipgloss.Width(r) > w {
			t.Fatalf("width %d: %q", w, r)
		}
	}
}

func TestHealthShowsMaintenance(t *testing.T) {
	f, _ := healthyFixture(t)
	f.m.c.ticking = false
	f.m.status.Notice = "disk nearly full"
	lines := ansi.Strip(strings.Join(f.m.healthLines(), "\n"))
	for _, want := range []string{"maintenance", "tui", "1.23.0", "42", "this TUI", "not ticking: embedding key missing"} {
		if !strings.Contains(lines, want) {
			t.Errorf("health lacks %q:\n%s", want, lines)
		}
	}
	for _, l := range strings.Split(lines, "\n") {
		if strings.Contains(l, "disk nearly full") && !strings.Contains(l, "▲") {
			t.Errorf("notice line lacks ▲: %q", l)
		}
	}
	f.m.c.ticking = true
	if strings.Contains(ansi.Strip(strings.Join(f.m.healthLines(), "\n")), "not ticking") {
		t.Error("ticking TUI reported as not ticking")
	}
}

func TestProblemsBacklogWakeResetsClock(t *testing.T) {
	f, clk := healthyFixture(t)
	mt := f.m.status.Maintenance
	refresh := func(d time.Duration, backlog int64) {
		*clk = clk.Add(d)
		mt.ExpiresAt, mt.LastTickAt = clk.Add(time.Minute).UnixMilli(), clk.UnixMilli()
		f.m.onStatus(statusWith(f, mt, backlog))
	}
	f.m.onStatus(statusWith(f, mt, 10))
	refresh(30*time.Second, 10)
	refresh(10*time.Minute, 10) // asleep
	if hasProblem(f.m.problems(f.m.clock()), "backlog") {
		t.Fatal("backlog fired right after wake")
	}
	for range 10 {
		refresh(30*time.Second, 10)
	}
	if !hasProblem(f.m.problems(f.m.clock()), "backlog") {
		t.Fatal("backlog should fire after 5 minutes of refreshes post-wake")
	}
}

func TestStatusBarDropsIdentityBeforeTruncatingSummary(t *testing.T) {
	f, _ := healthyFixture(t)
	f.m.width = 80
	f.m.c.cfg.EmbeddingEndpoint = "http://embeddings.invalid"
	f.m.status.EmbeddingError = "boom"
	b := bar(f)
	if !strings.Contains(b, "▲ embedding failing · h for health") {
		t.Fatalf("summary truncated: %q", b)
	}
	last := -1
	for _, w := range []string{"h health", "? help", "/ search", "q quit"} {
		i := strings.LastIndex(b, w)
		if i <= last {
			t.Fatalf("hint %q out of order or missing in %q", w, b)
		}
		last = i
	}
	if lipgloss.Width(b) > 80 || strings.Contains(b, "agentbus ") {
		t.Fatalf("bar: %q", b)
	}
	f.m.status.EmbeddingError = ""
	f.m.c.cfg.EmbeddingEndpoint = ""
	if b := bar(f); !strings.Contains(b, "agentbus ") || !strings.Contains(b, "as eric") || !strings.Contains(b, "● ok") {
		t.Fatalf("no-problem bar: %q", b)
	}
}

func TestHealthLeaseExpiresNoneWhenNeverHeld(t *testing.T) {
	f, _ := healthyFixture(t)
	f.m.status.Maintenance = bus.Maintenance{IntervalSeconds: 20}
	h := ansi.Strip(strings.Join(f.m.healthLines(), "\n"))
	if !strings.Contains(h, "lease expires none") || strings.Contains(h, "1970") {
		t.Fatalf("health:\n%s", h)
	}
}

func TestHealthMarksMaintenanceAndEmbedding(t *testing.T) {
	f, clk := healthyFixture(t)
	f.m.c.cfg.EmbeddingEndpoint = "http://embeddings.invalid"
	f.m.status.EmbeddingError = "boom"
	*clk = clk.Add(5 * time.Minute) // lease expired
	lines := ansi.Strip(strings.Join(f.m.healthLines(), "\n"))
	for _, key := range []string{"maintenance ", "embeddings "} {
		found := false
		for _, l := range strings.Split(lines, "\n") {
			if strings.Contains(l, key) && strings.HasPrefix(strings.TrimSpace(l), "▲") {
				found = true
			}
		}
		if !found {
			t.Errorf("no ▲ line for %q:\n%s", key, lines)
		}
	}
}

// Monotonic readings stop during system sleep on macOS and Linux, so a
// clock carrying one cannot see a wake gap (wall-clock differences are what
// trackStatus compares).
func TestDefaultClockHasNoMonotonicReading(t *testing.T) {
	f := newFixture(t)
	for name, ts := range map[string]time.Time{
		"New clock":     f.m.clock(),
		"startedAt":     f.m.startedAt,
		"nil-now clock": Model{}.clock(),
	} {
		if strings.Contains(ts.String(), "m=") {
			t.Errorf("%s keeps a monotonic reading: %s", name, ts)
		}
	}
}

func TestHealthExpiredLeaseShowsNone(t *testing.T) {
	f, clk := healthyFixture(t)
	*clk = clk.Add(5 * time.Minute)
	lines := ansi.Strip(strings.Join(f.m.healthLines(), "\n"))
	if !strings.Contains(lines, "none (lease expired)") {
		t.Errorf("expired lease not reported as none:\n%s", lines)
	}
	if strings.Contains(lines, "1.23.0") {
		t.Errorf("expired lease still shows its recorded holder:\n%s", lines)
	}
}

func TestHealthMaintenanceIsFirstSection(t *testing.T) {
	f, _ := healthyFixture(t)
	lines := strings.Split(ansi.Strip(strings.Join(f.m.healthLines(), "\n")), "\n")
	if !strings.HasPrefix(strings.TrimLeft(lines[0], "▲ "), "maintenance") {
		t.Errorf("first health line is %q, want the maintenance section", lines[0])
	}
}

func TestProblemsSkipMaintenanceWhenStatusFailed(t *testing.T) {
	f, clk := healthyFixture(t)
	*clk = clk.Add(5 * time.Minute) // lease long expired in the stale status
	f.m.statusErr = errors.New("db locked")
	if got := names(f.m.problems(f.m.clock())); got != "status" {
		t.Fatalf("problems = %q, want only status", got)
	}
}

func TestUnstampedVersionLabel(t *testing.T) {
	f := newFixture(t)
	old := mcpserver.Version
	t.Cleanup(func() { mcpserver.Version = old })
	mcpserver.Version = "dev"
	if b := bar(f); !strings.Contains(b, "agentbus dev") || strings.Contains(b, "vdev") {
		t.Errorf("unstamped bar: %q", b)
	}
	if h := ansi.Strip(strings.Join(f.m.healthLines(), "\n")); !strings.Contains(h, "agentbus dev") || strings.Contains(h, "vdev") {
		t.Errorf("unstamped health: %s", h)
	}
	mcpserver.Version = "1.23.0"
	if b := bar(f); !strings.Contains(b, "agentbus v1.23.0") {
		t.Errorf("stamped bar: %q", b)
	}
}

// The bus treats a lease as live through its expires_at millisecond
// (Maintenance.Live); the health page and problem list must agree.
func TestLeaseLiveAtExactExpiry(t *testing.T) {
	f, clk := healthyFixture(t)
	*clk = time.UnixMilli(f.m.status.Maintenance.ExpiresAt)
	if _, bad := f.m.maintenanceProblem(*clk); bad {
		t.Error("lease at its exact expiry reported as a problem")
	}
	if h := ansi.Strip(strings.Join(f.m.healthLines(), "\n")); strings.Contains(h, "lease expired") {
		t.Errorf("lease at its exact expiry shown as expired:\n%s", h)
	}
	*clk = clk.Add(time.Millisecond)
	if _, bad := f.m.maintenanceProblem(*clk); !bad {
		t.Error("lease 1 ms past expiry not reported")
	}
}
