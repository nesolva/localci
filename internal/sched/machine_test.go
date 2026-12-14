package sched

import (
	"context"
	"errors"
	"math/rand"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nesolva/localci/internal/machine"
)

const gibBytes = 1 << 30

// calm is a 16 GiB machine with 11 GiB free and nothing wrong: its reserve is 2 GiB, so 14 GiB may be used.
func calm() machine.Sample {
	return machine.Sample{
		Load1:        machine.Known(1.0),
		MemTotal:     machine.Known(uint64(16 * gibBytes)),
		MemAvailable: machine.Known(uint64(11 * gibBytes)),
		SwapOutBytes: machine.Known(uint64(0)),
		Pressure:     machine.Pressure{Level: machine.Known(machine.PressureNormal)},
	}
}

// counted is a fake machine that counts how often it is read.
type counted struct {
	*machine.Fake
	reads atomic.Int64
}

func (c *counted) Read(ctx context.Context) (machine.Sample, error) {
	c.reads.Add(1)
	return c.Fake.Read(ctx)
}

// rig is a scheduler on a fake machine and a fake clock.
type rig struct {
	t     *testing.T
	clock *machine.FakeClock
	probe *counted
	s     *Scheduler
}

func newRig(t *testing.T, cpus int, opts ...MachineOption) *rig {
	t.Helper()
	clock := machine.NewFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	probe := &counted{Fake: machine.NewFake(clock, calm())}
	return &rig{t: t, clock: clock, probe: probe, s: New(cpus, 0).WithMachine(probe, clock, opts...)}
}

func (r *rig) set(change func(s *machine.Sample)) { r.probe.Set(change) }

// start asks for admission in the background.
func (r *rig) start(req Request) <-chan *Grant {
	ch := make(chan *Grant, 1)
	go func() {
		g, err := r.s.AdmitGrant(context.Background(), req)
		if err != nil {
			r.t.Error(err)
		}
		ch <- g
	}()
	return ch
}

// admitted is the grant of a request that is expected to start.
func (r *rig) admitted(ch <-chan *Grant) *Grant {
	r.t.Helper()
	select {
	case g := <-ch:
		return g
	case <-time.After(2 * time.Second):
		r.t.Fatalf("not admitted; line: %+v, gate: %+v", r.s.Stats().Queue, r.s.Stats().Gate)
		return nil
	}
}

// notAdmitted fails if the request has started.
func (r *rig) notAdmitted(ch <-chan *Grant) {
	r.t.Helper()
	select {
	case <-ch:
		r.t.Fatal("admitted, want waiting")
	default:
	}
}

// waitsFor returns once the head of the line waits for why; it fails the test if the line never gets there.
func (r *rig) waitsFor(why Why) Waiter {
	r.t.Helper()
	var head Waiter
	waitFor(r.t, func() bool {
		q := r.s.Stats().Queue
		if len(q) == 0 || q[0].Why != why || q[0].Detail == "" {
			return false
		}
		head = q[0]
		return true
	})
	return head
}

// enqueued waits until n requests are in line.
func (r *rig) enqueued(n int) {
	r.t.Helper()
	waitFor(r.t, func() bool { return len(r.s.Stats().Queue) == n })
}

// settle makes the scheduler look at the line once more, so that a request that was going to start has started.
func (r *rig) settle() { r.s.pump(false) }

// until passes time, a second at a time, until the request starts on its own.
func (r *rig) until(ch <-chan *Grant, limit time.Duration) *Grant {
	r.t.Helper()
	for ; limit > 0; limit -= time.Second {
		select {
		case g := <-ch:
			return g
		default:
		}
		r.pass(time.Second)
	}
	return r.admitted(ch)
}

// pass moves the clock forward a second at a time and waits after each for the scheduler to have looked at the line
// and set its timer again.
func (r *rig) pass(d time.Duration) {
	r.t.Helper()
	for ; d > 0; d -= time.Second {
		r.timer()
		r.clock.Advance(time.Second)
		r.timer()
	}
}

func (r *rig) timer() {
	r.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := r.clock.AwaitTimers(ctx, 1); err != nil {
		r.t.Fatal("the scheduler has no timer set, though work runs or waits")
	}
}

func cpus(n int, mem uint64) Request { return Request{Cost: Cost{CPUs: n, Memory: mem}} }

