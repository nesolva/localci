package suite

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nesolva/localci/internal/machine"
	"github.com/nesolva/localci/internal/sched"
	"github.com/nesolva/localci/internal/shard"
	"github.com/nesolva/localci/internal/store"
)

// quiet is a machine with nothing wrong and no Docker.
func quiet(total, available uint64) machine.Sample {
	return machine.Sample{
		Load1:        machine.Known(1.0),
		MemTotal:     machine.Known(total),
		MemAvailable: machine.Known(available),
		Pressure:     machine.Pressure{Level: machine.Known(machine.PressureNormal)},
		Docker:       machine.DockerAbsent,
	}
}

func withVM(s machine.Sample, total, used uint64) machine.Sample {
	s.Docker, s.DockerTotal, s.DockerUsed = machine.DockerOK, machine.Known(total), machine.Known(used)
	return s
}

// autoRig runs the fake suite, which has a stack, with an automatic shard count: six tests on eight CPUs, so only
// memory keeps the count under six.
func autoRig(t *testing.T) *rig {
	t.Helper()
	return newRig(t, strings.Replace(fakeSuite(""), "shards: 2", "shards: auto", 1), manyTests(), 8)
}

// finishes is the end of the run id, which must not be left waiting for the machine.
func (g *rig) finishes(id string) store.Run {
	g.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	run, err := g.r.Wait(ctx, id)
	if err != nil {
		g.t.Fatalf("the run was still waiting after 20 s; the queue says %+v", g.sc.Stats().Queue)
	}
	return run
}

// An automatic count is one the machine can admit as it is now, not as it would be with nothing else on it: on an
// idle localci the rest of the machine is not going to give its memory back.
func TestCountFitsNow(t *testing.T) {
	for _, c := range []struct {
		name string
		vm   uint64 // `capacity.docker_memory`: what detection found, or less when set by hand
		now  machine.Sample
		by   string
	}{
		// 8 GiB free less the 2 GiB reserve: four shards of 1.5 GiB. The ceiling of 22 GiB would plan six.
		{"host memory", 0, quiet(24*gib, 8*gib), shard.LimitMemory},
		// 16 GiB of VM, 8 used by others, 2 kept back: four stacks. The whole VM would plan six.
		{"Docker VM", 16 * gib, withVM(quiet(64*gib, 60*gib), 16*gib, 8*gib), shard.LimitDocker},
		// The same VM with nothing in it: the limit set by hand holds, not the 14 GiB it has free.
		{"Docker limit under the VM", 6 * gib, withVM(quiet(64*gib, 60*gib), 16*gib, 0), shard.LimitDocker},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := autoRig(t)
			g.sc.WithDockerMemory(c.vm)
			clock := frozenClock{}
			g.sc.WithMachine(machine.NewFake(clock, c.now), clock, sched.WithMode(sched.ModeOn))

			run := g.finishes(mustSubmit(t, g, Request{Suite: "e2e", Heads: mainHead()}))
			g.mustPass(run)
			if n, by := g.planned(run.ID); n != 4 || by != c.by {
				t.Fatalf("planned %d shards limited by %q, want 4 by %s", n, by, c.by)
			}
		})
	}
}

// What does not fit now waits for its memory like any request: the one shard of an automatic count with less than one
// free (never none, which would read as "no limit"), and every shard of a fixed count, at the level it has on a free
// machine.
func TestCountThatDoesNotFitNowWaits(t *testing.T) {
	fixed := strings.Replace(fakeSuite(strings.Replace(tenantKeys, "isolation: tenant", "isolation: auto", 1)), "shards: 2", "shards: 6", 1)
	for _, c := range []struct {
		name       string
		vm         uint64
		idle, full machine.Sample
		by         string
		yaml       string // "" for autoRig's suite
		shards     int
	}{
		// 3 GiB free less the reserve is under one shard.
		{"host memory", 0, quiet(24*gib, 8*gib), quiet(24*gib, 3*gib), shard.LimitMemory, "", 1},
		// 15 of 16 GiB used and 2 kept back: nothing is left.
		{"Docker VM", 16 * gib, withVM(quiet(64*gib, 60*gib), 16*gib, 2*gib),
			withVM(quiet(64*gib, 60*gib), 16*gib, 15*gib), shard.LimitDocker, "", 1},
		// 4.5 GiB are free: five tenant shards would fit, and the six isolated ones it has room for otherwise do not.
		{"fixed count", 0, quiet(64*gib, 60*gib), quiet(64*gib, 13*gib/2), shard.LimitTests, fixed, 6},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := autoRig(t)
			if c.yaml != "" {
				g = newRig(t, c.yaml, manyTests(), 8)
			}
			g.sc.WithDockerMemory(c.vm)
			clock := machine.NewFakeClock(time.Unix(1_000_000, 0))
			probe := machine.NewFake(clock, c.idle)
			g.sc.WithMachine(probe, clock, sched.WithMode(sched.ModeOn))
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			// tick passes time and returns once the scheduler has read the machine and looked at the line again.
			tick := func() {
				if err := clock.AwaitTimers(ctx, 1); err != nil {
					t.Error(err)
				}
				clock.Advance(3 * time.Second)
				if err := clock.AwaitTimers(ctx, 1); err != nil {
					t.Error(err)
				}
			}
			// The machine fills up while the run prepares: it was admitted to, and has not counted its shards yet.
			var fill sync.Once
			g.r.d.RepoURL = func(string) string {
				fill.Do(func() {
					probe.Set(func(s *machine.Sample) { *s = c.full })
					tick()
				})
				return g.src
			}

			id := mustSubmit(t, g, Request{Suite: "e2e", Heads: mainHead()})
			waitFor(t, "the shards to wait for memory", func() bool {
				q := g.sc.Stats().Queue
				return len(q) == 1 && q[0].Label == id && q[0].Why == sched.WhyMemory
			})
			if n, by := g.planned(id); n != c.shards || by != c.by {
				t.Fatalf("planned %d shards limited by %q, want %d by %q", n, by, c.shards, c.by)
			}

			probe.Set(func(s *machine.Sample) { *s = c.idle })
			tick()
			g.mustPass(g.finishes(id))
		})
	}
}
