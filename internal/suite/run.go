package suite

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nesolva/localci/internal/capacity"
	"github.com/nesolva/localci/internal/exec"
	"github.com/nesolva/localci/internal/memo"
	"github.com/nesolva/localci/internal/sched"
	"github.com/nesolva/localci/internal/shard"
	"github.com/nesolva/localci/internal/store"
)

var (
	errTimeout = errors.New("timed out")
	// errInfra ends a run's context when a service it needs dies: what is left to run proves nothing.
	errInfra = errors.New("infrastructure failure")
)

// noMatchError ends a run whose explicit filter selected no test: with nothing run, "passed" would be a lie.
type noMatchError struct{ filter string }

func (e noMatchError) Error() string { return "no tests matched " + e.filter }

// execution is one run in progress.
type execution struct {
	r      *Runner
	j      *job
	suite  *Suite
	id     string
	ctx    context.Context // ends on cancel or timeout
	bg     context.Context // never ends: records written while stopping
	logDir string
	state  string // per-suite state directory

	hookToken string // what this run's shards send on every hook call

	dirs map[string]string // repo -> workspace
	shas map[string]string // repo -> the commit under test (guarded by mu)

	db  *dbSet
	iso *isoRun // isolation level state, nil for isolated
	wr  writeLearning

	mem memWatch // what the run's sampled processes hold now, told to its grant
	// prep is the slot held while the repositories are prepared: given back before the shards are admitted, so never
	// held against their count (see liveMachine).
	prep *sched.Grant
	// grant is the room the run holds now, which what it starts is inside (see leaseEnv); dbCommand is the database
	// driver that runs commands of the suite, nil for any other. Both change only while nothing of the run is running.
	grant     *sched.Grant
	dbCommand *shard.Command

	mu       sync.Mutex
	attempts map[string]int // test id -> attempts so far in this run
	results  []attempt
	envOf    map[string]*shardEnv
	laneOf   map[string]int // test id -> the shard it first ran on
	layout   shard.Layout
	moved    int
	cost     shard.Cost // what one shard asks of the machine, worked out once (see shardCost)
	costErr  error
	costOnce sync.Once
	// limitedBy is what bounded an automatic shard count, "" for `shards: N` (the `limited_by` of run.planned).
	limitedBy string
	// lim is the mode and the limits on the run's shard count (limits.go).
	lim    limits
	remote map[string]bool // test id -> it runs on a worker now (guarded by mu)
	// localShards is how many of the layout's shards run here: the first ones, the rest go to workers.
	localShards int
	infra       string // why the stack or the tenant flow broke, "" while it did not (see setInfra)
	flaky       int    // tests that failed on the way and passed in the end
	tests       map[string]listed
	rec         *memo.Recorder // learns flow prefixes, nil when memo is off for the run
	plan        *memo.Planner  // hands tests to shards in prefix order, nil for the static layout

	// slots is the run's admitted grant as a pool: one slot per local shard (at least one). A local shard and a
	// shard that fell back from a lost worker each hold one while they run, so a requeue waits for a slot of its own
	// run and never asks the scheduler again.
	slots chan struct{}

	mirrors     map[string]*exec.Mirror
	explainOnly bool
	selected    *selection // the listed and the run tests, once the run got that far

	badLines atomic.Int64   // report lines nobody could read
	badEnds  map[int]string // by shard: how its test command ended badly with no failed test to explain it (mu)

	// The suite's timeout runs only while the run holds capacity: time queued behind other runs is not the
	// suite's, or a busy machine would fail runs that never got to start a test.
	cancel  context.CancelCauseFunc
	tmu     sync.Mutex
	timer   *time.Timer
	left    time.Duration
	started time.Time
}

// resumeTimeout starts (or restarts) the clock for what is left of the suite's timeout.
func (ex *execution) resumeTimeout() {
	d := ex.suite.Timeout
	if d <= 0 {
		return
	}
	ex.tmu.Lock()
	defer ex.tmu.Unlock()
	if ex.timer == nil {
		ex.left = d
		ex.timer = time.AfterFunc(d, func() { ex.cancel(errTimeout) })
	} else {
		ex.timer.Reset(max(ex.left, time.Millisecond))
	}
	ex.started = time.Now()
}