// Four grants that have reserved memory and not touched it must still count: the machine shows plenty free only
// because they have not grown yet. A fifth and sixth request that would not fit once they do wait, in order, and say
// why.
func TestIncidentIdleGrantsKeepTheirReservation(t *testing.T) {
	r := newRig(t, 8)
	var grants []*Grant
	for range 4 {
		grants = append(grants, r.admitted(r.start(cpus(1, 2*gibBytes))))
	}
	five := r.start(Request{Cost: Cost{CPUs: 1, Memory: 2 * gibBytes}, Label: "five"})
	r.enqueued(1)
	six := r.start(cpus(1, 2*gibBytes))
	r.enqueued(2)
	head := r.waitsFor(WhyMemory)
	if head.Label != "five" || !strings.Contains(head.Detail, "yet to use") {
		t.Fatalf("head = %+v, want five waiting for memory and saying what is held back", head)
	}
	if q := r.s.Stats().Queue; q[1].Why != WhyQueued {
		t.Fatalf("second = %+v, want queued behind the first", q[1])
	}
	r.settle()
	r.notAdmitted(five)
	r.notAdmitted(six)

	grants[0].Release()
	g := r.admitted(five)
	r.waitsFor(WhyMemory) // six, now at the head, still does not fit
	r.notAdmitted(six)
	if running := r.s.Stats().Running; running != 4 {
		t.Fatalf("running = %d, want 4", running)
	}
	g.Release()
}

// What a grant has been seen to use is not reserved twice: the machine already reports it as taken.
func TestMemoryObservedUseIsNotCountedTwice(t *testing.T) {
	r := newRig(t, 8)
	var grants []*Grant
	for range 4 {
		grants = append(grants, r.admitted(r.start(cpus(1, 2*gibBytes))))
	}
	// They have grown into what they reserved, and 7 GiB is what is left.
	r.set(func(s *machine.Sample) { s.MemAvailable = machine.Known(uint64(7 * gibBytes)) })
	for _, g := range grants {
		g.Observe(2 * gibBytes)
	}
	five := r.start(cpus(1, 2*gibBytes))
	r.waitsFor(WhyMemory) // the reading still in use is from before they grew
	r.pass(2 * time.Second)
	r.admitted(five)
}

// A 1 GiB machine is no bigger than the smallest reserve of a larger one: it keeps half of itself, and work starts.
func TestSmallMachineStillStartsWork(t *testing.T) {
	r := newRig(t, 2)
	r.set(func(s *machine.Sample) {
		s.MemTotal, s.MemAvailable = machine.Known(uint64(gibBytes)), machine.Known(uint64(700<<20))
	})
	r.admitted(r.start(cpus(1, 3*gibBytes/2))).Release()
}

// Without the machine's total the smallest reserve still holds: not knowing the size is not keeping nothing free.
func TestSmallMachineRuleKeepsAReserveWithoutATotal(t *testing.T) {
	r := newRig(t, 2)
	r.set(func(s *machine.Sample) {
		s.MemTotal, s.MemAvailable = machine.Value[uint64]{}, machine.Known(uint64(700<<20))
	})
	ch := r.start(Request{Exclusive: true})
	r.waitsFor(WhyMemory)
	r.notAdmitted(ch)
	r.set(func(s *machine.Sample) { s.MemAvailable = machine.Known(uint64(2 * gibBytes)) })
	r.pass(2 * time.Second)
	r.admitted(ch).Release()
}

// Memory that is free now decides, not the machine's size: 3 GiB free cannot take 2 GiB and the reserve.
func TestMemoryFreeNowDecides(t *testing.T) {
	r := newRig(t, 4)
	r.set(func(s *machine.Sample) { s.MemAvailable = machine.Known(uint64(3 * gibBytes)) })
	ch := r.start(cpus(1, 2*gibBytes))
	r.waitsFor(WhyMemory)
	r.set(func(s *machine.Sample) { s.MemAvailable = machine.Known(uint64(8 * gibBytes)) })
	r.pass(3 * time.Second)
	r.admitted(ch)
}

