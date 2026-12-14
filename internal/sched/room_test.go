package sched

import (
	"testing"
	"time"

	"github.com/nesolva/localci/internal/machine"
)

// wantRoom checks what Room gives to the grant own, in whole GiB; unknown means no figure.
const unknown = -1

func (r *rig) wantRoom(own *Grant, memory, docker int) {
	r.t.Helper()
	m, d := r.s.Room(own)
	for _, f := range []struct {
		name string
		got  machine.Value[uint64]
		want int
	}{{"memory", m, memory}, {"Docker memory", d, docker}} {
		v, ok := f.got.Get()
		switch {
		case f.want == unknown && ok:
			r.t.Fatalf("%s = %s, want no figure", f.name, gib(v))
		case f.want != unknown && (!ok || v != uint64(f.want)*gibBytes):
			r.t.Fatalf("%s = %s (known: %v), want %d GiB", f.name, gib(v), ok, f.want)
		}
	}
}

func (r *rig) free(n uint64) {
	r.set(func(s *machine.Sample) { s.MemAvailable = machine.Known(n * gibBytes) })
}

// What running work has used is out of the free memory already, and what it has reserved and not used yet is taken off
// it: each once. The caller's own grant goes back before the figure is asked for, so it is not held against it.
func TestRoomCountsUsedOnceAndUnusedOnce(t *testing.T) {
	r := newRig(t, 8) // 16 GiB, 2 kept back, 11 free
	own := r.admitted(r.start(cpus(1, 2*gibBytes)))
	other := r.admitted(r.start(cpus(1, 4*gibBytes)))
	r.wantRoom(own, 11-2-4, unknown)

	other.Observe(3 * gibBytes) // and 3 GiB less are free
	r.free(8)
	r.pass(2 * time.Second)
	r.wantRoom(own, 8-2-1, unknown)

	other.Observe(6 * gibBytes) // past what it reserved
	r.free(5)
	r.pass(2 * time.Second)
	r.wantRoom(own, 5-2, unknown)
}

// What is asked for by the figure starts, at the latest when nothing else runs. What the other work was seen to use is
// no promise of what comes back: processes that share memory each count it, and containers left behind stay.
func TestRoomIsGrantedOnceOtherWorkEnds(t *testing.T) {
	r := newRig(t, 8) // 2 kept back, 11 free
	vm := func(used, ours uint64) {
		r.set(func(s *machine.Sample) {
			s.Docker, s.DockerTotal = machine.DockerOK, machine.Known(uint64(16*gibBytes))
			s.DockerUsed, s.DockerLocalci = machine.Known(used*gibBytes), machine.Known(ours*gibBytes)
		})
	}
	vm(6, 4) // 4 of localci's own, left behind by work that ended badly
	other := r.admitted(r.start(Request{Cost: Cost{CPUs: 1, Memory: 6 * gibBytes, Docker: 4 * gibBytes}}))
	own := r.admitted(r.start(Request{Cost: Cost{CPUs: 1, Memory: gibBytes}, CountsDocker: true}))
	other.Observe(6 * gibBytes) // the sum of its processes: the machine has 3 less
	r.free(8)
	vm(8, 6)
	r.pass(2 * time.Second)
	memory, docker := r.s.Room(own)
	m, _ := memory.Get()
	d, _ := docker.Get()

	own.Release()
	next := r.start(Request{Cost: Cost{CPUs: 1, Memory: m, Docker: d}})
	other.Release()
	r.free(11)
	vm(6, 4)
	r.until(next, 10*time.Second)
}

// With `capacity.memory` set by hand, what other work holds of it is not there to plan with, however much is free: the
// admission would make a count sized to the whole limit wait for that work to end.
func TestRoomUnderAMemoryLimit(t *testing.T) {
	r := newRig(t, 8, WithMemoryLimit(10*gibBytes))
	r.set(func(s *machine.Sample) { s.MemTotal = machine.Known(uint64(64 * gibBytes)) })
	r.free(60)
	own := r.admitted(r.start(cpus(1, 2*gibBytes)))
	r.admitted(r.start(cpus(1, 4*gibBytes)))
	r.wantRoom(own, 10-4, unknown)
}

// The Docker VM's figure has the same shape: what running work has reserved and no container of localci's holds is
// taken off what is free.
func TestRoomDockerVM(t *testing.T) {
	r := newRig(t, 8)
	r.set(func(s *machine.Sample) {
		s.Docker, s.DockerTotal = machine.DockerOK, machine.Known(uint64(16*gibBytes))
		s.DockerUsed, s.DockerLocalci = machine.Known(uint64(9*gibBytes)), machine.Known(uint64(3*gibBytes))
	})
	r.admitted(r.start(Request{Cost: Cost{CPUs: 1, Memory: gibBytes, Docker: 4 * gibBytes}}))
	own := r.admitted(r.start(Request{Cost: Cost{CPUs: 1, Memory: gibBytes}, CountsDocker: true}))
	r.wantRoom(own, 11-2-1, 7-2-1)
}

// The figures come from the readings the scheduler makes anyway. Work that will count Docker stacks has them there
// from the start and while it runs, and nothing else asks Docker.
func TestRoomHasDockerFiguresOnlyForWorkThatCounts(t *testing.T) {
	r := newRig(t, 8)
	r.set(func(s *machine.Sample) {
		s.Docker, s.DockerTotal, s.DockerUsed = machine.DockerOK, machine.Known(uint64(16*gibBytes)), machine.Known(uint64(0))
	})
	plain := r.admitted(r.start(cpus(1, gibBytes)))
	r.wantRoom(plain, 11-2, unknown)

	own := r.admitted(r.start(Request{Cost: Cost{CPUs: 1, Memory: gibBytes}, CountsDocker: true})) // the reading is still fresh
	r.wantRoom(own, 11-2-1, 14)
	r.pass(3 * time.Second)
	r.wantRoom(own, 11-2-1, 14)

	own.Release()
	r.pass(3 * time.Second)
	r.wantRoom(plain, 11-2, unknown)
}

// With nothing to go by, or a gate that does not bind, there is no figure and the count is worked out as before.
func TestRoomWithoutFigures(t *testing.T) {
	for name, scheduler := range map[string]func(r *rig) *Grant{
		"no machine": func(r *rig) *Grant {
			r.s = New(8, 16*gibBytes)
			return r.admitted(r.start(cpus(1, gibBytes)))
		},
		"warn": func(r *rig) *Grant {
			r.s = New(8, 0).WithMachine(r.probe, r.clock, WithMode(ModeWarn))
			return r.admitted(r.start(cpus(1, gibBytes)))
		},
		"not read yet": func(*rig) *Grant { return nil },
		"available memory unknown": func(r *rig) *Grant {
			r.set(func(s *machine.Sample) { s.MemAvailable = machine.Value[uint64]{} })
			return r.admitted(r.start(cpus(1, gibBytes)))
		},
		"an old reading": func(r *rig) *Grant {
			r.admitted(r.start(cpus(1, gibBytes))).Release()
			r.clock.Advance(time.Minute)
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, 8)
			r.wantRoom(scheduler(r), unknown, unknown)
		})
	}
}