// pauseTimeout stops the clock while the run waits for capacity.
func (ex *execution) pauseTimeout() {
	ex.tmu.Lock()
	defer ex.tmu.Unlock()
	if ex.timer != nil && ex.timer.Stop() {
		ex.left -= time.Since(ex.started)
	}
}

func (ex *execution) stopTimeout() {
	ex.tmu.Lock()
	defer ex.tmu.Unlock()
	if ex.timer != nil {
		ex.timer.Stop()
	}
}

type listed struct {
	File, Title string
	Line        int
}

func (r *Runner) execute(j *job) {
	ex := &execution{r: r, j: j, suite: j.suite, id: j.id, bg: context.Background(),
		attempts: map[string]int{}, envOf: map[string]*shardEnv{}, laneOf: map[string]int{}, dirs: map[string]string{},
		mirrors: map[string]*exec.Mirror{}, shas: map[string]string{}}
	ex.logDir = filepath.Join(r.d.DataDir, "logs", j.id)
	ex.state = filepath.Join(r.d.DataDir, "state", slug(j.suite.Name))
	ex.hookToken = newHookToken()

	r.mu.Lock()
	r.live[j.id] = ex
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.live, j.id)
		r.mu.Unlock()
	}()

	ctx, cancel := context.WithCancelCause(j.ctx)
	defer cancel(nil)
	ex.ctx, ex.cancel = ctx, cancel
	defer ex.stopTimeout()

	if j.req.Explore != nil {
		r.executeExplore(ex)
		return
	}
	err := ex.run()
	// Nothing after this runs under the suite's timeout: a timer that fired now would call a finished run timed out.
	ex.stopTimeout()
	ex.triage() // it classifies the interrupted tests as infrastructure, with the failure as evidence
	state, reason, code := ex.outcome(err)
	if err == nil && ctx.Err() == nil && ex.selected != nil {
		ex.affectedDone(ex.selected.all, ex.selected.ran)
	}
	r.finishRun(j.id, state, reason, code)
}

// outcome turns how run ended into the run's final state, reason and outcome code.
func (ex *execution) outcome(err error) (string, string, string) {
	if c := context.Cause(ex.j.ctx); c != nil && ex.j.ctx.Err() != nil {
		reason := "cancelled"
		var sc stopCause
		if errors.As(c, &sc) {
			reason = string(sc)
		}
		return store.StateCancelled, reason, ""
	}
	if ex.ctx.Err() != nil && errors.Is(context.Cause(ex.ctx), errTimeout) {
		return store.StateFailed, fmt.Sprintf("timed out after %s", ex.suite.Timeout), store.OutcomeTimeout
	}
	if infra := ex.infraReason(); infra != "" {
		return store.StateFailed, "infrastructure: " + infra, ""
	}
	var none noMatchError
	if errors.As(err, &none) {
		return store.StateFailed, trim(none.Error(), 600), store.OutcomeNoTests
	}
	if err != nil {
		return store.StateFailed, trim(err.Error(), 600), ""
	}
	failures, _ := ex.r.d.Store.Failures(ex.bg, ex.id)
	moved := ex.movedCount()
	note := ""
	if moved > 0 {
		note = fmt.Sprintf("%d moved to serial group", moved)
	}
	if n := ex.flakyNote(); n != "" {
		if note != "" {
			note += "; "
		}
		note += n
	}
	if bad := ex.badLines.Load(); bad > 0 {
		if note != "" {
			note += "; "
		}
		note += fmt.Sprintf("%d report lines could not be read", bad)
	}
	ex.mu.Lock()
	total := len(ex.tests)
	ex.mu.Unlock()
	badEnd := ex.badEndReason()
	switch {
	case len(failures) > 0:
		reason := fmt.Sprintf("%d of %d tests failed", len(failures), total)
		if badEnd != "" {
			reason += "; " + badEnd
		}
		if note != "" {
			reason += "; " + note
		}
		return store.StateFailed, reason, ""
	case badEnd != "":
		if note != "" {
			badEnd += "; " + note
		}
		return store.StateFailed, trim(badEnd, 600), ""
	case ex.explainOnly:
		return store.StatePassed, "explain only: no test ran", ""
	case total == 0 && ex.j.req.Affected != nil:
		return store.StatePassed, "no tests affected", ""
	}
	return store.StatePassed, note, ""
}