// The memory ceiling and the Docker VM are the machine's now, not what they were when the scheduler was made.
func TestDynamicCapacityFollowsTheMachine(t *testing.T) {
	r := newRig(t, 4)
	r.s = New(4, 2*gibBytes).WithMachine(r.probe, r.clock) // 2 GiB is what New was given at start
	g := r.admitted(r.start(cpus(1, 5*gibBytes)))
	if g.Note() != "" || r.s.Stats().UsedMemory != 5*gibBytes {
		t.Fatalf("5 GiB on a 16 GiB machine was cut or run alone: note %q, used %d", g.Note(), r.s.Stats().UsedMemory)
	}
	want := uint64(16*gibBytes) - derivedReserve(16*gibBytes)
	if got := r.s.Capacity().Memory; got != want {
		t.Fatalf("capacity = %d, want %d", got, want)
	}
	r.set(func(s *machine.Sample) { s.MemTotal = machine.Known(uint64(32 * gibBytes)) })
	r.pass(2 * time.Second)
	if got, want := r.s.Capacity().Memory, uint64(32*gibBytes)-derivedReserve(32*gibBytes); got != want {
		t.Fatalf("capacity after the machine grew = %d, want %d", got, want)
	}
}

func TestDynamicDockerVMIsReadWhenAsked(t *testing.T) {
	r := newRig(t, 8)
	docker := func(total uint64) func(s *machine.Sample) {
		return func(s *machine.Sample) {
			s.Docker, s.DockerTotal, s.DockerUsed = machine.DockerOK, machine.Known(total), machine.Known(uint64(0))
		}
	}
	stack := Request{Cost: Cost{CPUs: 1, Memory: gibBytes, Docker: 5 * gibBytes}}
	r.set(docker(8 * gibBytes))
	g := r.admitted(r.start(stack))
	if g.Note() != "" {
		t.Fatalf("a 5 GiB stack on an 8 GiB VM: %q", g.Note())
	}
	g.Release()

	r.set(docker(4 * gibBytes)) // the VM was resized while localci ran: 3 GiB may be used
	r.clock.Advance(time.Minute)
	g = r.admitted(r.start(stack))
	if want := "runs alone: needs 5.0 GiB of Docker memory, Docker has 3.0 GiB"; g.Note() != want {
		t.Fatalf("note = %q, want %q", g.Note(), want)
	}
}

// No Docker on the machine means the Docker condition does not apply.
func TestDynamicNoDockerDoesNotLimit(t *testing.T) {
	r := newRig(t, 4)
	r.set(func(s *machine.Sample) { s.Docker = machine.DockerAbsent })
	r.admitted(r.start(Request{Cost: Cost{CPUs: 1, Memory: gibBytes, Docker: 50 * gibBytes}}))
}

// A closed gate keeps the line in order, and opening it serves the large request before the small one behind it.
func TestStarvedNeitherByTheGateNorByLaterRequests(t *testing.T) {
	r := newRig(t, 4)
	r.set(func(s *machine.Sample) { s.Load1 = machine.Known(30.0) })
	big := r.start(cpus(4, gibBytes))
	r.enqueued(1)
	small := r.start(cpus(1, gibBytes))
	r.enqueued(2)
	if head := r.waitsFor(WhyLoad); !strings.Contains(head.Detail, "load") {
		t.Fatalf("detail = %q", head.Detail)
	}

	r.set(func(s *machine.Sample) { s.Load1 = machine.Known(1.0) })
	gb := r.until(big, 30*time.Second) // the large request starts first, though the small one would fit sooner
	r.settle()
	r.notAdmitted(small) // the large one holds every CPU
	r.waitsFor(WhyQueued)
	gb.Release()
	r.admitted(small)
}

// Load over the limit queues work. It starts again by itself once every signal has stayed calm for the window, and a
// reading in between the two lines starts the window over.
func TestGateReopensAloneAfterTheWindow(t *testing.T) {
	r := newRig(t, 4) // closes above 6, calm below 4
	r.set(func(s *machine.Sample) { s.Load1 = machine.Known(30.0) })
	ch := r.start(cpus(1, gibBytes))
	r.waitsFor(WhyLoad)
	if g := r.s.Stats().Gate; g.State != GateClosed || !strings.Contains(g.Reason, "load") {
		t.Fatalf("gate = %+v", g)
	}

	r.set(func(s *machine.Sample) { s.Load1 = machine.Known(2.0) })
	r.pass(10 * time.Second)
	r.notAdmitted(ch)
	r.set(func(s *machine.Sample) { s.Load1 = machine.Known(5.0) }) // under the closing line, over the calm one
	r.pass(10 * time.Second)
	r.notAdmitted(ch)
	if g := r.s.Stats().Gate; g.State != GateClosed {
		t.Fatalf("gate = %+v, want it still closed", g)
	}

	r.set(func(s *machine.Sample) { s.Load1 = machine.Known(2.0) })
	// Admitted without a new request, after the fifteen seconds of the window.
	g := r.until(ch, 30*time.Second)
	if st := r.s.Stats(); st.Running != 1 || st.Gate.State != GateOpen {
		t.Fatalf("stats = %+v", st)
	}
	g.Release()
}

