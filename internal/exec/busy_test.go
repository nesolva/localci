package exec

import (
	"testing"
	"time"
)

func TestBusyIsTheBusiestSpanNotTheBusiestMoment(t *testing.T) {
	const every = 2 * time.Second // ten samples a span
	fill := func(b *Busy, cpu float64, n int) {
		for range n {
			b.add(cpu, every)
		}
	}
	for _, c := range []struct {
		name string
		run  func(*Busy)
		want float64
	}{
		{"no sample", func(*Busy) {}, 0},
		{"a short life counts whole", func(b *Busy) { fill(b, 200, 1); fill(b, 20, 3) }, 65},
		{"a start and then little", func(b *Busy) { fill(b, 200, 1); fill(b, 20, 30) }, 38},
		{"work that lasts", func(b *Busy) { fill(b, 20, 10); fill(b, 150, 10); fill(b, 20, 10) }, 150},
		{"a last batch that is all start", func(b *Busy) { fill(b, 20, 30); fill(b, 220, 1) }, 40},
	} {
		var b Busy
		c.run(&b)
		if got := b.value(); got != c.want {
			t.Errorf("%s: %v%%, want %v%%", c.name, got, c.want)
		}
	}
}

// Commands that share a Busy are measured as one piece of work.
func TestCommandsThatShareABusyAddUp(t *testing.T) {
	var b Busy
	for range 2 {
		before := len(b.last)
		p, err := Start(t.Context(), Spec{Cmd: "sleep 0.5", LogPath: logPath(t), SampleEvery: 50 * time.Millisecond, Busy: &b})
		if err != nil {
			t.Fatal(err)
		}
		if res := p.Wait(); res.BusyCPU != b.value() {
			t.Errorf("the result says %v%%, the shared measure %v%%", res.BusyCPU, b.value())
		}
		if len(b.last) <= before {
			t.Errorf("%d samples after a command, %d before it", len(b.last), before)
		}
	}
}