func trim(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

func (ex *execution) emit(shardN int, kind, test, step string, data any) {
	var raw json.RawMessage
	switch v := data.(type) {
	case nil:
	case json.RawMessage:
		raw = v
	default:
		raw, _ = json.Marshal(v)
	}
	ex.r.d.Log.Append(ex.bg, store.Event{Run: ex.id, Shard: shardN, Kind: kind, Test: test, Step: step, Data: raw})
}

func (ex *execution) setState(state string) {
	ex.r.d.Store.SetRunState(ex.bg, ex.id, state, "")
	ex.emit(0, "run.state", "", "", map[string]string{"state": state})
}

// run is the whole flow: admission, checkout, prepare, template, list, plan, shards, serial group, reruns.
func (ex *execution) run() error {
	s, d := ex.suite, ex.r.d
	if err := os.MkdirAll(ex.logDir, 0o755); err != nil {
		return err
	}

	per, err := ex.shardCost()
	if err != nil {
		return err
	}

	// One slot while the repos are prepared, as big as one shard of this suite (its declared or learned cost, the
	// default only when it has neither); an exclusive suite holds the whole machine for the whole run. The
	// admission carries the run's id, so the queue says why this run waits.
	var release func()
	g, err := d.Sched.AdmitGrant(ex.ctx, sched.Request{Cost: sched.Cost{CPUs: 1, Memory: memoryOf(per)}, Label: ex.id, Exclusive: s.Exclusive,
		CountsDocker: s.Shards == 0 && per.DockerMemory() > 0})
	if err != nil {
		return err
	}
	ex.prep = g
	ex.warned(g)
	ex.hold(g)
	release = ex.mem.track(g)
	defer func() { release() }()
	ex.resumeTimeout()
	ex.setState(store.StatePreparing)

	if err := ex.checkout(); err != nil {
		return fmt.Errorf("checkout: %w", err)
	}
	if err := ex.prepare(); err != nil {
		return err
	}
	if err := ex.setupDB(); err != nil {
		return err
	}
	all, err := ex.listTests()
	if err != nil {
		return err
	}
	if len(all) == 0 && ex.j.req.Tests.empty() {
		return errors.New("the list command listed no tests (is the framework package installed and the test directory right?)")
	}
	tests, err := ex.applyFilter(all)
	if err != nil {
		return err
	}
	// Decided before the affected choice: an affected run may rightly choose nothing, a filter the caller typed may not.
	if f := ex.j.req.Tests; len(tests) == 0 && !f.empty() {
		return noMatchError{f.String()}
	}
	if ex.j.req.Affected != nil {
		if tests, err = ex.selectAffected(all, tests); err != nil {
			return err
		}
	}
	ex.selected = &selection{all: all, ran: tests}
	ex.mu.Lock()
	ex.tests = map[string]listed{}
	for _, t := range tests {
		ex.tests[t.id] = listed{t.file, t.title, t.line}
	}
	ex.mu.Unlock()

	// Plan.
	ids := make([]shard.TestID, len(tests))
	for i, t := range tests {
		ids[i] = shard.TestID(t.id)
	}
	medians, serial, err := ex.history(ids)
	if err != nil {
		return err
	}
	n := s.Shards
	// The shards past the first localN go to workers: every slot they offer when the count is automatic, and with
	// a fixed count all but at least one, which stays here.
	remoteN := ex.remoteSlots()
	ex.workOutLimits(ex.mayMove(remoteN))
	localN := n
	if n == 0 {
		parallel := 0
		for _, id := range ids {
			if !serial[id] {
				parallel++
			}
		}
		fit := shard.PlanMachine(ex.liveMachine(), shard.Ask{Per: per, Tests: parallel, MemoryUnknown: d.Sched.MemoryUnknown()})
		localN, ex.limitedBy = fit.Shards, fit.LimitedBy
		n = localN + remoteN
		if c := ex.capCount(n); c < n { // the limits count the workers' shards too: they go first
			n = c
			localN = min(localN, n)
			remoteN = n - localN
		}
	} else {
		n = ex.capCount(n)
		remoteN = min(remoteN, n-1)
		localN = n - remoteN
	}
	ex.layout = shard.Plan(ids, medians, n, serial)
	if err := ex.applyLevel(ids, medians, serial, n); err != nil {
		return err
	}
	// An isolation level may lay the run out again with its own count (tenant pays the stack once): with no
	// remote slots every shard of the final layout runs here.
	ex.localShards = len(ex.layout.Shards)
	if remoteN > 0 {
		ex.localShards = min(localN, ex.localShards)
	}
	planned := map[string]any{
		"tests": len(ids), "shards": len(ex.layout.Shards), "serial": len(ex.layout.Serial),
		"makespan_ms": ex.layout.Makespan.Milliseconds(), "alone_ms": ex.layout.Alone.Milliseconds(),
	}
	if ex.limitedBy != "" {
		planned["limited_by"] = ex.limitedBy
	}
	lanes, parallel := ex.laneMode(remoteN), 0
	for _, tids := range ex.layout.Shards {
		parallel += len(tids)
	}
	limit := 0
	if lanes == lanesMove {
		limit = ex.laneLimit(per, parallel)
		planned["mode"], planned["max"] = ex.modeName(), limit
	} else if ex.lim.slow {
		planned["mode"] = ModeSlow
	}
	if !ex.wholeShards() {
		planned["pooled"] = ex.localShards
	}
	ex.emit(0, "run.planned", "", "", planned)
	if len(ids) == 0 {
		return nil
	}
	if err := d.Store.PlanTests(ex.bg, ex.plannedTests()); err != nil {
		return err
	}

	// The shards need the machine: give back the preparation slot first so waiting never holds capacity. Where the
	// number of lanes moves this asks for the stack and one lane, in one request, and each further lane for its own.
	var level string
	if !s.Exclusive {
		release()
		count := max(ex.localShards, 1)
		if lanes == lanesMove {
			count = 1
		}
		ex.pauseTimeout()
		// The first nShared of the layout share a database (with tenant, the stack too); the rest are on their own.
		shared := 0
		level = shard.LevelSharedDB
		if ex.iso != nil {
			shared = min(ex.iso.nShared, count)
			if ex.iso.tenant != "" {
				level = shard.LevelTenant
			}
		}
		g, err = d.Sched.AdmitGrant(ex.ctx, sched.Request{Cost: layoutCost(per, level, shared, count-shared), Label: ex.id,
			CountsDocker: lanes == lanesMove && laneRequest(ex.id, level, per).Docker > 0})
		ex.resumeTimeout()
		if err != nil {
			release = func() {}
			return err
		}
		ex.warned(g)
		ex.hold(g)
		release = ex.mem.track(g)
	}
	ex.openSlots()
	ex.setState(store.StateRunning)

	// Parallel part.
	if err := ex.startShared(ex.ctx); err != nil {
		return err
	}
	defer ex.dropShared()
	ex.memoStart(ids)
	plan, letter := ex.lanePlan(medians)
	errs := make([]error, len(ex.layout.Shards))
	shards, unrun := ex.layout.Shards, 0
	switch lanes {
	case lanesMove:
		c := ex.newCrew(plan, parallel)
		c.base, c.extra, c.planned, c.max = g, laneRequest(ex.id, level, per), ex.localShards, limit
		c.open = ex.openLane(c, letter)
		errs = []error{c.run()}
		shards, unrun = nil, max(c.first, 1)
	case lanesSay:
		c := ex.newCrew(plan, parallel)
		c.warn, plan = true, c
	}
	var wg sync.WaitGroup
	for i, tids := range shards {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if i >= ex.localShards {
				errs[i] = ex.runRemoteShard(i+1, tids)
				return
			}
			freeSlot, err := ex.takeSlot()
			if err != nil {
				// Cancelled or timed out while waiting for a slot: the shard still leaves its row.
				ex.putShard(i+1, store.StateFailed, filepath.Join(ex.logDir, fmt.Sprintf("shard-%d.log", i+1)), sched.Cost{}, 0)
				errs[i] = err
				return
			}
			defer freeSlot()
			if plan != nil {
				errs[i] = ex.runLane(i+1, plan, letter)
				return
			}
			errs[i] = ex.runShard(i+1, tids)
		}()
	}
	wg.Wait()
	if plan != nil {
		ex.recordUnrun(unrun)
	}
	ex.closeShared()
	if err := errors.Join(errs...); err != nil {
		return err
	}
	if ex.ctx.Err() != nil {
		return ex.ctx.Err()
	}

	// Serial group and reruns, alone on shard 0.
	if err := ex.runAlone(); err != nil {
		return err
	}
	if ex.ctx.Err() != nil {
		return ex.ctx.Err()
	}
	return ex.finalize()
}