// Each signal closes the gate by itself; a reading between the closing and the calm line does not close an open one.
func TestGateSignals(t *testing.T) {
	cases := []struct {
		name   string
		change func(s *machine.Sample)
		why    Why // empty: admitted
	}{
		{"load over the limit", func(s *machine.Sample) { s.Load1 = machine.Known(30.0) }, WhyLoad},
		{"memory pressure critical", func(s *machine.Sample) { s.Pressure.Level = machine.Known(machine.PressureCritical) }, WhyPressure},
		{"memory pressure warning, as on a calm Mac", func(s *machine.Sample) { s.Pressure.Level = machine.Known(machine.PressureWarning) }, ""},
		{"memory stall on Linux", func(s *machine.Sample) {
			s.Pressure = machine.Pressure{Stall: machine.Known(35.0)}
		}, WhyPressure},
		{"load between the two lines", func(s *machine.Sample) { s.Load1 = machine.Known(5.0) }, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, 4)
			r.set(c.change)
			ch := r.start(cpus(1, gibBytes))
			if c.why == "" {
				r.admitted(ch)
				return
			}
			r.waitsFor(c.why)
			r.notAdmitted(ch)
		})
	}
}

// Swapping out is judged by its rate over ten seconds: the first reading after idle cannot tell, so it admits; one
// window over the limit is not enough, and swapping that keeps up for a second window closes the gate.
func TestGateSwapRate(t *testing.T) {
	r := newRig(t, 4)
	g := r.admitted(r.start(cpus(1, gibBytes))) // the first reading has no earlier one: it admits
	r.probe.SetSwapRate(100 << 20)
	r.pass(12 * time.Second)
	r.admitted(r.start(cpus(1, gibBytes))).Release() // one window over the limit
	r.pass(10 * time.Second)
	r.start(cpus(1, gibBytes))
	if head := r.waitsFor(WhySwap); !strings.Contains(head.Detail, "MiB/s") {
		t.Fatalf("detail = %q", head.Detail)
	}
	g.Release()
}

// One burst of swapping, such as a large idle process paged out at once, is in one window only: it never closes the
// gate, neither while it is in the last window nor once it is in the one before.
func TestGateSwapBurstDoesNotClose(t *testing.T) {
	r := newRig(t, 4)
	g := r.admitted(r.start(cpus(1, gibBytes)))
	r.pass(10 * time.Second)
	r.admitted(r.start(cpus(1, gibBytes))).Release()
	r.set(func(s *machine.Sample) { s.SwapOutBytes = machine.Known(uint64(800 << 20)) }) // 80 MiB/s over ten seconds
	for range 15 {
		r.pass(2 * time.Second)
		r.admitted(r.start(cpus(1, gibBytes))).Release()
	}
	if st := r.s.Stats().Gate; st.State != GateOpen {
		t.Fatalf("gate = %+v, want open after a single burst", st)
	}
	g.Release()
}

// When the machine cannot be read, work starts one at a time; when it can again, the line moves.
func TestProbeFailureAdmitsOneAtATime(t *testing.T) {
	r := newRig(t, 8)
	r.probe.Fail(errors.New("sysctl: broken"))
	first := r.admitted(r.start(cpus(1, gibBytes)))
	second := r.start(cpus(1, gibBytes))
	if head := r.waitsFor(WhyProbe); !strings.Contains(head.Detail, "sysctl: broken") {
		t.Fatalf("detail = %q, want the error", head.Detail)
	}
	r.probe.Fail(nil)
	r.pass(2 * time.Second)
	g2 := r.admitted(second) // next to the first one
	if r.s.Stats().Running != 2 {
		t.Fatal("the second did not start next to the first")
	}
	first.Release()
	g2.Release()

	// A failing probe does not keep an idle machine from starting work.
	r.probe.Fail(errors.New("again"))
	r.clock.Advance(time.Hour)
	r.admitted(r.start(cpus(1, gibBytes)))
}

