package suite

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nesolva/localci/internal/exec"
	"github.com/nesolva/localci/internal/machine"
	"github.com/nesolva/localci/internal/sched"
	"github.com/nesolva/localci/internal/shard"
	"github.com/nesolva/localci/internal/store"
)

const gib = uint64(1) << 30

// remember stores a finished run of the suite whose biggest shard peaked at cpu CPUs and mem bytes.
func (g *rig) remember(suite string, cpu float64, mem uint64) {
	g.t.Helper()
	ctx := context.Background()
	if err := g.st.PutRun(ctx, store.Run{ID: "old", Suite: suite, Kind: store.KindSuite, State: store.StatePassed, Created: 1}); err != nil {
		g.t.Fatal(err)
	}
	if err := g.st.PutShard(ctx, store.Shard{Run: "old", N: 1, State: store.StatePassed, CostCPU: cpu, CostMem: int64(mem)}); err != nil {
		g.t.Fatal(err)
	}
}

func (g *rig) execOf(suite string) *execution {
	for _, s := range g.r.d.Suites {
		if s.Name == suite {
			return &execution{r: g.r, suite: s, id: "now", bg: context.Background()}
		}
	}
	g.t.Fatalf("no suite %s", suite)
	return nil
}

// A shard that peaked at 1.11 CPUs is admitted as 1.11, not as 2: eight of them fit nine CPUs, and the automatic
// count says so too.
func TestShardCostKeepsFractionsOfACPU(t *testing.T) {
	g := newRig(t, fakeSuite(""), manyTests(), 9)
	g.remember("e2e", 1.11, gib)
	per, err := g.execOf("e2e").shardCost()
	if err != nil {
		t.Fatal(err)
	}
	if per.Milli() != 1110 {
		t.Fatalf("learned cost = %d milli-CPUs, want 1110", per.Milli())
	}
	live := g.execOf("e2e").liveMachine()
	if fit := shard.PlanMachine(live, shard.Ask{Per: per, Tests: 100}); fit.Shards != 8 || fit.LimitedBy != shard.LimitCPU {
		t.Fatalf("count on 9 CPUs = %+v, want 8 limited by cpu", fit)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	grant, err := g.sc.AdmitGrant(ctx, sched.Request{Cost: admission(per, 8, 8)})
	if err != nil {
		t.Fatalf("eight shards of 1.11 CPUs did not fit nine CPUs: %v", err)
	}
	grant.Release()
}

// The cost learned is that of one run, the latest that has a memory figure: the CPUs of a newer run that did not
// measure memory are not carried over to the memory of an older one.
func TestLearnedCostIsOneRunsNotAMixOfRuns(t *testing.T) {
	g := newRig(t, fakeSuite(""), manyTests(), 4)
	ctx := context.Background()
	for _, r := range []struct {
		id  string
		at  int64
		cpu float64
		mem int64
	}{{"newer", 2, 3.5, 0}, {"older", 1, 1.0, int64(gib)}} {
		if err := g.st.PutRun(ctx, store.Run{ID: r.id, Suite: "e2e", Kind: store.KindSuite, State: store.StatePassed, Created: r.at}); err != nil {
			t.Fatal(err)
		}
		if err := g.st.PutShard(ctx, store.Shard{Run: r.id, N: 1, State: store.StatePassed, CostCPU: r.cpu, CostMem: r.mem}); err != nil {
			t.Fatal(err)
		}
	}
	l, ok := g.execOf("e2e").learnedRun()
	if !ok || l.cpu != 1.0 || l.mem != int64(gib) {
		t.Fatalf("learned %v CPUs, %d bytes (ok %v), want the older run's 1 CPU and 1 GiB", l.cpu, l.mem, ok)
	}
}

// A rerun or a memo batch is another invocation of the test command on the same shard, run after the first: what
// the shard costs the next time is its biggest invocation plus the stack, not the sum of them.
func TestCostOfReruns(t *testing.T) {
	e := &shardEnv{}
	e.measureService(exec.Result{PeakRSSKB: 100 << 10, BusyCPU: 30})
	e.measureService(exec.Result{PeakRSSKB: 50 << 10, BusyCPU: 10})
	e.measure(exec.Result{PeakRSSKB: 200 << 10, BusyCPU: 111})
	first, firstCPU := e.cost()
	e.measure(exec.Result{PeakRSSKB: 150 << 10, BusyCPU: 90}) // a rerun
	e.measure(exec.Result{PeakRSSKB: 200 << 10, BusyCPU: 111})
	again, againCPU := e.cost()
	if first.Memory != 350<<20 || firstCPU != 1.51 {
		t.Fatalf("cost = %d bytes, %.2f CPUs; want the services plus the biggest invocation (350 MiB, 1.51)", first.Memory, firstCPU)
	}
	if again.Memory != first.Memory || againCPU != firstCPU {
		t.Fatalf("a rerun changed the cost: %d bytes %.2f CPUs, was %d bytes %.2f", again.Memory, againCPU, first.Memory, firstCPU)
	}
}

// What the automatic count learns from: a run of a few tests, a cancelled one or one that broke does not change what
// the whole suite needs, and neither does one shard that worked more than the others.
func TestTheCountLearnsFromWholeRunsThatPassed(t *testing.T) {
	const passed, failed = store.StatePassed, store.StateFailed
	type past struct {
		run    store.Run // newest first
		shards []float64 // CPUs of shards 1, 2, ...
		serial float64   // CPUs of shard 0, 0 without one
	}
	even := []float64{0.5, 0.5, 0.5, 0.5}
	many := func(n int, p past) (all []past) {
		for range n {
			all = append(all, p)
		}
		return all
	}
	filtered := past{run: store.Run{State: passed, Filter: "--grep pays"}, shards: []float64{2}}
	for _, c := range []struct {
		name string
		past []past
		want int
	}{
		{"one shard a hair above a CPU", []past{{run: store.Run{State: passed}, shards: []float64{1.01, 0.4, 0.41, 0.59}}}, 4},
		{"every shard above a CPU", []past{{run: store.Run{State: passed}, shards: []float64{1.9, 2, 2, 2.1}}}, 2},
		{"a rerun that is all start", []past{{run: store.Run{State: passed}, shards: even, serial: 8}}, 4},
		{"only a serial group", []past{{run: store.Run{State: passed}, serial: 2}}, 2},
		{"a filtered run", []past{filtered, {run: store.Run{State: passed}, shards: even}}, 4},
		{"a day of filtered runs", append(many(60, filtered), past{run: store.Run{State: passed}, shards: []float64{2, 2}}), 2},
		{"only filtered runs", []past{filtered}, 4},
		{"an affected run", []past{{run: store.Run{State: passed, Affected: true}, shards: []float64{2}}, {run: store.Run{State: passed}, shards: even}}, 4},
		{"a cancelled run", []past{{run: store.Run{State: store.StateCancelled}, shards: []float64{2, 2}}, {run: store.Run{State: passed}, shards: even}}, 4},
		{"a run that broke", []past{{run: store.Run{State: failed}, shards: []float64{2, 2}}, {run: store.Run{State: passed}, shards: even}}, 4},
		{"never passed", many(3, past{run: store.Run{State: failed}, shards: []float64{2, 2}}), 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := newRig(t, fakeSuite(""), manyTests(), 4)
			for i, p := range c.past {
				r := p.run
				r.ID, r.Suite, r.Kind, r.Created = fmt.Sprintf("old%d", i), "e2e", store.KindSuite, int64(1000-i)
				if err := g.st.PutRun(t.Context(), r); err != nil {
					t.Fatal(err)
				}
				for n, cpu := range append([]float64{p.serial}, p.shards...) {
					if cpu == 0 {
						continue
					}
					if err := g.st.PutShard(t.Context(), store.Shard{Run: r.ID, N: n, State: passed, CostCPU: cpu, CostMem: 1 << 20}); err != nil {
						t.Fatal(err)
					}
				}
			}
			ex := g.execOf("e2e")
			per, err := ex.shardCost()
			if err != nil {
				t.Fatal(err)
			}
			if per.Memory != 1<<20 {
				t.Errorf("memory of a shard = %d, want what was measured", per.Memory)
			}
			if fit := shard.PlanMachine(ex.liveMachine(), shard.Ask{Per: per, Tests: 100}); fit.Shards != c.want {
				t.Errorf("%d shards on 4 CPUs, want %d (a shard costs %d milli-CPUs)", fit.Shards, c.want, per.Milli())
			}
		})
	}
}