// openSlots sizes the pool to what the run was admitted: one slot per local shard, and one even with none, so a
// requeued shard never waits on an empty pool.
func (ex *execution) openSlots() { ex.slots = make(chan struct{}, max(ex.localShards, 1)) }

// takeSlot waits for one slot of the run's own grant and returns the function that gives it back (once). It ends
// with the run's context, so a cancelled run never waits on a pool nobody will free.
func (ex *execution) takeSlot() (func(), error) {
	select {
	case ex.slots <- struct{}{}:
		var once sync.Once
		return func() { once.Do(func() { <-ex.slots }) }, nil
	case <-ex.ctx.Done():
		return nil, ex.ctx.Err()
	}
}

// selection is what the run listed and what it runs.
type selection struct{ all, ran []listedTest }

type listedTest struct {
	id, file, title string
	line            int
}

// listLog is the file, in the run's log directory, with what its list command printed.
const listLog = "list.log"

// listTests runs the suite's list command in the test repo.
func (ex *execution) listTests() ([]listedTest, error) {
	s := ex.suite
	log := filepath.Join(ex.logDir, listLog)
	res, err := exec.Run(ex.ctx, exec.Spec{Cmd: s.Test.List, Dir: ex.dirs[s.Test.Repo], Env: ex.leaseEnv(), LogPath: log, KillGrace: 5 * time.Second})
	if err != nil {
		return nil, err
	}
	if !res.OK() {
		if ex.ctx.Err() != nil {
			return nil, ex.ctx.Err()
		}
		return nil, fmt.Errorf("listing tests failed (exit %d): %s", res.ExitCode, failureTail(log))
	}
	var out []listedTest
	seen := map[string]bool{}
	for _, line := range readLines(log) {
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var t struct {
			Test  string `json:"test"`
			File  string `json:"file"`
			Title string `json:"title"`
			Line  int    `json:"line"`
		}
		if json.Unmarshal([]byte(line), &t) != nil || t.Test == "" || seen[t.Test] {
			continue
		}
		seen[t.Test] = true
		out = append(out, listedTest{t.Test, t.File, t.Title, t.Line})
	}
	return out, nil
}

