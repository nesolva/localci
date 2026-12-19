package suite

import (
	"context"
	"strings"
	"testing"

	"github.com/nesolva/localci/internal/capacity"
	"github.com/nesolva/localci/internal/machine"
	"github.com/nesolva/localci/internal/sched"
	"github.com/nesolva/localci/internal/shard"
	"github.com/nesolva/localci/internal/store"
)

// A run sized to fit the machine is admitted for what it was sized with: it starts beside work that is already
// running. Asking for more than the count planned with would take it for larger than the machine, and it would
// wait to run alone.
func TestAdmissionMatchesPlan(t *testing.T) {
	for _, c := range []struct {
		name   string
		extra  string // suite lines
		writes bool   // every test has a trusted write set of its own
		vm     uint64
		now    machine.Sample
		level  string // "" for a suite that says no level
		shards int
	}{
		// 10 GiB, all free, 8.3 of them to localci. One stack (0.75) and six test processes (0.75 each) fit; six
		// whole shards (9) do not.
		{name: "tenant pays the stack once", extra: tenantKeys, now: quiet(10*gib, 10*gib), level: "tenant", shards: 6},
		// An 8 GiB VM, 6.7 of them to localci: one stack fits beside the database the shards share, six do not.
		{name: "shared-db asks Docker for one stack", extra: "    isolation: auto\n    writes: report\n", writes: true,
			vm: 8 * gib, now: withVM(quiet(64*gib, 60*gib), 8*gib, 0), level: "shared-db", shards: 6},
		// The same VM: every shard has its own stack, so four of them, not the five the whole VM would hold.
		{name: "isolated counts the VM less its reserve", vm: 8 * gib,
			now: withVM(quiet(64*gib, 60*gib), 8*gib, 0), shards: 4},
	} {
		t.Run(c.name, func(t *testing.T) {
			yaml := strings.Replace(fakeSuite(c.extra), "shards: 2", "shards: auto", 1)
			g := newRig(t, yaml, manyTests(), 8)
			if c.writes {
				for _, id := range manyTests() {
					w := store.WriteSet{Suite: "e2e", Test: id, Tables: []string{"t_" + id}, Replace: true}
					if err := g.st.PutWrites(context.Background(), w); err != nil {
						t.Fatal(err)
					}
				}
			}
			g.sc.WithDockerMemory(c.vm)
			clock := frozenClock{}
			g.sc.WithMachine(machine.NewFake(clock, c.now), clock, sched.WithMode(sched.ModeOn))
			other, err := g.sc.AdmitGrant(context.Background(), sched.Request{Cost: sched.Cost{CPUs: 1, Memory: gib / 2}, Label: "other"})
			if err != nil {
				t.Fatal(err)
			}
			defer other.Release()

			run := g.finishes(mustSubmit(t, g, Request{Suite: "e2e", Heads: mainHead()}))
			g.mustPass(run)
			if n, _ := g.planned(run.ID); n != c.shards {
				t.Fatalf("planned %d shards, want %d", n, c.shards)
			}
			if c.level != "" {
				if ev := isolationEvent(t, g, run.ID); ev == nil || ev["level"] != c.level {
					t.Fatalf("run.isolation = %v, want %s", ev, c.level)
				}
			}
		})
	}
}

// Whatever the level, the machine and what a shard costs, what a planned count is admitted for is within the figures
// the count was given, whenever one shard is.
func TestAdmissionMatchesPlanAtEveryLevel(t *testing.T) {
	machines := []capacity.Machine{
		{CPUs: 4, FreeMemory: 4 * gib, DockerMemory: 2 * gib},
		{CPUs: 12, FreeMemory: 13 * gib, DockerMemory: 8 * gib},
		{CPUs: 64, FreeMemory: 7*gib + 1, DockerMemory: 64 * gib},
		{CPUs: 8, FreeMemory: 64 * gib, DockerMemory: 3*gib - 1},
		{CPUs: 8}, // no memory limit
	}
	costs := []shard.Cost{
		{},
		{MilliCPUs: 1110, Memory: 3*gib + 1},
		{CPUs: 2, Memory: gib, Docker: 2 * gib},
		{Memory: 2 * gib, NoDocker: true},
		{Memory: 16 * gib},
		// The stack measured apart: it is paid once on a shared stack, on every shard anywhere else.
		{MilliCPUs: 2600, Memory: gib + 3*gib/10, Split: shard.Split{StackMilli: 2000, StackMemory: gib, LaneMilli: 600}},
		{MilliCPUs: 1000, Memory: 2 * gib, Split: shard.Split{StackMilli: 300, StackMemory: gib, LaneMilli: 100}},
		{MilliCPUs: 6000, Memory: 3 * gib, Split: shard.Split{StackMilli: 5000, StackMemory: 2 * gib, LaneMilli: 1000}},
	}
	under := func(c sched.Cost, m capacity.Machine) bool {
		return c.MilliCPUs <= m.CPUs*1000 && (m.FreeMemory == 0 || c.Memory <= m.FreeMemory) &&
			(m.DockerMemory == 0 || c.Docker <= m.DockerMemory)
	}
	checked := 0
	for _, level := range []string{shard.LevelIsolated, shard.LevelSharedDB, shard.LevelTenant} {
		for _, m := range machines {
			for _, per := range costs {
				if !under(layoutCost(per, level, 1, 0), m) {
					continue // not even one shard fits: it runs alone
				}
				checked++
				n := shard.PlanMachine(m, shard.Ask{Per: per, Tests: 1000, Level: level}).Shards
				if c := layoutCost(per, level, n, 0); !under(c, m) {
					t.Errorf("%s on %+v at %+v: %d shards are admitted for %+v", level, m, per, n, c)
				}
			}
		}
	}
	if checked < 40 {
		t.Fatalf("only %d of the cases have room for one shard", checked)
	}
}
