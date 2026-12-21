package tui

import (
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