// A figure the platform does not have is not a signal, so a Linux machine without swap counter or pressure file is
// not slowed.
func TestProbeMissingSignalDoesNotLimit(t *testing.T) {
	r := newRig(t, 8)
	r.set(func(s *machine.Sample) {
		s.SwapOutBytes, s.Pressure = machine.Value[uint64]{}, machine.Pressure{}
	})
	r.admitted(r.start(cpus(1, gibBytes)))
	r.admitted(r.start(cpus(1, gibBytes)))
	r.admitted(r.start(cpus(1, gibBytes)))
}

// A memory limit the user set stays an upper limit when the machine's RAM is known: it only ever lowers the ceiling.
func TestMemoryLimitStaysAnUpperLimit(t *testing.T) {
	r := newRig(t, 8, WithMemoryLimit(4*gibBytes))
	g := r.admitted(r.start(cpus(1, 5*gibBytes)))
	if want := "runs alone: needs 5.0 GiB of memory, machine has 4.0 GiB"; g.Note() != want {
		t.Fatalf("note = %q, want %q", g.Note(), want)
	}
	g.Release()
	if c := r.s.Capacity().Memory; c != 4*gibBytes {
		t.Fatalf("capacity = %d, want the user's 4 GiB", c)
	}

	// A limit above what the machine allows changes nothing.
	r = newRig(t, 8, WithMemoryLimit(64*gibBytes))
	r.admitted(r.start(cpus(1, gibBytes)))
	if c, want := r.s.Capacity().Memory, uint64(16*gibBytes)-derivedReserve(16*gibBytes); c != want {
		t.Fatalf("capacity = %d, want %d", c, want)
	}
}

// Memory that could not be worked out is no limit at all for the figures, but work starts one at a time.
func TestMemoryUnknownAdmitsOneAtATime(t *testing.T) {
	r := newRig(t, 8, WithMemoryUnknown())
	r.set(func(s *machine.Sample) { s.MemTotal, s.MemAvailable = machine.Value[uint64]{}, machine.Value[uint64]{} })
	first := r.admitted(r.start(cpus(1, gibBytes)))
	second := r.start(cpus(1, gibBytes))
	if head := r.waitsFor(WhyProbe); !strings.Contains(head.Detail, "memory is unknown") {
		t.Fatalf("detail = %q", head.Detail)
	}
	first.Release()
	r.admitted(second).Release()

	// Once the machine says how much memory it has, the figures decide again.
	r.set(func(s *machine.Sample) { *s = calm() })
	r.clock.Advance(time.Hour)
	a := r.admitted(r.start(cpus(1, gibBytes)))
	r.admitted(r.start(cpus(1, gibBytes)))
	a.Release()
}

// A request larger than the machine, or an exclusive one, runs alone and says so; it takes the machine and holds back
// what is behind it.
func TestOversizedRunsAloneAndSaysSo(t *testing.T) {
	r := newRig(t, 8)
	ceiling := uint64(16*gibBytes) - derivedReserve(16*gibBytes)
	g := r.admitted(r.start(cpus(1, 20*gibBytes)))
	if want := "runs alone: needs 20.0 GiB of memory, machine has 14.0 GiB"; g.Note() != want {
		t.Fatalf("note = %q, want %q", g.Note(), want)
	}
	if used := r.s.Stats().UsedMemory; used != ceiling {
		t.Fatalf("holds %d, want the machine's %d", used, ceiling)
	}
	behind := r.start(cpus(1, gibBytes))
	r.enqueued(1)
	r.waitsFor(WhyQueued)
	r.settle()
	r.notAdmitted(behind)
	g.Release()
	r.admitted(behind).Release()

	x := r.admitted(r.start(Request{Exclusive: true}))
	if x.Note() != "runs alone: exclusive" || r.s.Stats().UsedCPUs != 8 {
		t.Fatalf("exclusive: note %q, used %d CPUs", x.Note(), r.s.Stats().UsedCPUs)
	}
	x.Release()

	over := r.admitted(r.start(Request{Cost: Cost{MilliCPUs: 9500, Memory: gibBytes}}))
	if want := "runs alone: needs 9.5 CPUs, machine has 8 CPUs"; over.Note() != want {
		t.Fatalf("note = %q, want %q", over.Note(), want)
	}
}

