package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentbus/internal/bus"
	"github.com/ericfitz/agentbus/internal/config"
	"github.com/ericfitz/agentbus/internal/procs"
)

func upgradeOpts(cfg config.Config, goos string, mech InstallMechanism) UpgradeOptions {
	return UpgradeOptions{Config: cfg, Build: "1.0.0", OS: goos, Install: mech, Poll: 10 * time.Millisecond}
}

var (
	homebrew = InstallMechanism{"homebrew", "brew upgrade agentbus"}
	scoop    = InstallMechanism{"scoop", "scoop update agentbus"}
)

// runUpgrade runs Upgrade in the background and returns its output and result.
func runUpgrade(ctx context.Context, o UpgradeOptions) (*syncBuf, <-chan error) {
	out := &syncBuf{}
	done := make(chan error, 1)
	go func() { done <- Upgrade(ctx, o, out) }()
	return out, done
}

func waitFor(t *testing.T, out *syncBuf, want string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(out.String(), want) {
		if time.Now().After(deadline) {
			t.Fatalf("output never had %q:\n%s", want, out.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func waitDone(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Upgrade did not return")
	}
}

func ctxT(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func replyReady(t *testing.T, p *bus.Bus, as, text string) {
	t.Helper()
	if _, err := p.Send(as, bus.SendInput{Channel: bus.DMChannel(bus.CoordinatorName), Content: text}); err != nil {
		t.Fatal(err)
	}
}

func TestUpgradeUnixFlow(t *testing.T) {
	cfg := freshCfg(t)
	peer := peerBus(t, cfg, "repo")
	other := peerBus(t, cfg, "api") // keeps the drain draining after repo replies
	out, done := runUpgrade(ctxT(t), upgradeOpts(cfg, "darwin", homebrew))
	waitFor(t, out, "Install the new version now, while agents pause: run `brew upgrade agentbus`")
	waitFor(t, out, "pending  repo")
	if strings.Contains(out.String(), "ready") {
		t.Fatalf("ready before the peer replied:\n%s", out.String())
	}
	replyReady(t, peer, "repo", "checkpointed")
	waitFor(t, out, "ready  repo  checkpointed")
	waitFor(t, out, "1 of 2 done; deadline in")
	replyReady(t, other, "api", "parked")
	waitFor(t, out, "final: restart instructions sent")
	if err := peer.EndSessions(); err != nil {
		t.Fatal(err)
	}
	if err := other.EndSessions(); err != nil {
		t.Fatal(err)
	}
	waitDone(t, done)
	for _, want := range []string{"upgrade drain #1 started; deadline ", "(30m)", "upgrade drain #1 finished: 0 restarted, 2 exited."} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %q:\n%s", want, out.String())
		}
	}
}

func TestUpgradeWindowsFlow(t *testing.T) {
	cfg := freshCfg(t)
	peer := peerBus(t, cfg, "repo")
	out, done := runUpgrade(ctxT(t), upgradeOpts(cfg, "windows", scoop))
	waitFor(t, out, "Do not install yet")
	replyReady(t, peer, "repo", "checkpointed")
	waitFor(t, out, "waiting for 1 session(s) and 0 wait(s) to exit")
	// A live wait pidfile, in place before the last row goes, keeps the
	// command waiting after every row is gone.
	pid := os.Getpid()
	pf := filepath.Join(cfg.DataDirectory, "wait", "repo.pid")
	if err := os.MkdirAll(filepath.Dir(pf), 0o755); err != nil {
		t.Fatal(err)
	}
	rec := fmt.Sprintf("%d %d\n", pid, procs.Self(procs.System, pid).Start)
	if err := os.WriteFile(pf, []byte(rec), 0o600); err != nil {
		t.Fatal(err)
	}
	// A session registered again after final_at keeps the wait going too.
	if err := peer.EndSessions(); err != nil {
		t.Fatal(err)
	}
	again := peerBus(t, cfg, "repo2")
	waitFor(t, out, "waiting for 1 session(s) and 1 wait(s) to exit")
	if err := again.EndSessions(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, out, "waiting for 0 session(s) and 1 wait(s) to exit")
	select {
	case err := <-done:
		t.Fatalf("returned while a wait ran: %v\n%s", err, out.String())
	default:
	}
	if strings.Contains(out.String(), "scoop update") {
		t.Fatalf("install command printed early:\n%s", out.String())
	}
	if err := os.Remove(pf); err != nil {
		t.Fatal(err)
	}
	waitDone(t, done)
	for _, want := range []string{"best effort", "run `scoop update agentbus`"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %q:\n%s", want, out.String())
		}
	}
}

func TestLiveWaitsIgnoresDeadAndJunk(t *testing.T) {
	dir := t.TempDir()
	if n := liveWaits(dir); n != 0 {
		t.Fatalf("no wait dir: %d", n)
	}
	wd := filepath.Join(dir, "wait")
	if err := os.MkdirAll(wd, 0o755); err != nil {
		t.Fatal(err)
	}
	pid := os.Getpid()
	files := map[string]string{
		"live.pid":    fmt.Sprintf("%d %d\n", pid, procs.Self(procs.System, pid).Start),
		"dead.pid":    "999999999 1\n",
		"garbage.pid": "nope\n",
		"live.lock":   fmt.Sprintf("%d %d\n", pid, procs.Self(procs.System, pid).Start),
	}
	for n, c := range files {
		if err := os.WriteFile(filepath.Join(wd, n), []byte(c), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if n := liveWaits(dir); n != 1 {
		t.Fatalf("got %d live waits, want 1", n)
	}
}

func TestUpgradeAttachAndDetach(t *testing.T) {
	cfg := freshCfg(t)
	peerBus(t, cfg, "repo")
	ctx1, cancel1 := context.WithCancel(ctxT(t))
	out1, done1 := runUpgrade(ctx1, upgradeOpts(cfg, "linux", homebrew))
	waitFor(t, out1, "started")
	ctx2, cancel2 := context.WithCancel(ctxT(t))
	out2, done2 := runUpgrade(ctx2, upgradeOpts(cfg, "linux", homebrew))
	waitFor(t, out2, "attached to upgrade drain #1 (draining)")
	if strings.Contains(out2.String(), "started") {
		t.Fatalf("second run started a drain:\n%s", out2.String())
	}
	cancel2()
	waitDetached(t, done2)
	cancel1()
	waitDetached(t, done1)
	for _, o := range []*syncBuf{out1, out2} {
		if !strings.Contains(o.String(), "detached; the drain continues.") {
			t.Errorf("no detach line:\n%s", o.String())
		}
	}
	b := peerOpen(t, cfg)
	st, err := b.DrainStatus()
	if err != nil || st.Phase != bus.DrainDraining || st.ID != 1 {
		t.Fatalf("%+v %v", st, err)
	}
}

// A coordinator killed mid-drain leaves a draining drain behind; the next run
// attaches to it, and when the drain finished unattended it starts the next.
func TestUpgradeAfterCrashedCoordinator(t *testing.T) {
	cfg := freshCfg(t)
	peer := peerBus(t, cfg, "repo")
	b := peerOpen(t, cfg)
	if _, started, err := b.StartDrain("0.9"); err != nil || !started { // the "crashed" coordinator's work
		t.Fatal(started, err)
	}
	out, done := runUpgrade(ctxT(t), upgradeOpts(cfg, "linux", homebrew))
	waitFor(t, out, "attached to upgrade drain #1 (draining)")
	replyReady(t, peer, "repo", "ok")
	waitFor(t, out, "final: restart instructions sent")
	if err := peer.EndSessions(); err != nil {
		t.Fatal(err)
	}
	waitDone(t, done)

	// Leftover final drain with every old process gone: the next run starts #2.
	peer2 := peerBus(t, cfg, "repo")
	if _, _, err := b.StartDrain("0.9"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.ForceDrain(); err != nil {
		t.Fatal(err)
	}
	if err := peer2.EndSessions(); err != nil {
		t.Fatal(err)
	}
	out3, done3 := runUpgrade(ctxT(t), upgradeOpts(cfg, "linux", homebrew))
	waitFor(t, out3, "upgrade drain #3 started")
	waitDone(t, done3)
}

func waitDrainCanceled(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		if !errors.Is(err, ErrDrainCanceled) {
			t.Fatalf("got %v, want ErrDrainCanceled", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Upgrade did not return")
	}
}

// TestUpgradeRunCanceledReturnsErrDrainCanceled: a drain canceled from another
// process makes the attached run fail, so `agentbus upgrade && <install>` stops.
func TestUpgradeRunCanceledReturnsErrDrainCanceled(t *testing.T) {
	cfg := freshCfg(t)
	peerBus(t, cfg, "repo")
	out, done := runUpgrade(ctxT(t), upgradeOpts(cfg, "linux", homebrew))
	waitFor(t, out, "pending  repo")
	if _, _, err := peerOpen(t, cfg).CancelDrain(); err != nil {
		t.Fatal(err)
	}
	waitDrainCanceled(t, done)
	if !strings.Contains(out.String(), "upgrade drain #1 was canceled") {
		t.Fatalf("output:\n%s", out.String())
	}
}

// TestUpgradeRunOtherDrainReturnsErrDrainCanceled: a drain replaced by a new
// one (different ID) counts as canceled.
func TestUpgradeRunOtherDrainReturnsErrDrainCanceled(t *testing.T) {
	cfg := freshCfg(t)
	peerBus(t, cfg, "repo")
	b := peerOpen(t, cfg)
	o := upgradeOpts(cfg, "linux", homebrew)
	var calls int
	var seamErr error
	o.beforePoll = func() {
		calls++
		if calls > 1 {
			return
		}
		if _, _, err := b.CancelDrain(); err != nil {
			seamErr = err
			return
		}
		_, _, seamErr = b.StartDrain("2")
	}
	out, done := runUpgrade(ctxT(t), o)
	waitDrainCanceled(t, done)
	if seamErr != nil {
		t.Fatal(seamErr)
	}
	if !strings.Contains(out.String(), "upgrade drain #1 was canceled") {
		t.Fatalf("output:\n%s", out.String())
	}
}

func upgradeOnce(t *testing.T, cfg config.Config, mode string) (string, error) {
	t.Helper()
	o := upgradeOpts(cfg, "linux", homebrew)
	o.Mode = mode
	var out bytes.Buffer
	err := Upgrade(ctxT(t), o, &out)
	return out.String(), err
}

func TestUpgradeStatusForceCancel(t *testing.T) {
	cfg := freshCfg(t)
	peer := peerBus(t, cfg, "repo")
	// No drain: status says so, force is ErrNoDrain, cancel is a no-op. Twice each.
	for range 2 {
		if got, err := upgradeOnce(t, cfg, "status"); err != nil || got != "no upgrade drain in progress\n" {
			t.Fatalf("status: %q %v", got, err)
		}
		if got, err := upgradeOnce(t, cfg, "force"); !errors.Is(err, ErrNoDrain) || got != "" {
			t.Fatalf("force: %q %v", got, err)
		}
		if got, err := upgradeOnce(t, cfg, "cancel"); err != nil || got != "no upgrade drain in progress; nothing to cancel\n" {
			t.Fatalf("cancel: %q %v", got, err)
		}
	}
	// A running drain.
	b := peerOpen(t, cfg)
	if _, _, err := b.StartDrain("2.0.0"); err != nil {
		t.Fatal(err)
	}
	got, err := upgradeOnce(t, cfg, "status")
	if err != nil || !strings.Contains(got, "upgrade drain #1: draining, started by build 2.0.0, deadline in ") || !strings.Contains(got, "pending  repo\n") {
		t.Fatalf("status: %q %v", got, err)
	}
	first, err := upgradeOnce(t, cfg, "force")
	if err != nil || first != "upgrade drain #1: final (forced)\n" {
		t.Fatalf("force: %q %v", first, err)
	}
	again, err := upgradeOnce(t, cfg, "force") // idempotent
	if err != nil || again != "upgrade drain #1 is already final; nothing to force\n" {
		t.Fatalf("force again: %q %v", again, err)
	}
	if got, err = upgradeOnce(t, cfg, "status"); err != nil || !strings.Contains(got, "final, started by build 2.0.0") || !strings.Contains(got, "stopping  repo") {
		t.Fatalf("status final: %q %v", got, err)
	}
	for _, want := range []string{"upgrade drain #1 canceled\n", "no upgrade drain in progress; nothing to cancel\n"} {
		if got, err := upgradeOnce(t, cfg, "cancel"); err != nil || got != want {
			t.Fatalf("cancel: %q %v, want %q", got, err, want)
		}
	}
	if st, _ := b.DrainStatus(); st.Phase != bus.DrainNone {
		t.Fatalf("phase %s", st.Phase)
	}
	_ = peer
}

func TestUpgradeStatusWindowsWaitingLine(t *testing.T) {
	cfg := freshCfg(t)
	peerBus(t, cfg, "repo")
	b := peerOpen(t, cfg)
	if _, _, err := b.StartDrain("2"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.ForceDrain(); err != nil {
		t.Fatal(err)
	}
	o := upgradeOpts(cfg, "windows", scoop)
	o.Mode = "status"
	var out bytes.Buffer
	if err := Upgrade(ctxT(t), o, &out); err != nil || !strings.Contains(out.String(), "waiting for 1 session(s) and 0 wait(s) to exit") {
		t.Fatalf("%q %v", out.String(), err)
	}
}

func TestUpgradeRejectsUnknownMode(t *testing.T) {
	if _, err := upgradeOnce(t, freshCfg(t), "bogus"); err == nil || !strings.Contains(err.Error(), "bogus") {
		t.Fatalf("err %v", err)
	}
}

func TestStatusShowsDrain(t *testing.T) {
	cfg := freshCfg(t)
	peerBus(t, cfg, "repo")
	var out bytes.Buffer
	if err := Status(cfg, &out); err != nil || strings.Contains(out.String(), "upgrade:") {
		t.Fatalf("idle: %q %v", out.String(), err)
	}
	b := peerOpen(t, cfg)
	if _, _, err := b.StartDrain("2"); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := Status(cfg, &out); err != nil || !strings.Contains(out.String(), "upgrade: draining, 0 of 1 done; deadline in ") {
		t.Fatalf("draining: %q %v", out.String(), err)
	}
	if _, _, err := b.CancelDrain(); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := Status(cfg, &out); err != nil || strings.Contains(out.String(), "upgrade:") {
		t.Fatalf("canceled: %q %v", out.String(), err)
	}
}

func waitDetached(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		if !errors.Is(err, ErrDetached) {
			t.Fatalf("got %v, want ErrDetached", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Upgrade did not return")
	}
}

func windowsStatus(t *testing.T, cfg config.Config) string {
	t.Helper()
	o := upgradeOpts(cfg, "windows", scoop)
	o.Mode = "status"
	var out bytes.Buffer
	if err := Upgrade(ctxT(t), o, &out); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

// finishedWindowsDrain leaves a completed drain (phase none, final_at set)
// whose participant exited and whose name an agent then took again.
func finishedWindowsDrain(t *testing.T) config.Config {
	t.Helper()
	cfg := freshCfg(t)
	peer := peerBus(t, cfg, "repo")
	b := peerOpen(t, cfg)
	if _, _, err := b.StartDrain("1"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.ForceDrain(); err != nil {
		t.Fatal(err)
	}
	if err := peer.EndSessions(); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestUpgradeWindowsStatusFinishedDrainNotWaiting(t *testing.T) {
	cfg := finishedWindowsDrain(t)
	// final_at and registered_at are unix ms and "old" means registered at or
	// before final_at, so a restart in the same ms as the flip is old by
	// design (a real restart takes far longer). Step past it, as the other
	// tests do.
	time.Sleep(2 * time.Millisecond)
	peerBus(t, cfg, "repo") // restarted after final_at, on the new build
	got := windowsStatus(t, cfg)
	if got != "no upgrade drain in progress\n" {
		t.Fatalf("status: %q", got)
	}
}

func TestUpgradeWindowsStatusPhaseNoneWaitsForPidfile(t *testing.T) {
	cfg := finishedWindowsDrain(t)
	pid := os.Getpid()
	pf := filepath.Join(cfg.DataDirectory, "wait", "repo.pid")
	if err := os.MkdirAll(filepath.Dir(pf), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pf, []byte(fmt.Sprintf("%d %d\n", pid, procs.Self(procs.System, pid).Start)), 0o600); err != nil {
		t.Fatal(err)
	}
	got := windowsStatus(t, cfg)
	if !strings.Contains(got, "upgrade drain #1: final, started by build 1") || !strings.Contains(got, "waiting for 0 session(s) and 1 wait(s) to exit") {
		t.Fatalf("status: %q", got)
	}
}

func TestUpgradeForceWithoutDrainIsErrNoDrain(t *testing.T) {
	cfg := freshCfg(t)
	if _, err := upgradeOnce(t, cfg, "force"); !errors.Is(err, ErrNoDrain) {
		t.Fatal(err)
	}
}

// In final the deadline means nothing, so no view prints it.
func TestDrainDeadlineHiddenInFinal(t *testing.T) {
	now := time.UnixMilli(1_000_000)
	st := bus.DrainStatus{Phase: bus.DrainDraining, DeadlineAt: now.Add(90 * time.Second).UnixMilli()}
	if got := DrainDeadline(st, now); got != "deadline in 1m30s" {
		t.Fatalf("draining: %q", got)
	}
	if got := DrainSummary(st, now); !strings.Contains(got, "deadline in 1m30s") {
		t.Fatalf("draining summary: %q", got)
	}
	st.Phase = bus.DrainFinal
	if got := DrainDeadline(st, now); got != "" {
		t.Fatalf("final: %q", got)
	}
	if got := DrainSummary(st, now); strings.Contains(got, "deadline") {
		t.Fatalf("final summary: %q", got)
	}
}

// scalarInt reads one integer from the bus database, bypassing Open.
func scalarInt(t *testing.T, cfg config.Config, q string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := openRaw(t, cfg).QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return n
}

func TestUpgradeStatusUnderFloorGuard(t *testing.T) {
	cfg := drainingAtFloor16(t, nil)
	out, err := upgradeOnce(t, cfg, "status")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"upgrade drain #1: draining", "pending  Sam", "read without migrating the database: this build opens it when the drain reaches final"} {
		if !strings.Contains(out, want) {
			t.Errorf("output %q lacks %q", out, want)
		}
	}
	if uv := scalarInt(t, cfg, "PRAGMA user_version"); uv != 16 {
		t.Errorf("user_version = %d, want 16", uv)
	}
}

func TestUpgradeForceUnderFloorGuard(t *testing.T) {
	cfg := drainingAtFloor16(t, nil)
	msgs := scalarInt(t, cfg, "SELECT count(*) FROM messages")
	out, err := upgradeOnce(t, cfg, "force")
	if err != nil {
		t.Fatal(err)
	}
	if want := "upgrade drain #1: deadline brought forward to now; running agents get the restart message within seconds"; !strings.Contains(out, want) {
		t.Errorf("output %q lacks %q", out, want)
	}
	if d := scalarInt(t, cfg, "SELECT deadline_at FROM upgrade_drain WHERE id=1"); d > time.Now().UnixMilli() {
		t.Errorf("deadline_at %d is still in the future", d)
	}
	if n := scalarInt(t, cfg, "SELECT count(*) FROM upgrade_drain WHERE id=1 AND phase='draining'"); n != 1 {
		t.Error("phase is not draining")
	}
	if uv := scalarInt(t, cfg, "PRAGMA user_version"); uv != 16 {
		t.Errorf("user_version = %d, want 16", uv)
	}
	if got := scalarInt(t, cfg, "SELECT count(*) FROM messages"); got != msgs {
		t.Errorf("messages %d -> %d, want unchanged", msgs, got)
	}
}

func TestUpgradeCancelRefusedUnderFloorGuard(t *testing.T) {
	cfg := drainingAtFloor16(t, nil)
	msgs := scalarInt(t, cfg, "SELECT count(*) FROM messages")
	deadline := scalarInt(t, cfg, "SELECT deadline_at FROM upgrade_drain WHERE id=1")
	out, err := upgradeOnce(t, cfg, "cancel")
	if !errors.Is(err, ErrCancelBelowFloor) {
		t.Fatalf("err = %v, want ErrCancelBelowFloor", err)
	}
	for _, want := range []string{"still draining", time.UnixMilli(deadline).Format("15:04:05"), "agentbus upgrade --force"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}
	if out != "" {
		t.Errorf("output %q, want none", out)
	}
	if n := scalarInt(t, cfg, "SELECT count(*) FROM upgrade_drain WHERE id=1 AND phase='draining' AND deadline_at=?", deadline); n != 1 {
		t.Error("the drain row changed")
	}
	if uv := scalarInt(t, cfg, "PRAGMA user_version"); uv != 16 {
		t.Errorf("user_version = %d, want 16", uv)
	}
	if got := scalarInt(t, cfg, "SELECT count(*) FROM messages"); got != msgs {
		t.Errorf("messages %d -> %d, want unchanged", msgs, got)
	}
}

func TestUpgradeRunRefusedUnderFloorGuard(t *testing.T) {
	cfg := drainingAtFloor16(t, nil)
	out, err := upgradeOnce(t, cfg, "")
	if !errors.Is(err, bus.ErrUpgradeDraining) {
		t.Fatalf("err = %v, want ErrUpgradeDraining", err)
	}
	if !strings.Contains(err.Error(), "agentbus upgrade --status") || out != "" {
		t.Errorf("err %q, out %q", err, out)
	}
}

func TestUpgradeRejectsUnknownModeUnderFloorGuard(t *testing.T) {
	cfg := drainingAtFloor16(t, nil)
	if _, err := upgradeOnce(t, cfg, "bogus"); err == nil || errors.Is(err, ErrCancelBelowFloor) {
		t.Fatalf("err = %v, want a refusal", err)
	}
	if uv := scalarInt(t, cfg, "PRAGMA user_version"); uv != 16 {
		t.Errorf("user_version = %d, want 16", uv)
	}
}

func TestUpgradeControlDrainMovedFallsBack(t *testing.T) {
	cfg := drainingAtFloor16(t, nil)
	o := upgradeOpts(cfg, "linux", homebrew)
	o.Mode = "force"
	o.beforeControl = func() {
		rawExec(t, cfg, fmt.Sprintf("UPDATE upgrade_drain SET phase='final', final_at=%d WHERE id=1", time.Now().UnixMilli()))
	}
	var out bytes.Buffer
	if err := Upgrade(ctxT(t), o, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "already final; nothing to force") {
		t.Errorf("output %q", out.String())
	}
	if uv := scalarInt(t, cfg, "PRAGMA user_version"); uv != 18 {
		t.Errorf("user_version = %d, want 18 (the ordinary path ran)", uv)
	}

	cfg = drainingAtFloor16(t, nil)
	o = upgradeOpts(cfg, "linux", homebrew)
	o.Mode = "status"
	o.beforeControl = func() {
		rawExec(t, cfg, fmt.Sprintf("UPDATE upgrade_drain SET phase='final', final_at=%d WHERE id=1", time.Now().UnixMilli()))
	}
	out.Reset()
	if err := Upgrade(ctxT(t), o, &out); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "read without migrating") || !strings.Contains(out.String(), "upgrade drain #1: final") ||
		!strings.Contains(out.String(), "Sam") {
		t.Errorf("status output %q: want the ordinary final view that lists Sam", out.String())
	}
	if uv := scalarInt(t, cfg, "PRAGMA user_version"); uv != 18 {
		t.Errorf("user_version = %d, want 18", uv)
	}
}

// A second sequential --force is no longer refused by the floor guard (the
// first run moved the deadline to now), so it takes the ordinary path and
// migrates: "already final" with a live participant, ErrNoDrain without one.
func TestUpgradeForceTwiceUnderFloorGuard(t *testing.T) {
	t.Run("live participant", func(t *testing.T) {
		cfg := drainingAtFloor16(t, nil)
		out, err := upgradeOnce(t, cfg, "force")
		if err != nil || !strings.Contains(out, "deadline brought forward to now") {
			t.Fatalf("first force: out %q err %v", out, err)
		}
		if uv := scalarInt(t, cfg, "PRAGMA user_version"); uv != 16 {
			t.Fatalf("user_version after the first force = %d, want 16", uv)
		}
		out, err = upgradeOnce(t, cfg, "force")
		if err != nil || !strings.Contains(out, "already final; nothing to force") {
			t.Fatalf("second force: out %q err %v", out, err)
		}
		if uv := scalarInt(t, cfg, "PRAGMA user_version"); uv != 18 {
			t.Errorf("user_version after the second force = %d, want 18", uv)
		}
	})
	t.Run("no live participant", func(t *testing.T) {
		cfg := drainingAtFloor16(t, nil)
		if out, err := upgradeOnce(t, cfg, "force"); err != nil {
			t.Fatalf("first force: out %q err %v", out, err)
		}
		rawExec(t, cfg, "DELETE FROM upgrade_participants", "DELETE FROM sessions")
		out, err := upgradeOnce(t, cfg, "force")
		if !errors.Is(err, ErrNoDrain) {
			t.Fatalf("second force: out %q err %v, want ErrNoDrain", out, err)
		}
	})
}

// The drain moves after Status and before Force: Force returns
// ErrDrainMoved and the ordinary path runs once.
func TestUpgradeControlDrainMovesBetweenStatusAndForce(t *testing.T) {
	cfg := drainingAtFloor16(t, nil)
	o := upgradeOpts(cfg, "linux", homebrew)
	o.Mode = "force"
	calls := 0
	o.betweenStatusAndForce = func() {
		calls++
		rawExec(t, cfg, fmt.Sprintf("UPDATE upgrade_drain SET phase='final', final_at=%d WHERE id=1", time.Now().UnixMilli()))
	}
	var out bytes.Buffer
	if err := Upgrade(ctxT(t), o, &out); err != nil {
		t.Fatal(err)
	}
	if calls != 1 || !strings.Contains(out.String(), "already final; nothing to force") {
		t.Errorf("calls %d, output %q", calls, out.String())
	}
	if strings.Contains(out.String(), "brought forward") {
		t.Errorf("Force wrote despite the move: %q", out.String())
	}
	if uv := scalarInt(t, cfg, "PRAGMA user_version"); uv != 18 {
		t.Errorf("user_version = %d, want 18 (the ordinary path ran)", uv)
	}
}