func compileGrep(expr string) (*regexp.Regexp, error) {
	re, err := regexp.Compile(expr)
	if err != nil {
		return nil, fmt.Errorf("grep: %w", err)
	}
	return re, nil
}

// applyFilter keeps the listed tests the request asks for.
func (ex *execution) applyFilter(all []listedTest) ([]listedTest, error) {
	f := ex.j.req.Tests
	if f.empty() {
		return all, nil
	}
	var re *regexp.Regexp
	if f.Grep != "" {
		var err error
		if re, err = compileGrep(f.Grep); err != nil {
			return nil, err
		}
	}
	var failed map[string]bool
	if f.FailedOf != "" {
		fails, err := ex.r.d.Store.Failures(ex.bg, f.FailedOf)
		if err != nil {
			return nil, err
		}
		failed = map[string]bool{}
		for _, t := range fails {
			failed[t.ID] = true
		}
	}
	var files fileFilter
	if len(f.Files) > 0 {
		files = ex.newFileFilter(f.Files, all)
	}
	var out []listedTest
	for _, t := range all {
		switch {
		case len(f.IDs) > 0 && !slices.Contains(f.IDs, t.id):
		case re != nil && !re.MatchString(t.file+" "+t.title):
		case len(f.Files) > 0 && !files.matches(t.file):
		case failed != nil && !failed[t.id]:
		default:
			out = append(out, t)
		}
	}
	return out, nil
}

// history loads what earlier runs taught: durations and the serial group.
func (ex *execution) history(ids []shard.TestID) (map[shard.TestID]time.Duration, map[shard.TestID]bool, error) {
	ms, err := ex.r.d.Store.MedianDurations(ex.bg, idStrings(ids))
	if err != nil {
		return nil, nil, err
	}
	medians := map[shard.TestID]time.Duration{}
	for id, v := range ms {
		medians[shard.TestID(id)] = time.Duration(v) * time.Millisecond
	}
	entries, err := ex.r.d.Store.Serial(ex.bg, ex.suite.Name)
	if err != nil {
		return nil, nil, err
	}
	serial := map[shard.TestID]bool{}
	for _, e := range entries {
		serial[shard.TestID(e.Test)] = true
	}
	return medians, serial, nil
}

