package sched

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nesolva/localci/internal/machine"
)

// A trace is a stretch of a real machine read every two seconds, numbers only. Each sample is
// [seconds since the start, load1, memory available, bytes swapped out since the start, macOS pressure level].
type trace struct {
	CPUs     int         `json:"cpus"`
	MemTotal uint64      `json:"mem_total"`
	Samples  [][]float64 `json:"samples"`
	// Busy is the stretch, in seconds since the start, in which the machine was loaded on purpose.
	Busy [2]float64 `json:"busy,omitempty"`
	// Calm says nothing heavy ran on the machine for the whole trace. Only such a trace can show that the gate may be
	// on by default.
	Calm bool `json:"calm"`
}

func loadTrace(t *testing.T, name string) trace {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	var tr trace
	if err := json.Unmarshal(b, &tr); err != nil {
		t.Fatal(err)
	}
	if tr.CPUs == 0 || len(tr.Samples) == 0 {
		t.Fatalf("%s: no samples", name)
	}
	return tr
}

// replayed is what the gate said at one sample of a trace.
type replayed struct {
	at     float64
	open   bool
	why    Why
	detail string
	// fits says whether a small request (one CPU, 512 MiB) would have started on an empty scheduler.
	fits bool
}

// replay feeds a trace through the scheduler's own reading and decision code, sample by sample, with the default
// thresholds and the reserve the scheduler derives from the machine's RAM.
func replay(tr trace) []replayed {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	clock := machine.NewFakeClock(start)
	s := New(tr.CPUs, 0).WithMachine(machine.NewFake(clock, machine.Sample{}), clock)
	small := &waiter{req: Request{Cost: Cost{CPUs: 1, Memory: 512 << 20}}, milli: 1000, memory: 512 << 20}
	out := make([]replayed, 0, len(tr.Samples))
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, x := range tr.Samples {
		at := start.Add(time.Duration(x[0] * float64(time.Second)))
		smp := machine.Sample{
			At:           at,
			Load1:        machine.Known(x[1]),
			MemTotal:     machine.Known(tr.MemTotal),
			MemAvailable: machine.Known(uint64(x[2])),
			SwapOutBytes: machine.Known(uint64(x[3])),
			Pressure:     machine.Pressure{Level: machine.Known(machine.PressureLevel(x[4]))},
		}
		s.live.take(at, smp, nil, false, s.cpus)
		v := s.decide(small)
		out = append(out, replayed{at: x[0], open: !s.live.gate.closed, why: s.live.gate.why, detail: s.live.gate.detail, fits: v.ok()})
	}
	return out
}

// logClosures says when and why the gate closed, one line per closed spell.
func logClosures(t *testing.T, rs []replayed) {
	t.Helper()
	for i, r := range rs {
		if r.open || (i > 0 && !rs[i-1].open) {
			continue
		}
		end := r.at
		for _, n := range rs[i:] {
			if n.open {
				break
			}
			end = n.at
		}
		t.Logf("closed %.0f s to %.0f s: %s (%s)", r.at, end, r.why, r.detail)
	}
}

func share(rs []replayed, keep func(replayed) bool) float64 {
	n := 0
	for _, r := range rs {
		if keep(r) {
			n++
		}
	}
	return float64(n) / float64(len(rs))
}

// TestReplayCalm: on an hour of this machine with nothing heavy running, the gate must not hold work back. A gate
// closed on a calm machine is not careful, it is wrong: localci would never start anything. This is the test for
// making `capacity.gate: on` the default; until a trace marked calm replays at 95 %, the default is warn.
func TestReplayCalm(t *testing.T) {
	tr := loadTrace(t, "trace-calm.json")
	if d := tr.Samples[len(tr.Samples)-1][0] - tr.Samples[0][0]; d < 3600 {
		t.Fatalf("the calm trace covers %.0f s, less than an hour", d)
	}
	rs := replay(tr)
	open := share(rs, func(r replayed) bool { return r.open })
	t.Logf("calm: %d samples, gate open in %.1f%%, a small request fits in %.1f%%", len(rs), 100*open,
		100*share(rs, func(r replayed) bool { return r.fits }))
	if !tr.Calm {
		logClosures(t, rs)
		t.Skip("the recorded hour was not calm (other work ran on the machine): the default stays capacity.gate: warn until a calm hour is recorded")
	}
	if open < 0.95 {
		for _, r := range rs {
			if !r.open {
				t.Logf("closed at %.0f s: %s (%s)", r.at, r.why, r.detail)
				break
			}
		}
		t.Errorf("gate open in %.1f%% of a calm hour, want at least 95%%", 100*open)
	}
}

// TestReplayBusy: the same machine loaded on purpose. The gate must close while it is loaded, say why, and open
// again once the load is gone, with nobody to wake it but the samples.
func TestReplayBusy(t *testing.T) {
	if _, err := os.Stat(filepath.Join("testdata", "trace-busy.json")); os.IsNotExist(err) {
		t.Skip("no busy trace recorded yet: it comes from the real-Mac check")
	}
	tr := loadTrace(t, "trace-busy.json")
	from, to := tr.Busy[0], tr.Busy[1]
	if to <= from {
		t.Fatal("the busy trace does not say when it was loaded")
	}
	rs := replay(tr)
	var during, after []replayed
	for _, r := range rs {
		switch {
		case r.at >= from && r.at <= to:
			during = append(during, r)
		case r.at > to:
			after = append(after, r)
		}
	}
	closed := share(during, func(r replayed) bool { return !r.open })
	t.Logf("busy: %d samples loaded, gate closed in %.1f%% of them", len(during), 100*closed)
	logClosures(t, rs)
	if closed == 0 {
		t.Fatal("the gate never closed while the machine was loaded")
	}
	for _, r := range during {
		if !r.open && (r.why == "" || r.detail == "") {
			t.Errorf("closed at %.0f s with no reason", r.at)
		}
	}
	if len(after) == 0 || !after[len(after)-1].open {
		t.Error("the gate did not open again after the load was gone")
	}
}