// An oversized request waits for the running work to finish, holds the line meanwhile, and leaves it when cancelled.
func TestOversizedWaitsForEmptyMachineAndLeavesOnCancel(t *testing.T) {
	r := newRig(t, 8)
	running := r.admitted(r.start(cpus(1, gibBytes)))
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { _, err := r.s.AdmitGrant(ctx, cpus(1, 20*gibBytes)); errc <- err }()
	if head := r.waitsFor(WhyAlone); !strings.HasPrefix(head.Detail, "runs alone: needs 20.0 GiB") {
		t.Fatalf("detail = %q", head.Detail)
	}
	small := r.start(cpus(1, gibBytes))
	r.enqueued(2)
	r.settle()
	r.notAdmitted(small) // it would fit, but the large request is first

	cancel()
	if err := <-errc; !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	r.admitted(small)
	if q := r.s.Stats().Queue; len(q) != 0 {
		t.Fatalf("line = %+v, want it empty", q)
	}
	running.Release()
}

// Alone is not the same as anyhow: a machine that is overloaded or has nothing free does not take it either.
func TestOversizedNeedsACalmMachine(t *testing.T) {
	r := newRig(t, 4)
	r.set(func(s *machine.Sample) { s.Load1 = machine.Known(30.0) })
	ch := r.start(Request{Exclusive: true})
	r.waitsFor(WhyLoad)

	r.set(func(s *machine.Sample) {
		s.Load1, s.MemAvailable = machine.Known(1.0), machine.Known(uint64(gibBytes))
	})
	r.pass(18 * time.Second)
	r.waitsFor(WhyMemory)
	r.notAdmitted(ch)
	r.set(func(s *machine.Sample) { s.MemAvailable = machine.Known(uint64(8 * gibBytes)) })
	r.pass(2 * time.Second)
	r.admitted(ch)
}

// In warn mode the machine's verdict is reported and work starts as it would without a machine.
func TestWarnReportsAndAdmitsAnyway(t *testing.T) {
	r := newRig(t, 4, WithMode(ModeWarn))
	r.set(func(s *machine.Sample) { s.Load1 = machine.Known(30.0) })
	g := r.admitted(r.start(cpus(1, gibBytes)))
	if !strings.Contains(g.Warning(), "load") {
		t.Fatalf("warning = %q", g.Warning())
	}
	if st := r.s.Stats(); st.Gate.State != GateClosed {
		t.Fatalf("gate = %+v, want it reported closed", st.Gate)
	}
}

// In warn mode an old reading holds nothing back, as without a machine, and says nothing: a warning built from a
// reading that is not fresh would describe a machine that is gone, and one said earlier is dropped.
func TestWarnAdmitsOnAnOldReading(t *testing.T) {
	r := newRig(t, 4, WithMode(ModeWarn))
	r.set(func(s *machine.Sample) { s.Load1 = machine.Known(30.0) })
	r.admitted(r.start(cpus(1, gibBytes))).Release()
	r.clock.Advance(time.Hour) // the reading is now old

	w := &waiter{req: cpus(1, gibBytes), milli: 1000, memory: gibBytes, ready: make(chan struct{}), why: WhyQueued,
		warning: "the machine would have made this wait (load): earlier"}
	r.s.mu.Lock()
	r.s.queue = append(r.s.queue, w)
	r.s.dispatch()
	granted, warning := w.granted, w.warning
	r.s.mu.Unlock()
	if !granted || warning != "" {
		t.Fatalf("granted = %v, warning = %q, want granted at once and no warning", granted, warning)
	}
}

// hanging is a probe that can be made to stop answering. A read that has begun stays in Read until release is called.
type hanging struct {
	*counted
	hang    atomic.Bool
	entered chan struct{} // receives once for each read that hangs
	free    chan struct{}
	once    sync.Once
}

func newHanging(t *testing.T, r *rig) *hanging {
	h := &hanging{counted: r.probe, entered: make(chan struct{}, 8), free: make(chan struct{})}
	t.Cleanup(h.release)
	r.s.live.probe = h
	return h
}