// A lane's last batch can be so short that it is all start: on its own it would count for the whole lane.
func TestEveryCommandOfAShardAddsToOneCPUMeasure(t *testing.T) {
	ex := &execution{r: &Runner{}, id: "r1", logDir: t.TempDir(), dirs: map[string]string{"web": t.TempDir()},
		suite: &Suite{Test: Test{Repo: "web", Run: "true"}}}
	a, b := &shardEnv{ex: ex, n: 1, ports: map[string]int{}}, &shardEnv{ex: ex, n: 2, ports: map[string]int{}}
	busy := func(e *shardEnv, tag string) *exec.Busy {
		is, err := e.buildInvoke([]shard.TestID{"a"}, tag)
		if err != nil {
			t.Fatal(err)
		}
		return is.spec.Busy
	}
	first := busy(a, "")
	if first == nil || busy(a, ".b2") != first {
		t.Error("two commands of a shard are measured apart")
	}
	if busy(b, "") == first {
		t.Error("two shards are measured together")
	}
}

// With the same machine, two runs on fresh data directories plan the same shards, and the plan says what limited it.
func TestFirstRunCountIsTheSameOnTheSameMachine(t *testing.T) {
	yaml := strings.Replace(fakeSuite(""), "shards: 2", "shards: auto", 1)
	var counts [2]int
	for i := range counts {
		g := newRig(t, yaml, manyTests(), 4)
		run := g.run(Request{Suite: "e2e", Heads: mainHead()})
		g.mustPass(run)
		counts[i], _ = g.planned(run.ID)
	}
	if counts[0] != counts[1] || counts[0] != 4 {
		t.Fatalf("first-run counts = %v, want 4 both times (4 CPUs, 6 tests)", counts)
	}
}

