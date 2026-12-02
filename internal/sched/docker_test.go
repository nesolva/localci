package sched

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nesolva/localci/internal/machine"
)

// vm sets what the fake daemon reports: the VM's memory, what its containers use, and of that what localci's own do.
func vm(total, used, ours uint64) func(s *machine.Sample) {
	return func(s *machine.Sample) {
		s.Docker, s.DockerTotal, s.DockerUsed, s.DockerLocalci = machine.DockerOK, machine.Known(total), machine.Known(used), machine.Known(ours)
	}
}

func stack(gib uint64) Request {
	return Request{Cost: Cost{CPUs: 1, Memory: gibBytes, Docker: gib * gibBytes}}
}

// A 7.75 GiB VM holds one 5 GiB suite, not two; the second starts when the first is gone.
func TestDockerSecondSuiteWaitsThenStarts(t *testing.T) {
	r := newRig(t, 8)
	const vmSize = 7*gibBytes + 3*gibBytes/4
	r.set(vm(vmSize, 0, 0))
	first := r.admitted(r.start(stack(5)))
	r.set(vm(vmSize, 5*gibBytes, 5*gibBytes)) // its containers are up

	second := r.start(stack(5))
	head := r.waitsFor(WhyMemory)
	if !strings.Contains(head.Detail, "of Docker memory") {
		t.Fatalf("detail = %q, want the Docker figures", head.Detail)
	}
	r.pass(3 * time.Second)
	r.notAdmitted(second)

	first.Release()
	r.set(vm(vmSize, 0, 0))
	r.until(second, 5*time.Second)
}

// What localci's own containers use is already in the VM's figure, so a running suite is not counted twice: the same
// room that holds a second suite when the first one's containers carry the label does not when they do not.
func TestDockerLabelledContainersAreCountedOnce(t *testing.T) {
	for _, c := range []struct {
		name string
		ours uint64
		runs bool
	}{{"labelled", 5 * gibBytes, true}, {"unlabelled", 0, false}} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, 8)
			r.set(vm(16*gibBytes, 0, 0))
			r.admitted(r.start(stack(5)))
			r.set(vm(16*gibBytes, 5*gibBytes, c.ours))
			r.clock.Advance(3 * time.Second)

			second := r.start(stack(5))
			if c.runs {
				r.admitted(second)
				return
			}
			r.waitsFor(WhyMemory)
			r.notAdmitted(second)
		})
	}
}

// Containers that are not localci's take room from what is offered, and give it back.
func TestDockerForeignContainersReduceWhatIsOffered(t *testing.T) {
	r := newRig(t, 8)
	r.set(vm(16*gibBytes, 9*gibBytes, 0)) // 7 GiB free; 5 GiB and the 2.7 GiB kept back need 7.7
	ch := r.start(stack(5))
	r.waitsFor(WhyMemory)
	r.pass(3 * time.Second)
	r.notAdmitted(ch)

	r.set(vm(16*gibBytes, 6*gibBytes, 0))
	r.until(ch, 3*time.Second)
}

// hangProbe is a machine whose Docker does not answer until the clock has moved on half a second, as the real probe
// gives up on a hung socket.
type hangProbe struct {
	*counted
	clock *machine.FakeClock
	hangs atomic.Bool
}

func (h *hangProbe) Read(ctx context.Context) (machine.Sample, error) {
	s, err := h.counted.Read(ctx)
	if !h.hangs.Load() || s.Docker == machine.DockerUnknown { // Docker was not asked for
		return s, err
	}
	select {
	case <-h.clock.After(500 * time.Millisecond):
	case <-ctx.Done():
	}
	s.Docker, s.DockerTotal, s.DockerUsed, s.DockerLocalci = machine.DockerUnknown, machine.Value[uint64]{}, machine.Value[uint64]{}, machine.Value[uint64]{}
	return s, errors.Join(err, &machine.DockerError{Err: errors.New("no answer")})
}

func hangRig(t *testing.T) (*rig, *hangProbe) {
	r := newRig(t, 8)
	h := &hangProbe{counted: r.probe, clock: r.clock}
	r.s = New(8, 0).WithMachine(h, r.clock)
	r.set(vm(16*gibBytes, 0, 0))
	return r, h
}

func (r *rig) awaitTimers(n int) {
	r.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := r.clock.AwaitTimers(ctx, n); err != nil {
		r.t.Fatal("the timer that was expected is not set")
	}
}

// A socket that hangs holds the line for the half second the probe gives it, no longer; what is waiting for Docker
// then runs one at a time, and Stats stays readable throughout.
func TestDockerHangDoesNotHoldTheLinePastHalfASecond(t *testing.T) {
	r, h := hangRig(t)
	first := r.admitted(r.start(stack(9))) // 9 GiB of 16: a second one does not fit
	second := r.start(stack(9))
	r.waitsFor(WhyMemory)

	h.hangs.Store(true)
	r.clock.Advance(3 * time.Second) // the reading is old: the next look reads Docker, and Docker hangs
	r.awaitTimers(1)                 // the probe is waiting out its half second
	stats := make(chan Stats, 1)
	go func() { stats <- r.s.Stats() }()
	select {
	case <-stats:
	case <-time.After(2 * time.Second):
		t.Fatal("Stats waits for the hung socket")
	}
	go first.Release()
	waitFor(t, func() bool { return r.s.Stats().Running == 0 })
	r.notAdmitted(second)

	r.clock.Advance(500 * time.Millisecond)
	g := r.admitted(second) // Docker is down and nothing else uses it: it runs
	third := r.start(stack(1))
	head := r.waitsFor(WhyProbe)
	if !strings.Contains(head.Detail, "Docker") {
		t.Fatalf("detail = %q, want it to name Docker", head.Detail)
	}
	g.Release()
	r.admitted(third)
}

// A request that needs no Docker is not made to wait by it: not by the Docker figures, and not by a Docker that does
// not answer.
func TestDockerUnrelatedRequestIsNeverDelayed(t *testing.T) {
	r, h := hangRig(t)
	h.hangs.Store(true)
	r.admitted(r.start(cpus(1, gibBytes))) // Docker is not asked: the hang would block it

	dockerWork := r.start(stack(1))
	r.awaitTimers(2) // the loop's, and the probe waiting out its half second
	r.clock.Advance(500 * time.Millisecond)
	r.admitted(dockerWork) // Docker did not answer; this one runs

	r.admitted(r.start(cpus(1, gibBytes))) // while Docker work runs and Docker is down, this still starts at once
}