func (h *hanging) release() { h.once.Do(func() { close(h.free) }) }

func (h *hanging) Read(ctx context.Context) (machine.Sample, error) {
	if h.hang.Load() {
		h.entered <- struct{}{}
		<-h.free
	}
	return h.counted.Read(ctx)
}

// probing says whether a read of the probe is still in progress.
func probing(s *Scheduler) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.live.probing
}

// A probe that stops answering is a failed reading once its time is up, not a scheduler that stops: work starts one
// at a time and says why. Only one read is ever in progress, and what a read that comes back late says is not taken
// for the machine as it is now.
func TestOnHungProbeIsAFailedReading(t *testing.T) {
	r := newRig(t, 8, WithMode(ModeOn))
	h := newHanging(t, r)
	h.hang.Store(true)
	r.set(func(s *machine.Sample) { s.Load1 = machine.Known(30.0) }) // what the late read will say
	first := r.start(cpus(1, gibBytes))
	<-h.entered
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := r.clock.AwaitGuards(ctx, 1); err != nil {
		t.Fatal("the read has no deadline")
	}
	r.clock.Advance(time.Minute)
	g := r.admitted(first)
	second := r.start(cpus(1, gibBytes))
	if head := r.waitsFor(WhyProbe); !strings.Contains(head.Detail, "did not answer") {
		t.Fatalf("detail = %q, want the probe's silence as the reason", head.Detail)
	}
	r.pass(3 * time.Second)
	if n := len(h.entered); n != 0 {
		t.Fatalf("%d more reads began while one was hanging", n)
	}
	h.release()
	waitFor(t, func() bool { return !probing(r.s) })
	if st := r.s.Stats(); st.Gate.State == GateClosed {
		t.Fatalf("gate = %+v: a read that came back late was taken as the machine now", st.Gate)
	}
	r.notAdmitted(second)
	g.Release()
	r.until(second, 10*time.Second).Release()
}

// In warn a probe that hangs delays nothing: a request that gives up leaves at once, the next one starts, and a
// release returns, all without the clock moving.
func TestWarnHungProbeDelaysNothing(t *testing.T) {
	r := newRig(t, 8, WithMode(ModeWarn))
	h := newHanging(t, r)
	h.hang.Store(true)
	ctx, cancel := context.WithCancel(context.Background())
	gone := make(chan error, 1)
	go func() {
		g, err := r.s.AdmitGrant(ctx, cpus(1, gibBytes))
		if err == nil {
			g.Release() // it was admitted as it was cancelled: warn holds nothing back
		}
		gone <- err
	}()
	<-h.entered
	cancel()
	select {
	case err := <-gone:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a cancelled request is stuck behind the hanging probe")
	}
	var g *Grant
	within(t, 2*time.Second, "a request starts although the probe hangs", func() {
		g = r.admitted(r.start(cpus(1, gibBytes)))
	})
	within(t, 2*time.Second, "release returns", g.Release)
	if g.Warning() != "" {
		t.Fatalf("warning = %q, want none: nothing was read", g.Warning())
	}
	if n := len(h.entered); n != 0 {
		t.Fatalf("%d more reads began while one was hanging", n)
	}
}

// In warn the loop reads the machine as often as in on, also when a read takes a while: a look that comes while the
// reading is younger than that does not read, so a loop that does not wait for its read would skip every other one, and
// what arrives in between would get no warning.
func TestWarnSlowReadKeepsTheCadence(t *testing.T) {
	r := newRig(t, 8, WithMode(ModeWarn))
	g := r.admitted(r.start(cpus(1, gibBytes)))
	defer g.Release()
	h := newHanging(t, r)
	h.hang.Store(true)

	r.timer()
	r.clock.Advance(sampleEvery) // the loop begins a read, and it is slow
	<-h.entered
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := r.clock.AwaitGuards(ctx, 1); err != nil {
		t.Fatal("the read has no deadline")
	}
	// While the read is in progress nobody may have set the timer of the next look.
	early, stop := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer stop()
	if r.clock.AwaitTimers(early, 1) == nil {
		t.Fatal("the loop set its next look before the read was over")
	}
	r.clock.Advance(300 * time.Millisecond)
	h.hang.Store(false)
	h.release()
	r.timer()
	before := r.probe.reads.Load()
	r.clock.Advance(sampleEvery)
	waitFor(t, func() bool { return r.probe.reads.Load() > before })
}

