package sched

import (
	"reflect"
	"testing"
	"time"

	"github.com/nesolva/localci/internal/machine"
	"github.com/nesolva/localci/internal/machine/state"
)

// refused asks for r without waiting and fails unless nothing is granted and nothing is booked.
func refused(t *testing.T, s *Scheduler, r Request, wantStale bool) {
	t.Helper()
	before := s.Stats()
	g, stale := s.Try(r)
	if g != nil {
		t.Fatalf("Try(%+v) was granted", r.Cost)
	}
	if stale != wantStale {
		t.Errorf("Try(%+v): stale = %v, want %v", r.Cost, stale, wantStale)
	}
	if after := s.Stats(); !reflect.DeepEqual(before, after) {
		t.Errorf("a refused Try changed the scheduler:\n before %+v\n after  %+v", before, after)
	}
}

func TestTryNeverJumpsTheLine(t *testing.T) {
	lane := cpus(1, 0)

	t.Run("a request waits in the line", func(t *testing.T) {
		r := newRig(t, 4)
		held := r.admitted(r.start(cpus(3, gibBytes)))
		ch := r.start(cpus(2, gibBytes))
		r.waitsFor(WhyQueued)
		refused(t, r.s, lane, false) // it would fit
		held.Release()
		r.admitted(ch).Release()
	})

	t.Run("another scheduler of the machine waits", func(t *testing.T) {
		dir := t.TempDir()
		r := newRig(t, 4, WithShared(state.Open(dir), nil))
		other := newRig(t, 4, WithShared(state.Open(dir), nil))
		held := r.admitted(r.start(cpus(3, gibBytes)))
		ch := other.start(cpus(2, gibBytes))
		other.waitsFor(WhyQueued)
		refused(t, r.s, lane, false) // it would fit
		held.Release()
		other.until(ch, 5*time.Second).Release()
	})

	t.Run("the reading is old", func(t *testing.T) {
		r := newRig(t, 4)
		r.admitted(r.start(lane)).Release() // nothing runs or waits, so nothing is read from now on
		r.clock.Advance(time.Minute)
		refused(t, r.s, lane, true)
	})

	t.Run("the reading lacks Docker", func(t *testing.T) {
		r := newRig(t, 4)
		defer r.admitted(r.start(lane)).Release()
		refused(t, r.s, Request{Cost: Cost{CPUs: 1, Docker: gibBytes}}, true)
	})

	t.Run("work runs alone", func(t *testing.T) {
		r := newRig(t, 4)
		defer r.admitted(r.start(Request{Exclusive: true})).Release()
		refused(t, r.s, lane, false)
	})

	t.Run("it would have to run alone", func(t *testing.T) {
		r := newRig(t, 4)
		r.admitted(r.start(lane)).Release() // a fresh reading and an empty machine, where an admission would start these
		refused(t, r.s, cpus(8, 0), false)
		refused(t, r.s, cpus(1, 20*gibBytes), false)
		refused(t, r.s, Request{Exclusive: true}, false)
	})

	t.Run("it does not fit", func(t *testing.T) {
		r := newRig(t, 4)
		defer r.admitted(r.start(cpus(3, gibBytes))).Release()
		refused(t, r.s, cpus(2, 0), false)
		refused(t, r.s, cpus(1, 12*gibBytes), false)
	})

	t.Run("the gate is closed", func(t *testing.T) {
		r := newRig(t, 4)
		defer r.admitted(r.start(lane)).Release()
		r.set(func(s *machine.Sample) { s.Pressure.Level = machine.Known(machine.PressureCritical) })
		r.pass(5 * time.Second)
		waitFor(t, func() bool { return r.s.Stats().Gate.State == GateClosed })
		refused(t, r.s, lane, false)
	})

	t.Run("no machine", func(t *testing.T) {
		s := New(2, 0)
		g, _ := s.Try(cpus(2, 0))
		if g == nil {
			t.Fatal("not granted on a free scheduler")
		}
		defer g.Release()
		refused(t, s, lane, false)
	})
}

// A granted try is an admission: the scheduler and the machine's account hold it, and give all of it back.
func TestTryBooksAsAnAdmissionDoes(t *testing.T) {
	dir := t.TempDir()
	r := newRig(t, 4, WithShared(state.Open(dir), nil))
	defer r.admitted(r.start(cpus(1, gibBytes))).Release()
	others := func() int {
		t.Helper()
		tx, err := state.Open(dir).Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.End()
		v, err := tx.View()
		if err != nil {
			t.Fatal(err)
		}
		return len(v.Others)
	}
	before := r.s.Stats()

	g, stale := r.s.Try(Request{Cost: Cost{CPUs: 2, Memory: gibBytes}, Label: "lane"})
	if g == nil || stale {
		t.Fatalf("Try = %v, stale %v; want a grant", g, stale)
	}
	if got := r.s.Stats(); got.Running != 2 || got.UsedCPUs != 3 || got.UsedMemory != 2*gibBytes {
		t.Errorf("after the try: %d running, %d CPUs, %d bytes", got.Running, got.UsedCPUs, got.UsedMemory)
	}
	if g.ID() == "" || others() != 2 {
		t.Errorf("the account holds %d reservations, the try's named %q; want 2 and a name", others(), g.ID())
	}

	g.Release()
	after := r.s.Stats()
	after.PeakCPUs = before.PeakCPUs // what was held stays in the peak
	if !reflect.DeepEqual(before, after) {
		t.Errorf("after the release:\n got  %+v\n want %+v", after, before)
	}
	if n := others(); n != 1 {
		t.Errorf("the account holds %d reservations after the release, want 1", n)
	}
}
