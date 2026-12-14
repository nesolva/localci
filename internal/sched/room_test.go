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

// Memory that running work holds comes back when it ends, so it counts towards what fits; what it has reserved and not
// used yet does not. The caller's own grant goes back before the figure is asked for, so it is not held against it.
func TestRoomCountsUsedOnceAndUnusedOnce(t *testing.T) {
	r := newRig(t, 8) // 16 GiB, 2 kept back, 11 free
	own := r.admitted(r.start(cpus(1, 2*gibBytes)))
	other := r.admitted(r.start(cpus(1, 4*gibBytes)))
	r.wantRoom(own, 11-2-4, unknown)

	other.Observe(3 * gibBytes) // and 3 GiB less are free
	r.free(8)
	r.pass(2 * time.Second)
	r.wantRoom(own, 8+3-2-1, unknown)

	other.Observe(6 * gibBytes) // past what it reserved: no more than the reservation counts as coming back
	r.free(5)
	r.pass(2 * time.Second)
	r.wantRoom(own, 5+4-2, unknown)

	r.free(15) // never over what localci may hold in all
	r.pass(2 * time.Second)
	r.wantRoom(own, 14, unknown)

	// The other work ends and gives its memory back: the figure worked out while it ran is admitted at once.
	r.free(5)
	r.pass(2 * time.Second)
	m, _ := r.s.Room(own)
	figure, _ := m.Get()
	other.Release()
	own.Release()
	r.free(11)
	r.clock.Advance(3 * time.Second)
	r.admitted(r.start(cpus(1, figure)))
}

// The Docker VM's figure has the same shape: what localci's own containers use counts towards it, what running work
// has reserved and no container of its own holds does not.
func TestRoomDockerVM(t *testing.T) {
	r := newRig(t, 8)
	vm := func(used, ours uint64) func(*machine.Sample) {
		return func(s *machine.Sample) {
			s.Docker, s.DockerTotal = machine.DockerOK, machine.Known(uint64(16*gibBytes))
			s.DockerUsed, s.DockerLocalci = machine.Known(used*gibBytes), machine.Known(ours*gibBytes)
		}
	}
	r.set(vm(9, 3))
	r.admitted(r.start(Request{Cost: Cost{CPUs: 1, Memory: gibBytes, Docker: 4 * gibBytes}}))
	own := r.admitted(r.start(Request{Cost: Cost{CPUs: 1, Memory: gibBytes}, CountsDocker: true}))
	// Docker: 7 free, 3 of localci's own coming back, 2 kept back, 1 reserved and not in a container yet.
	r.wantRoom(own, 11-2-1, 7+3-2-1)

	r.set(vm(9, 6)) // labelled containers past what running work reserved give back no more than that
	r.pass(2 * time.Second)
	r.wantRoom(own, 11-2-1, 7+4-2)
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