// planned is the shard count and the `limited_by` of the run's plan.
func (g *rig) planned(run string) (shards int, limitedBy string) {
	g.t.Helper()
	evs, err := g.st.RunEvents(context.Background(), run)
	if err != nil {
		g.t.Fatal(err)
	}
	for _, e := range evs {
		if e.Kind == "run.planned" {
			var p struct {
				Shards    int    `json:"shards"`
				LimitedBy string `json:"limited_by"`
			}
			json.Unmarshal(e.Data, &p)
			shards, limitedBy = p.Shards, p.LimitedBy
		}
	}
	return shards, limitedBy
}

func TestPlannedSaysWhatLimitedAnAutomaticCountOnly(t *testing.T) {
	auto := newRig(t, strings.Replace(fakeSuite(""), "shards: 2", "shards: auto", 1), manyTests(), 4)
	run := auto.run(Request{Suite: "e2e", Heads: mainHead()})
	if n, by := auto.planned(run.ID); n != 4 || by != shard.LimitCPU {
		t.Errorf("auto: %d shards limited by %q, want 4 by cpu", n, by)
	}
	fixed := newRig(t, fakeSuite(""), manyTests(), 4)
	run = fixed.run(Request{Suite: "e2e", Heads: mainHead()})
	if n, by := fixed.planned(run.ID); n != 2 || by != "" {
		t.Errorf("fixed: %d shards limited by %q, want 2 and no limit named", n, by)
	}
}

