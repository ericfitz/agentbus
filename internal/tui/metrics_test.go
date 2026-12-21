package tui

import (
	"errors"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
	"github.com/ericfitz/agentbus/internal/bus"
)

func TestMetricsOverlayShowsTrafficLeasesAndRefreshes(t *testing.T) {
	f := newFixture(t)
	f.agentSendTagged(t, "dev", "one", "review")
	f.agentSendTagged(t, "dev", "two")
	if _, err := f.ab.Send(f.sam, bus.SendInput{Channel: "dm/eric", Content: "hi"}); err != nil {
		t.Fatal(err)
	}
	kimBus, kim := agent(t, f.c.cfg, "Kim")
	if _, err := f.ab.LeaseAcquire(f.sam, "agentbus/db", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := kimBus.LeaseAcquire(kim, "agentbus/db", 0); err != nil {
		t.Fatal(err)
	}
	f.key("esc")
	f.key("m")
	if f.m.mode != modeMetrics {
		t.Fatalf("m opens metrics, mode=%v", f.m.mode)
	}
	lines := func() []string { return strings.Split(ansi.Strip(strings.Join(f.m.metricsLines(), "\n")), "\n") }
	find := func(prefix string) string {
		for _, l := range lines() {
			if strings.HasPrefix(strings.Join(strings.Fields(l), " "), prefix) {
				return l
			}
		}
		return ""
	}
	if l := find("dev 2"); !strings.Contains(l, "review 50%") {
		t.Errorf("dev line %q", l)
	}
	if find("dm/*") == "" || find("Sam") == "" {
		t.Errorf("missing dm/* or Sam row:\n%s", strings.Join(lines(), "\n"))
	}
	body := strings.Join(lines(), "\n")
	for _, want := range []string{"agentbus/db", "Sam", "Kim", "none"} {
		if !strings.Contains(body, want) {
			t.Errorf("body lacks %q:\n%s", want, body)
		}
	}
	f.agentSendTagged(t, "dev", "three")
	f.send(statusTickMsg{})
	if find("dev 3") == "" {
		t.Errorf("tick did not refresh:\n%s", strings.Join(lines(), "\n"))
	}
	f.key("esc")
	if f.m.mode != modeNormal {
		t.Fatal("esc closes")
	}
}

func metricsFields(f *fixture, prefix string) []string {
	for _, l := range strings.Split(ansi.Strip(strings.Join(f.m.metricsLines(), "\n")), "\n") {
		if fs := strings.Fields(l); len(fs) > 0 && strings.HasPrefix(strings.Join(fs, " "), prefix) {
			return fs
		}
	}
	return nil
}

func TestMetricsTopTagsAvgYestAndWideNamePadding(t *testing.T) {
	f := newFixture(t)
	if _, err := f.ab.CreateChannel(f.sam, "日本語", "ordinary"); err != nil {
		t.Fatal(err)
	}
	for i, tags := range [][]string{{"a", "b", "c", "d"}, {"a", "b", "c"}, {"a", "b"}, {"a"}, {"z"}} {
		f.agentSendTagged(t, "日本語", string(rune('0'+i)), tags...)
	}
	f.agentSendTagged(t, "dev", "x")
	f.key("esc")
	f.key("m")
	// 5 messages over 7 days: avg/day 1; yesterday 0; tags a 80%, b 60%, c 40%, "d"/"z" cut.
	got := strings.Join(metricsFields(f, "日本語"), " ")
	if want := "日本語 5 0 1 a 80%, b 60%, c 40%"; got != want {
		t.Errorf("row %q, want %q", got, want)
	}
	// Columns line up by display width: "dev" pads to the wide name's 6 columns.
	var dev, wide string
	for _, l := range strings.Split(ansi.Strip(strings.Join(f.m.metricsLines(), "\n")), "\n") {
		switch {
		case strings.HasPrefix(l, "dev"):
			dev = l
		case strings.HasPrefix(l, "日本語"):
			wide = l
		}
	}
	if i, j := strings.Index(dev, " 1 "), strings.Index(wide, " 5 "); ansi.StringWidth(dev[:i]) != ansi.StringWidth(wide[:j]) {
		t.Errorf("columns misaligned:\n%q\n%q", dev, wide)
	}
	f.c.cfg.MessageRetentionHours = 24
	f.send(metricsMsg{traffic: f.m.metrics.traffic})
	if got := metricsFields(f, "dev"); len(got) < 4 || got[2] != "-" {
		t.Errorf("yest under 48h retention: %q", got)
	}
}

func TestMetricsErrorKeepsPreviousNumbers(t *testing.T) {
	f := newFixture(t)
	f.agentSendTagged(t, "dev", "x")
	f.key("esc")
	f.key("m")
	f.send(metricsMsg{err: errors.New("boom")})
	body := ansi.Strip(strings.Join(f.m.metricsLines(), "\n"))
	if !strings.Contains(body, "unavailable: boom") || metricsFields(f, "dev") == nil {
		t.Errorf("error should show and keep the previous rows:\n%s", body)
	}
}