// liveMachine is the machine a shard count is sized to: its CPUs, and the memory and the Docker VM memory that the
// scheduler could give this run now (see sched.Scheduler.Room), never over `capacity.docker_memory`; where it has no
// figure, those of wholeMachine. Nothing is read here, so it costs no process.
func (ex *execution) liveMachine() capacity.Machine {
	m := ex.wholeMachine()
	memory, docker := ex.r.d.Sched.Room(ex.prep)
	// To the count a 0 means no limit: with nothing free it gets one byte, and plans the one shard that waits.
	if v, ok := memory.Get(); ok {
		m.FreeMemory = max(v, 1)
	}
	if v, ok := docker.Get(); ok {
		if m.DockerMemory > 0 {
			v = min(v, m.DockerMemory)
		}
		m.DockerMemory = max(v, 1)
	}
	return m
}

// wholeMachine is what the scheduler hands out in all and the whole Docker VM, whatever is free now.
func (ex *execution) wholeMachine() capacity.Machine {
	c := ex.r.d.Sched.Capacity()
	return capacity.Machine{CPUs: c.CPUs, FreeMemory: c.Memory, DockerMemory: ex.r.d.Sched.DockerMemory()}
}

// shardCost is what one shard of this suite asks of the machine: what learnedRun says, else the suite's `cost:`,
// else the default; the Docker memory follows the suite's stack and its `cost.docker_memory` (see dockerCost). It is
// worked out once per run, so every count and every admission of the run agree.
func (ex *execution) shardCost() (shard.Cost, error) {
	ex.costOnce.Do(func() { ex.cost, ex.costErr = ex.workOutShardCost() })
	return ex.cost, ex.costErr
}

func (ex *execution) workOutShardCost() (shard.Cost, error) {
	key, err := readCostKey(ex.suite)
	if err != nil {
		return shard.Cost{}, fmt.Errorf("suite %s: %w", ex.suite.Name, err)
	}
	per := shard.DefaultCost
	if key.CPUs > 0 {
		per.CPUs, per.MilliCPUs = 0, int(math.Round(key.CPUs*1000))
	}
	if key.Memory > 0 {
		per.Memory = key.Memory
	}
	if l, ok := ex.learnedRun(); ok {
		// Learned costs are as measured: 1.11 CPUs is 1.11, not 2. A shard with its own stack is never taken for less
		// than one CPU; where the stack was measured apart, such a shard is the stack and a lane.
		milli, mem := int(math.Round(l.cpu*1000)), uint64(l.mem)
		if l.cpu == 0 {
			milli = per.Milli()
		}
		if l.stackMem > 0 {
			stack := int(math.Round(l.stackCPU * 1000))
			per.Split = shard.Split{StackMilli: stack, StackMemory: uint64(l.stackMem), LaneMilli: milli}
			milli, mem = milli+stack, mem+uint64(l.stackMem)
		}
		per.CPUs, per.MilliCPUs, per.Memory = 0, max(milli, 1000), mem
	}
	return dockerCost(per, key, len(ex.suite.Stack) > 0), nil
}

// learned is what one run measured: the CPUs of its average shard (0 when the run cannot tell), the memory of its
// largest and, when its shards shared a stack, that stack apart.
type learned struct {
	cpu, stackCPU float64
	mem, stackMem int64
}

// learnedRuns is how many whole runs of a suite are looked at for one that passed.
const learnedRuns = 20

// learnedRun is what the suite's last whole run that passed measured. Without one, the last whole run that failed
// says it, for it may have broken early; and without that, the last run of any kind says the memory only: a few
// tests, or a run that was cancelled, are mostly the start of a runtime and a browser, and their CPU is not the
// suite's.
func (ex *execution) learnedRun() (learned, bool) {
	runs, err := ex.r.d.Store.Runs(ex.bg, 0)
	if err != nil {
		return learned{}, false
	}
	var failed, part *learned
	whole, parts := 0, 0
	for _, run := range runs {
		if run.Suite != ex.suite.Name || run.Kind != store.KindSuite || run.ID == ex.id {
			continue
		}
		passed := run.State == store.StatePassed
		if run.Filter != "" || run.Affected || !passed && run.State != store.StateFailed {
			if parts++; part == nil && parts <= learnedRuns {
				if l, ok := ex.costOf(run); ok {
					l.cpu = 0
					part = &l
				}
			}
			continue
		}
		if whole++; whole > learnedRuns {
			break
		}
		if !passed && failed != nil {
			continue
		}
		l, ok := ex.costOf(run)
		if ok && passed {
			return l, true
		}
		if ok {
			failed = &l
		}
	}
	if l := cmp.Or(failed, part); l != nil {
		return *l, true
	}
	return learned{}, false
}