func TestModeOffReadsNothing(t *testing.T) {
	r := newRig(t, 4, WithMode(ModeOff))
	r.admitted(r.start(cpus(1, gibBytes))).Release()
	if r.probe.reads.Load() != 0 || r.s.Stats().Gate.State != GateOff {
		t.Fatalf("reads = %d, gate = %+v", r.probe.reads.Load(), r.s.Stats().Gate)
	}
}

// With nothing running and nothing waiting there is no goroutine, no timer and no reading, however long it lasts.
func TestIdleLeavesNothingBehind(t *testing.T) {
	base := runtime.NumGoroutine()
	r := newRig(t, 4)
	g := r.admitted(r.start(cpus(1, gibBytes)))
	r.pass(4 * time.Second)
	g.Release()
	reads := r.probe.reads.Load()

	r.clock.Advance(time.Hour) // the timer that was set when the work stopped comes due here, and must not be set again
	waitFor(t, func() bool { return runtime.NumGoroutine() <= base })
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	if err := r.clock.AwaitTimers(gone, 1); err == nil {
		t.Fatal("a timer is set though nothing runs or waits")
	}
	if got := r.probe.reads.Load(); got != reads {
		t.Fatalf("the machine was read %d more times while idle", got-reads)
	}
	// An idle hour is not a closed gate: the next request starts at once.
	r.admitted(r.start(cpus(1, gibBytes)))
}

// Many requests of every size, some of them cancelled while they wait or just as they start, on the machine-gated
// path: everyone is served or gone, nothing runs next to a request that runs alone, and nothing is left held.
func TestStressGatedAdmissionServesEveryoneAndCleansUp(t *testing.T) {
	r := newRig(t, 6)
	rng := rand.New(rand.NewSource(11))
	reqs := make([]Request, 200)
	for i := range reqs {
		reqs[i] = Request{Cost: Cost{CPUs: 1 + rng.Intn(8), Memory: uint64(rng.Intn(5)+1) << 30}, Exclusive: i%37 == 0}
	}
	var served, gone atomic.Int64
	var wg sync.WaitGroup
	within(t, 20*time.Second, "every request served or gone", func() {
		for i, req := range reqs {
			ctx, cancel := context.WithCancel(context.Background())
			wg.Add(1)
			if i%5 == 0 {
				go cancel()
			}
			go func() {
				defer wg.Done()
				defer cancel()
				g, err := r.s.AdmitGrant(ctx, req)
				if err != nil {
					gone.Add(1)
					return
				}
				if st := r.s.Stats(); st.UsedCPUs > 6 || (g.Note() != "" && st.Running != 1) {
					t.Errorf("a grant ran with %+v while another ran alone or over capacity", st)
				}
				g.Observe(req.Memory / 2)
				runtime.Gosched()
				g.Release()
				served.Add(1)
			}()
		}
		wg.Wait()
	})
	if served.Load()+gone.Load() != int64(len(reqs)) {
		t.Fatalf("served %d, gone %d, of %d", served.Load(), gone.Load(), len(reqs))
	}
	if st := r.s.Stats(); st.Running != 0 || st.Waiting != 0 || st.UsedCPUs != 0 || st.UsedMemory != 0 {
		t.Fatalf("stats after drain = %+v", st)
	}
}

// A booking corrected while the work runs counts at once for what is asked next, never refuses the work itself, and
// is given back as corrected.
func TestCorrectRebooksARunningGrant(t *testing.T) {
	r := newRig(t, 8)
	first := r.admitted(r.start(cpus(1, gibBytes)))
	first.Correct(100 * gibBytes) // more than the machine: it holds all localci may use
	if got, ceil := r.s.Stats().UsedMemory, r.s.Capacity().Memory; got != ceil {
		t.Fatalf("used = %d, want the ceiling %d", got, ceil)
	}
	next := r.start(cpus(1, gibBytes))
	r.notAdmitted(next)

	first.Correct(gibBytes)
	second := r.admitted(next)
	first.Release()
	first.Correct(4 * gibBytes)
	second.Release()
	if got := r.s.Stats().UsedMemory; got != 0 {
		t.Fatalf("used = %d after every release, want 0", got)
	}
}
