package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/nesolva/localci/internal/config"
	"github.com/nesolva/localci/internal/machine"
	"github.com/nesolva/localci/internal/sched"
	"github.com/nesolva/localci/internal/store"
)

func busyMachine(clock machine.Clock, load float64) *machine.Fake {
	return machine.NewFake(clock, machine.Sample{
		Load1:        machine.Known(load),
		MemTotal:     machine.Known(uint64(16 << 30)),
		MemAvailable: machine.Known(uint64(12 << 30)),
	})
}

// untilQueued waits for n admissions to be in line and for the scheduler to have looked at them (the head of the line
// has its reason): AdmitGrant is called from another goroutine.
func untilQueued(t *testing.T, s *sched.Scheduler, n int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		q := s.Stats().Queue
		if len(q) >= n && (n == 0 || q[0].Detail != "") {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("line is %+v, want %d admissions looked at", q, n)
		}
		runtime.Gosched()
	}
}

func admitLabelled(s *sched.Scheduler, label string, cpus int) {
	go func() {
		if g, err := s.AdmitGrant(context.Background(), sched.Request{Cost: sched.Cost{CPUs: cpus}, Label: label}); err == nil {
			g.Release()
		}
	}()
}

func getQueue(t *testing.T, r *rig) Queue {
	t.Helper()
	resp := do(t, "GET", r.tcp.URL+"/api/queue", "", "")
	var q Queue
	if err := json.NewDecoder(resp.Body).Decode(&q); err != nil {
		t.Fatal(err)
	}
	return q
}

func putRuns(t *testing.T, r *rig, states map[string]string) {
	t.Helper()
	for id, state := range states {
		if err := r.st.PutRun(t.Context(), store.Run{ID: id, Suite: "e2e", Kind: store.KindSuite, State: state}); err != nil {
			t.Fatal(err)
		}
	}
}

func runByID(q Queue, id string) Run {
	for _, r := range q.Runs {
		if r.ID == id {
			return r
		}
	}
	return Run{}
}

// A busy machine closes the gate: /api/queue says so, and every queued run says why it waits; a run that runs says
// nothing.
func TestQueueCarriesTheGateAndWhyARunWaits(t *testing.T) {
	clock := machine.NewFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	s := sched.New(4, 0).WithMachine(busyMachine(clock, 40), clock)
	r := newRigWith(t, func(d *Deps) { d.Sched = s })
	putRuns(t, r, map[string]string{"7": store.StateQueued, "8": store.StateQueued, "9": store.StateRunning})
	admitLabelled(s, "7", 1)
	untilQueued(t, s, 1)

	q := getQueue(t, r)
	if q.Gate == nil || q.Gate.State != "closed" || !strings.Contains(q.Gate.Reason, "load 40.0") {
		t.Fatalf("gate = %+v, want closed by the load", q.Gate)
	}
	for _, id := range []string{"7", "8"} {
		if w := runByID(q, id).Waiting; w == nil || w.Why != "load" || !strings.Contains(w.Detail, "load 40.0") {
			t.Errorf("run %s waiting = %+v, want the load", id, w)
		}
	}
	if w := runByID(q, "9").Waiting; w != nil {
		t.Errorf("a running run waits for %+v", w)
	}
}

// In warn the machine holds nothing back, so a queued run that is not in the line is not waiting for the gate even
// though it is closed: only its report says so.
func TestQueueInWarnDoesNotBlameTheGate(t *testing.T) {
	clock := machine.NewFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	s := sched.New(4, 0).WithMachine(busyMachine(clock, 40), clock, sched.WithMode(sched.ModeWarn))
	r := newRigWith(t, func(d *Deps) { d.Sched = s })
	putRuns(t, r, map[string]string{"8": store.StateQueued})
	g, err := s.AdmitGrant(t.Context(), sched.Request{Cost: sched.Cost{CPUs: 1}, Label: "7"})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Release()

	q := getQueue(t, r)
	if q.Gate == nil || q.Gate.State != "closed" {
		t.Fatalf("gate = %+v, want it reported closed", q.Gate)
	}
	if w := runByID(q, "8").Waiting; w != nil {
		t.Errorf("run 8 waiting = %+v, want nothing: the gate holds nothing in warn", w)
	}
}