// costOf is what one run measured, false when it has no memory figure. CPU is the mean of the shards, for they share
// the machine's CPUs and what matters is what they take together; memory is the largest shard's, for one that does
// not fit is killed. Shard 0 (the serial group and the reruns) is short and is left out of the CPU when there are
// others; in a run with a shared stack it is left out of both, for it starts a stack of its own.
func (ex *execution) costOf(run store.Run) (learned, bool) {
	shards, err := ex.r.d.Store.Shards(ex.bg, run.ID)
	if err != nil {
		return learned{}, false
	}
	l := learned{stackCPU: run.StackCPU, stackMem: run.StackMem}
	var sum, serial float64
	n := 0
	for _, sh := range shards {
		if sh.N == 0 {
			if run.StackMem > 0 {
				continue
			}
			serial = sh.CostCPU
		} else if sh.CostCPU > 0 {
			sum += sh.CostCPU
			n++
		}
		l.mem = max(l.mem, sh.CostMem)
	}
	if l.cpu = serial; n > 0 {
		l.cpu = sum / float64(n)
	}
	return l, l.mem > 0
}

func (ex *execution) putShard(n int, state string, log string, cost sched.Cost, cpu float64) {
	sh := store.Shard{Run: ex.id, N: n, State: state, LogPath: log, CostCPU: cpu, CostMem: int64(cost.Memory)}
	ex.r.d.Store.PutShard(ex.bg, sh)
	ex.emit(n, "shard.state", "", "", map[string]string{"state": state})
}

func slug(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteString("__")
		}
	}
	if b.Len() == 0 {
		return "_"
	}
	return b.String()
}

func readLines(path string) []string {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	return strings.Split(strings.TrimRight(string(b), "\n"), "\n")
}

// plannedTests is the layout as rows of the store: every test queued on the shard that is to run it, 0 for the serial
// group.
func (ex *execution) plannedTests() []store.Test {
	var out []store.Test
	add := func(n int, ids []shard.TestID) {
		for _, id := range ids {
			t := ex.tests[string(id)]
			out = append(out, store.Test{Run: ex.id, Shard: n, ID: string(id), File: t.File, Title: t.Title, Line: t.Line})
		}
	}
	for i, ids := range ex.layout.Shards {
		add(i+1, ids)
	}
	add(0, ex.layout.Serial)
	return out
}

var (
	errorLine  = regexp.MustCompile(`(?i)\berror\b|\bfatal\b|cannot find|not found|no such file`)
	stackFrame = regexp.MustCompile(`^\s*at .+[:)]`)
)

// failureTail is what a failed command said, for a reason of a few lines: from the first error in the end of its log,
// without stack frames, which would push the error itself out, and its last lines, for the first one may have been
// harmless. With no error in sight it is the last lines.
func failureTail(path string) string {
	var lines []string
	for _, l := range tail(path, 60) {
		if strings.TrimSpace(l) != "" && !stackFrame.MatchString(l) {
			lines = append(lines, l)
		}
	}
	const most, last = 8, 3
	end := max(len(lines)-most, 0)
	if i := slices.IndexFunc(lines, errorLine.MatchString); i >= 0 && i < end {
		lines = slices.Concat(lines[i:i+most-last], []string{"…"}, lines[len(lines)-last:])
	} else {
		lines = lines[max(i, end):]
	}
	return strings.Join(lines, "\n")
}

func tail(path string, n int) []string {
	l := readLines(path)
	if len(l) > n {
		l = l[len(l)-n:]
	}
	return l
}

// warned logs what the scheduler said the machine would have made this run wait for (the gate is in warn), with the
// run's id. Nothing when it said nothing.
func (ex *execution) warned(g *sched.Grant) {
	if w := g.Warning(); w != "" && ex.r.d.Logger != nil {
		ex.r.d.Logger.Printf("run %s: %s", ex.id, w)
	}
}