func TestCostKey(t *testing.T) {
	parse := func(cost string) error {
		_, err := ParseYAML([]byte(fakeSuite(cost)))
		return err
	}
	for _, c := range []struct{ name, yaml, want string }{
		{"cpus", "    cost: {cpus: lots}\n", "cost.cpus"},
		{"cpus zero", "    cost: {cpus: 0}\n", "cost.cpus"},
		{"memory", "    cost: {memory: heaps}\n", "cost.memory"},
		{"docker_memory", "    cost: {docker_memory: -1}\n", "cost.docker_memory"},
		{"unknown key", "    cost: {cpu: 2}\n", `unknown key "cpu"`},
		{"not a mapping", "    cost: 2\n", "cost:"},
	} {
		if err := parse(c.yaml); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: error %v, want it to name %s", c.name, err, c.want)
		}
	}
	if err := parse("    cost: {cpus: 1.5, memory: 2GiB, docker_memory: 0}\n"); err != nil {
		t.Errorf("a good cost: was refused: %v", err)
	}
}

// Until the suite has history its `cost:` stands in for it; once it has, the history wins, but docker_memory always does.
func TestCostKeyIsUsedUntilThereIsHistory(t *testing.T) {
	g := newRig(t, fakeSuite("    cost: {cpus: 2.5, memory: 3GiB, docker_memory: 4GiB}\n"), manyTests(), 8)
	per, err := g.execOf("e2e").shardCost()
	if err != nil {
		t.Fatal(err)
	}
	if per.Milli() != 2500 || per.Memory != 3*gib || per.DockerMemory() != 4*gib {
		t.Fatalf("declared cost = %d milli-CPUs, %d bytes, %d Docker bytes", per.Milli(), per.Memory, per.DockerMemory())
	}
	g.remember("e2e", 1.11, gib)
	per, _ = g.execOf("e2e").shardCost()
	if per.Milli() != 1110 || per.Memory != gib || per.DockerMemory() != 4*gib {
		t.Fatalf("with history = %d milli-CPUs, %d bytes, %d Docker bytes; want 1110, 1 GiB and the declared 4 GiB", per.Milli(), per.Memory, per.DockerMemory())
	}
}

func TestDockerCost(t *testing.T) {
	per := shard.Cost{CPUs: 1, Memory: 2 * gib}
	for _, c := range []struct {
		name     string
		key      costKey
		hasStack bool
		want     uint64
	}{
		{"a stack, undeclared: one shard's memory per shard", costKey{}, true, 2 * gib},
		{"no stack, undeclared: no Docker, never waits for the VM", costKey{}, false, 0},
		{"declared zero opts out, stack or not", costKey{DockerSet: true}, true, 0},
		{"declared wins over the stack", costKey{DockerSet: true, DockerMemory: gib}, true, gib},
		{"declared asks even without a stack", costKey{DockerSet: true, DockerMemory: gib}, false, gib},
	} {
		got := admission(dockerCost(per, c.key, c.hasStack), 3, 3).Docker
		if got != 3*c.want {
			t.Errorf("%s: three shards ask %d Docker bytes, want %d", c.name, got, 3*c.want)
		}
	}
	// Shards that share one stack pay for it once.
	if got := layoutCost(dockerCost(per, costKey{}, true), shard.LevelTenant, 3, 0).Docker; got != 2*gib {
		t.Errorf("tenant: %d Docker bytes, want one stack's 2 GiB", got)
	}
	// In a shared-db layout the shards on the shared database ask the VM once, the others once each.
	if got := layoutCost(dockerCost(per, costKey{}, true), shard.LevelSharedDB, 2, 2).Docker; got != 6*gib {
		t.Errorf("shared-db with two shards on their own: %d Docker bytes, want 6 GiB", got)
	}
}

// What a queued run says about itself in the queue is its own id, so `queue` and `status` can show why it waits.
func TestQueuedRunsAdmissionCarriesItsRunID(t *testing.T) {
	g := newRig(t, fakeSuite(""), manyTests(), 2)
	hold, err := g.sc.Admit(context.Background(), sched.Cost{CPUs: 2})
	if err != nil {
		t.Fatal(err)
	}
	id := mustSubmit(t, g, Request{Suite: "e2e", Heads: mainHead()})
	waitFor(t, "the run to queue under its id", func() bool {
		for _, w := range g.sc.Stats().Queue {
			if w.Label == id {
				return true
			}
		}
		return false
	})
	hold()
	g.mustPass(g.waitWithin(id, 40*time.Second))
}