// With the gate open, a labelled admission says what its place in the line is.
func TestQueueSaysWhoIsAhead(t *testing.T) {
	clock := machine.NewFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	s := sched.New(1, 0).WithMachine(busyMachine(clock, 0.1), clock)
	r := newRigWith(t, func(d *Deps) { d.Sched = s })
	putRuns(t, r, map[string]string{"7": store.StateQueued, "8": store.StateQueued})
	hold, err := s.AdmitGrant(t.Context(), sched.Request{Cost: sched.Cost{CPUs: 1}, Label: "6"})
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Release()
	admitLabelled(s, "7", 1)
	untilQueued(t, s, 1)
	admitLabelled(s, "8", 1)
	untilQueued(t, s, 2)

	q := getQueue(t, r)
	if q.Gate == nil || q.Gate.State != "open" {
		t.Fatalf("gate = %+v, want open", q.Gate)
	}
	if w := runByID(q, "7").Waiting; w == nil || w.Why != "queued" || w.Detail == "" {
		t.Errorf("head waiting = %+v", w)
	}
	if w := runByID(q, "8").Waiting; w == nil || w.Detail != "1 ahead" {
		t.Errorf("second waiting = %+v, want 1 ahead", w)
	}
}

// A run that has prepared and waits for its shards' grant is still in state preparing, and says why like a queued run.
// A run that is really preparing, or running, says nothing, even with the gate closed.
func TestQueueSaysWhyAPreparedRunWaitsForItsShards(t *testing.T) {
	clock := machine.NewFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	s := sched.New(4, 0).WithMachine(busyMachine(clock, 40), clock)
	r := newRigWith(t, func(d *Deps) { d.Sched = s })
	putRuns(t, r, map[string]string{"5": store.StatePreparing, "6": store.StatePreparing, "7": store.StateQueued, "9": store.StateRunning})
	admitLabelled(s, "5", 1)
	untilQueued(t, s, 1)

	q := getQueue(t, r)
	queued := runByID(q, "7").Waiting
	if queued == nil {
		t.Fatal("the queued run has no reason")
	}
	if w := runByID(q, "5").Waiting; w == nil || w.Why != queued.Why || w.Detail != queued.Detail {
		t.Errorf("preparing run waiting for its shards = %+v, want %+v like a queued run", w, queued)
	}
	if w := runByID(q, "6").Waiting; w != nil {
		t.Errorf("a run that is really preparing waits for %+v", w)
	}
	if w := runByID(q, "9").Waiting; w != nil {
		t.Errorf("a running run waits for %+v", w)
	}
}

// Without a machine the answer has no gate and no run waits for anything it cannot name.
func TestQueueWithoutAMachineSaysNothingNew(t *testing.T) {
	r := newRigWith(t, func(d *Deps) { d.Sched = sched.New(2, 0) })
	putRuns(t, r, map[string]string{"7": store.StateQueued})
	q := getQueue(t, r)
	if q.Gate != nil || runByID(q, "7").Waiting != nil {
		t.Fatalf("gate %+v, waiting %+v", q.Gate, runByID(q, "7").Waiting)
	}
}

func gateConfig(gate string) *config.Config {
	var c config.Config
	c.Capacity.CPUs, c.Capacity.Memory, c.Capacity.Reserve = 4, 12<<30, 2<<30
	c.Capacity.MaxLoad, c.Capacity.Gate = 1.5, gate
	return &c
}

