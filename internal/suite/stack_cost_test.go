package suite

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/nesolva/localci/internal/machine"
	"github.com/nesolva/localci/internal/sched"
	"github.com/nesolva/localci/internal/shard"
	"github.com/nesolva/localci/internal/store"
)

// The history of a suite whose shared stack peaked at 2 CPUs and 1 GiB, and its biggest lane at 0.6 CPU and 0.3 GiB.
const (
	laneMem  = gib * 3 / 10
	bigSuite = 520
)

func (g *rig) rememberStack(suite string, cpu float64, mem uint64, stackCPU float64, stackMem uint64) {
	g.t.Helper()
	g.remember(suite, cpu, mem)
	if err := g.st.SetRunStack(context.Background(), "old", stackCPU, int64(stackMem)); err != nil {
		g.t.Fatal(err)
	}
}

// tenantRun is an execution about to lay out n shards (0: auto) of a big suite on one shared stack.
func (g *rig) tenantRun(n int) *execution {
	ex := g.execOf("e2e")
	ex.iso = &isoRun{}
	ids := make([]shard.TestID, bigSuite)
	for i := range ids {
		ids[i] = shard.TestID(fmt.Sprintf("t%03d", i))
	}
	ex.planTenant(ids, nil, nil, n)
	return ex
}

// The stack is paid once: 12 CPUs less its 2 hold 16 lanes of 0.6, and 16 GiB holds them easily.
func TestStackCostApartPlansAsManyLanesAsFit(t *testing.T) {
	yaml := strings.Replace(fakeSuite(tenantKeys), "shards: 2", "shards: auto", 1)
	g := newRig(t, yaml, manyTests(), 12)
	g.r.d.Sched = sched.New(12, 16*gib)
	g.rememberStack("e2e", 0.6, laneMem, 2, gib)

	ex := g.tenantRun(0)
	if n := len(ex.layout.Shards); n != 16 || ex.limitedBy != shard.LimitCPU {
		t.Fatalf("auto planned %d shards limited by %q, want 16 by cpu", n, ex.limitedBy)
	}
}

// `shards: 16` asks for the stack and sixteen lanes, 11.6 CPUs: it fits a machine of 12 beside 0.4 CPU of other work.
func TestStackCostApartAdmitsSixteenLanesOnTwelveCPUs(t *testing.T) {
	yaml := strings.Replace(fakeSuite(tenantKeys), "shards: 2", "shards: 16", 1)
	g := newRig(t, yaml, manyTests(), 12)
	clock := frozenClock{}
	g.sc.WithMachine(machine.NewFake(clock, quiet(16*gib, 14*gib)), clock, sched.WithMode(sched.ModeOn))
	g.rememberStack("e2e", 0.6, laneMem, 2, gib)

	ex := g.tenantRun(16)
	per, err := ex.shardCost()
	if err != nil {
		t.Fatal(err)
	}
	ask := layoutCost(per, shard.LevelTenant, len(ex.layout.Shards), 0)
	if ask.MilliCPUs != 11600 {
		t.Errorf("16 lanes ask for %d milli-CPUs, want 11600", ask.MilliCPUs)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	run, err := g.sc.AdmitGrant(ctx, sched.Request{Cost: ask, Label: "now"})
	if err != nil {
		t.Fatal(err)
	}
	defer run.Release()
	if run.Note() != "" {
		t.Errorf("the run's note is %q, want none", run.Note())
	}
	beside, err := g.sc.AdmitGrant(ctx, sched.Request{Cost: sched.Cost{MilliCPUs: 400}, Label: "other"})
	if err != nil {
		t.Fatalf("0.4 CPU was not admitted beside the run: %v", err)
	}
	beside.Release()
}

// A shard with a stack of its own pays for the whole of it and is never taken for less than one CPU; a lane on the
// shared stack is never taken for less than a quarter. The serial group's row holds a stack of its own, so it is not
// the lane the next run learns.
func TestStackCostApartFloorsAndTheSerialRow(t *testing.T) {
	g := newRig(t, fakeSuite(tenantKeys), manyTests(), 8)
	g.rememberStack("e2e", 0.1, laneMem, 0.3, gib)
	if err := g.st.PutShard(context.Background(), store.Shard{Run: "old", N: 0, State: store.StatePassed, CostCPU: 3, CostMem: int64(4 * gib)}); err != nil {
		t.Fatal(err)
	}
	per, err := g.execOf("e2e").shardCost()
	if err != nil {
		t.Fatal(err)
	}
	if per.Milli() != 1000 || per.Memory != gib+laneMem {
		t.Errorf("a shard with its own stack = %d milli-CPUs, %d bytes; want 1000 and the stack plus the lane", per.Milli(), per.Memory)
	}
	if got := layoutCost(per, shard.LevelTenant, 4, 0); got.MilliCPUs != 300+4*250 || got.Memory != gib+4*laneMem {
		t.Errorf("four lanes = %+v, want the stack once and four lanes of 0.25 CPU", got)
	}
}

// The stack is written on the run, once, and on no shard's row.
func TestStackCostApartKeepsTheStackOffTheShardRows(t *testing.T) {
	g := newRig(t, fakeSuite(tenantKeys), manyTests(), 4)
	ctx := context.Background()
	if err := g.st.PutRun(ctx, store.Run{ID: "now", Suite: "e2e", Kind: store.KindSuite, State: store.StateRunning}); err != nil {
		t.Fatal(err)
	}
	lane := store.Shard{Run: "now", N: 1, State: store.StatePassed, CostCPU: 0.6, CostMem: int64(laneMem)}
	if err := g.st.PutShard(ctx, lane); err != nil {
		t.Fatal(err)
	}
	ex := g.execOf("e2e")
	ex.iso = &isoRun{nShared: 1, stack: &shardEnv{ex: ex, svcKB: int64(gib >> 10), svcPct: 200}}
	ex.stopTenant()

	run, err := g.st.Run(ctx, "now")
	if err != nil || run.StackCPU != 2 || run.StackMem != int64(gib) {
		t.Fatalf("the run's stack = %v CPUs, %d bytes (%v); want 2 and 1 GiB", run.StackCPU, run.StackMem, err)
	}
	rows, err := g.st.Shards(ctx, "now")
	if err != nil || len(rows) != 1 || rows[0] != lane {
		t.Fatalf("shard rows = %+v (%v), want the lane untouched", rows, err)
	}
}
