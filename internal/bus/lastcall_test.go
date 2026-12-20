package bus

import (
	"testing"
	"time"
)

func TestNoteCallThirtySecondGranularity(t *testing.T) {
	b := newTestBus(t)
	t0 := time.Now()
	b.Now = func() time.Time { return t0 }
	reg(t, b, "Sam")
	kim := reg(t, b, "Kim")
	lastCall := func() int64 {
		t.Helper()
		d, err := b.Discover(kim)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range d {
			if s.Sender == "Sam" {
				return s.LastCall
			}
		}
		t.Fatal("Sam not discovered")
		return 0
	}
	steps := []struct {
		at   time.Duration
		want time.Duration
	}{{0, 0}, {10 * time.Second, 0}, {31 * time.Second, 31 * time.Second}}
	for _, st := range steps {
		b.Now = func() time.Time { return t0.Add(st.at) }
		if err := b.Heartbeat(); err != nil { // keep Sam live as time passes
			t.Fatal(err)
		}
		if err := b.NoteCall("Sam"); err != nil {
			t.Fatal(err)
		}
		if got, want := lastCall(), t0.Add(st.want).UnixMilli(); got != want {
			t.Fatalf("at +%v: last_call = %d, want %d", st.at, got, want)
		}
	}
}