// A machine that cannot be read does not stop serve: it says so once and runs one thing at a time.
func TestGateProbeFailureWarnsOnceAndAdmitsOneAtATime(t *testing.T) {
	clock := machine.NewFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	probe := busyMachine(clock, 0.1)
	probe.Fail(errors.New("sysctl: broken\nsecond line"))
	var out bytes.Buffer
	s := newScheduler(t.Context(), gateConfig("on"), Options{Probe: probe, Clock: clock, Log: log.New(&out, "", 0)})

	first, err := s.AdmitGrant(t.Context(), sched.Request{Cost: sched.Cost{CPUs: 1}})
	if err != nil {
		t.Fatal(err)
	}
	admitLabelled(s, "2", 1)
	untilQueued(t, s, 1)
	if st := s.Stats(); st.Running != 1 || st.Queue[0].Why != sched.WhyProbe {
		t.Fatalf("running %d, line %+v: want one at a time", st.Running, st.Queue)
	}
	first.Release()

	if got := out.String(); strings.Count(got, "cannot be read") != 1 || !strings.Contains(got, "sysctl: broken") || strings.Contains(got, "second line") {
		t.Fatalf("log = %q, want one warning with the first line of the error", got)
	}
}

// Gate off reads nothing and holds nothing: the capacity as configured.
func TestGateOffReadsNothing(t *testing.T) {
	clock := machine.NewFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	probe := busyMachine(clock, 400)
	probe.Fail(errors.New("never read"))
	var out bytes.Buffer
	s := newScheduler(t.Context(), gateConfig("off"), Options{Probe: probe, Clock: clock, Log: log.New(&out, "", 0)})
	for range 2 {
		g, err := s.AdmitGrant(t.Context(), sched.Request{Cost: sched.Cost{CPUs: 1}})
		if err != nil {
			t.Fatal(err)
		}
		defer g.Release()
	}
	if out.Len() != 0 || s.Stats().Gate.State != sched.GateOff {
		t.Fatalf("log %q, gate %+v", out.String(), s.Stats().Gate)
	}
}

// The gate's own limits come from the configuration: max_load moves the line the load closes it at.
func TestGateUsesTheConfiguredLoadLimit(t *testing.T) {
	clock := machine.NewFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	cfg := gateConfig("on")
	cfg.Capacity.MaxLoad = 0.5 // 4 CPUs: closes above 2
	s := newScheduler(t.Context(), cfg, Options{Probe: busyMachine(clock, 3), Clock: clock, Log: log.New(&bytes.Buffer{}, "", 0)})
	admitLabelled(s, "2", 1)
	untilQueued(t, s, 1)
	if st := s.Stats(); st.Gate.State != sched.GateClosed || !strings.Contains(st.Gate.Reason, "over 2.0") {
		t.Fatalf("gate = %+v, want closed over 2.0", st.Gate)
	}
}

// Memory that `auto` could not work out is not "no limit": with the gate on, work starts one at a time.
func TestGateUnknownMemoryAdmitsOneAtATime(t *testing.T) {
	clock := machine.NewFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	probe := busyMachine(clock, 0.1)
	probe.Set(func(s *machine.Sample) { s.MemTotal, s.MemAvailable = machine.Value[uint64]{}, machine.Value[uint64]{} })
	cfg := gateConfig("on")
	cfg.Capacity.Memory, cfg.Capacity.MemoryUnknown = 0, true
	s := newScheduler(t.Context(), cfg, Options{Probe: probe, Clock: clock, Log: log.New(&bytes.Buffer{}, "", 0)})

	first, err := s.AdmitGrant(t.Context(), sched.Request{Cost: sched.Cost{CPUs: 1}})
	if err != nil {
		t.Fatal(err)
	}
	defer first.Release()
	admitLabelled(s, "2", 1)
	untilQueued(t, s, 1)
	if st := s.Stats(); st.Running != 1 || st.Queue[0].Why != sched.WhyProbe {
		t.Fatalf("running %d, line %+v: want one at a time", st.Running, st.Queue)
	}
}