type blindProbe struct{}

func (blindProbe) Read(context.Context) (machine.Sample, error) { return machine.Sample{}, nil }

type frozenClock struct{}

func (frozenClock) Now() time.Time                       { return time.Unix(1_000_000, 0) }
func (frozenClock) After(time.Duration) <-chan time.Time { return nil }

// With the machine's memory unknown the scheduler admits one at a time, so an automatic count is one shard.
func TestUnknownMemoryPlansOneShardAtATime(t *testing.T) {
	yaml := strings.Replace(fakeSuite(""), "shards: 2", "shards: auto", 1)
	g := newRig(t, yaml, manyTests(), 8)
	g.sc.WithMachine(blindProbe{}, frozenClock{}, sched.WithMode(sched.ModeOn), sched.WithMemoryUnknown())
	if !g.sc.MemoryUnknown() {
		t.Fatal("the scheduler does not say its memory is unknown")
	}
	run := g.run(Request{Suite: "e2e", Heads: mainHead()})
	g.mustPass(run)
	if n, by := g.planned(run.ID); n != 1 || by != shard.LimitMemory {
		t.Fatalf("planned %d shards limited by %q, want 1 by memory", n, by)
	}
}

// A suite that declares `cost.memory` asks the scheduler for that at every step of its run: the slot it takes while
// its repositories are prepared (one shard's worth) and then its shards. With 1 GiB free of 2, one shard or two of
// 407 MiB fit at once; asking for the 1.5 GiB default while preparing would make the run wait for work that has
// nothing to do with it.
func TestSuiteThatDeclaresItsCostAsksForNoMore(t *testing.T) {
	for _, shards := range []string{"1", "2"} {
		t.Run(shards+" shards", func(t *testing.T) {
			yaml := strings.Replace(fakeSuite("    cost: {memory: 407MiB}\n"), "shards: 2", "shards: "+shards, 1)
			g := newRig(t, yaml, manyTests(), 4)
			g.r.d.Sched = sched.New(4, 2*gib)
			busy, err := g.r.d.Sched.AdmitGrant(context.Background(), sched.Request{Cost: sched.Cost{CPUs: 1, Memory: gib}, Label: "other"})
			if err != nil {
				t.Fatal(err)
			}
			defer busy.Release()

			id := mustSubmit(t, g, Request{Suite: "e2e", Heads: mainHead()})
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			run, err := g.r.Wait(ctx, id)
			if err != nil {
				t.Fatalf("the run was still waiting after 20 s; the queue says %+v", g.r.d.Sched.Stats().Queue)
			}
			g.mustPass(run)
		})
	}
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// With the gate in warn, what the machine would have said about each admission of a run is logged with the run's id:
// that line is the record to calibrate the gate from. A run is admitted twice, to prepare and to run its shards.
func TestWarnedAdmissionsOfARunAreLogged(t *testing.T) {
	g := newRig(t, fakeSuite(""), manyTests(), 8)
	busy := probeFunc(func() machine.Sample {
		s := machine.Sample{Load1: machine.Known(50.0), MemTotal: machine.Known(uint64(16 * gib)), MemAvailable: machine.Known(uint64(11 * gib))}
		return s
	})
	g.sc.WithMachine(busy, frozenClock{}, sched.WithMode(sched.ModeWarn))
	var out lockedBuffer
	g.r.d.Logger = log.New(&out, "", 0)

	run := g.run(Request{Suite: "e2e", Heads: mainHead()})
	g.mustPass(run)
	var lines []string
	for _, l := range strings.Split(out.String(), "\n") {
		if strings.Contains(l, "the machine would have made this wait (") {
			lines = append(lines, l)
		}
	}
	if len(lines) != 2 {
		t.Fatalf("warning lines = %q, want one for each of the two admissions", lines)
	}
	for _, l := range lines {
		if !strings.Contains(l, run.ID) {
			t.Fatalf("line %q does not say which run", l)
		}
	}
}

type probeFunc func() machine.Sample

func (f probeFunc) Read(context.Context) (machine.Sample, error) { return f(), nil }
