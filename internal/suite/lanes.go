package suite

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/nesolva/localci/internal/machine"
	"github.com/nesolva/localci/internal/memo"
	"github.com/nesolva/localci/internal/report"
	"github.com/nesolva/localci/internal/sched"
	"github.com/nesolva/localci/internal/shard"
	"github.com/nesolva/localci/internal/store"
)

// A lane is one shard number with its environment: its stack or the run's shared one, its tenant and its database. It
// runs the suite's test command once for each batch a planner hands it, so the work is split as lanes get free and not
// only once, when the run is planned. Memo's planner hands tests out in prefix order; batchPlanner is the plain one,
// for the tenant level and for the isolated level when memo has no plan. Under shared-db a shard is chosen by the
// tables its tests write, and a shard of a worker is sent whole: neither takes batches.

const (
	// batchLength is about how much test time, by the medians, one batch holds.
	batchLength = time.Minute
	// unknownTest stands for every test while no duration is known, as in shard.Plan.
	unknownTest = 10 * time.Second
)

// planner hands a run's tests to its lanes, each test once.
type planner interface {
	// Next waits for the lane's next batch; Done says there is none left for it.
	Next(ctx context.Context, lane int) (memo.Work, error)
	// Release ends the batch the lane has.
	Release(lane int)
}

// batchPlanner hands out tests longest first, in batches of about one batchLength.
type batchPlanner struct {
	mu    sync.Mutex
	queue []shard.TestID // not handed out yet
	took  map[shard.TestID]time.Duration
	size  time.Duration // what one batch holds
}

func newBatchPlanner(tests []shard.TestID, medians map[shard.TestID]time.Duration, lanes int) *batchPlanner {
	var known []time.Duration
	for _, id := range tests {
		if d := medians[id]; d > 0 {
			known = append(known, d)
		}
	}
	fill := unknownTest
	if len(known) > 0 {
		slices.Sort(known)
		fill = (known[(len(known)-1)/2] + known[len(known)/2]) / 2
	}
	p := &batchPlanner{queue: slices.Clone(tests), took: map[shard.TestID]time.Duration{}}
	var all time.Duration
	for _, id := range tests {
		d := medians[id]
		if d <= 0 {
			d = fill
		}
		p.took[id] = d
		all += d
	}
	slices.SortFunc(p.queue, func(a, b shard.TestID) int {
		return cmp.Or(cmp.Compare(p.took[b], p.took[a]), cmp.Compare(a, b))
	})
	// A suite shorter than a batch per lane is shared between the lanes: the first to ask would take it all.
	n := time.Duration(max(lanes, 1))
	p.size = min(batchLength, (all+n-1)/n)
	return p
}

// Next never waits. A test goes into the batch while at least half of it fits, so a batch is about p.size, and every
// batch holds at least one test.
func (p *batchPlanner) Next(ctx context.Context, _ int) (memo.Work, error) {
	if err := ctx.Err(); err != nil {
		return memo.Work{Done: true}, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	var n int
	var sum time.Duration
	for n < len(p.queue) && (n == 0 || sum+p.took[p.queue[n]]/2 <= p.size) {
		sum += p.took[p.queue[n]]
		n++
	}
	if n == 0 {
		return memo.Work{Done: true}, nil
	}
	batch := idStrings(p.queue[:n])
	p.queue = p.queue[n:]
	return memo.Work{Tests: batch}, nil
}

// Release does nothing: what was handed out is never handed out again, so the tests of a batch whose command crashed
// stay interrupted, as a crashed shard's do.
func (p *batchPlanner) Release(int) {}

// lanePlan says who hands the local lanes their batches, and the letter their files carry: memo's planner when it
// made a plan, else the plain one. nil keeps the shards of the layout as they are (the shared-db level).
func (ex *execution) lanePlan(medians map[shard.TestID]time.Duration) (planner, string) {
	if _, p := ex.memoState(); p != nil {
		return p, "m"
	}
	if ex.wholeShards() {
		return nil, ""
	}
	var ids []shard.TestID
	for _, tids := range ex.layout.Shards[:ex.localShards] {
		ids = append(ids, tids...)
	}
	return newBatchPlanner(ids, medians, ex.localShards), "b"
}

// wholeShards says whether a shard's tests were chosen together by what they write, so that they run in one command.
func (ex *execution) wholeShards() bool {
	iso := ex.iso
	return iso != nil && iso.tenant == "" &&
		(iso.nShared > 0 || ex.suite.Isolation == shard.LevelSharedDB && (iso.pg != nil || iso.report))
}

// runLane runs lane n from start to teardown: one environment, and one test command per batch until there is none
// left or a batch breaks. The files of the batches after the first are tagged with letter and their number.
func (ex *execution) runLane(n int, plan planner, letter string) error {
	log := ex.laneLog(n)
	ex.putShard(n, store.StateRunning, log, sched.Cost{}, 0)
	e, err := ex.openEnv(ex.ctx, n, nil)
	if err != nil {
		plan.Release(n)
		ex.putShard(n, store.StateFailed, log, sched.Cost{}, 0)
		return fmt.Errorf("shard %d: %w", n, err)
	}
	return ex.runBatches(e, n, plan, letter)
}

func (ex *execution) laneLog(n int) string {
	return filepath.Join(ex.logDir, fmt.Sprintf("shard-%d.log", n))
}

// runBatches runs on lane n's environment one test command per batch, and closes the environment.
func (ex *execution) runBatches(e *shardEnv, n int, plan planner, letter string) error {
	log := ex.laneLog(n)
	defer e.close()
	var runErr error
	broke := "" // the log of the first batch that went wrong: the lane's row shows it
	cut := false
	for k := 1; runErr == nil; k++ {
		w, err := plan.Next(ex.ctx, n)
		if err != nil {
			cut = true // the run is stopping
			break
		}
		if w.Done {
			break
		}
		ex.mu.Lock()
		for _, id := range w.Tests {
			ex.envOf[id] = e
		}
		ex.mu.Unlock()
		tag := ""
		if k > 1 {
			tag = fmt.Sprintf(".%s%d", letter, k)
		}
		inv, err := e.invoke(ex.ctx, testIDs(w.Tests), modeParallel, tag)
		switch {
		case err != nil:
			runErr = err
		case inv.crashed:
			runErr = errors.New(crashReason(n, inv.res))
		}
		if broke == "" && (runErr != nil || ex.laneFailed(n)) {
			broke = filepath.Join(ex.logDir, fmt.Sprintf("shard-%d%s.log", n, tag))
		}
	}
	plan.Release(n)
	e.close()
	cost, cpu := e.cost()
	state := store.StatePassed
	if runErr != nil || cut || ex.laneFailed(n) {
		state = store.StateFailed
	}
	ex.putShard(n, state, cmp.Or(broke, log), cost, cpu)
	return runErr
}

// recordUnrun records as interrupted the tests of the local lanes that no test command was given. A lane that ends
// early leaves what it never took to the others; with none left those are still tests of the run that did not pass, as
// a crashed shard's are, and a rerun of what failed finds them. Their rows name the shard the layout gave them, or lane
// where the number of lanes moved and that shard may never have opened; 0 keeps the layout's.
func (ex *execution) recordUnrun(lane int) {
	failure, _ := json.Marshal(map[string]any{"step": "", "message": "the run ended before a shard ran this test"})
	for i, tids := range ex.layout.Shards[:ex.localShards] {
		for _, tid := range tids {
			id := string(tid)
			ex.mu.Lock()
			_, ran := ex.attempts[id]
			t := ex.tests[id]
			ex.mu.Unlock()
			if ran {
				continue
			}
			row := store.Test{Run: ex.id, Shard: cmp.Or(lane, i+1), ID: id, File: t.File, Title: t.Title, Line: t.Line,
				Status: "interrupted", Failure: failure, Retry: ex.nextAttempt(id)}
			ex.mu.Lock()
			ex.results = append(ex.results, attempt{id: id, lane: row.Shard, mode: modeParallel, start: time.Now(), end: time.Now(), row: row})
			ex.mu.Unlock()
			ex.r.d.Store.PutTest(ex.bg, row)
		}
	}
}

// Where lanes take batches, the shard count is automatic and no shard is on a worker, the number of lanes follows the
// machine: the run adds one while it allows and gives one back at the end of a batch while it does not. The promises
// are P1 to P8 of specs/Lanes.tla.

type laneMode int

const (
	lanesFixed laneMode = iota // the planned lanes, start to end
	lanesMove                  // lanes are added and taken back
	lanesSay                   // warn: the planned lanes, and the log says what would have been done
)

// laneMode is what this run does with the number of its lanes. remoteN is how many of its shards are on workers.
func (ex *execution) laneMode(remoteN int) laneMode {
	if ex.suite.Shards != 0 || ex.suite.Exclusive || remoteN > 0 || ex.wholeShards() ||
		!slices.ContainsFunc(ex.layout.Shards, func(ids []shard.TestID) bool { return len(ids) > 0 }) {
		return lanesFixed
	}
	switch st := ex.r.d.Sched.Stats(); {
	case st.Gating:
		return lanesMove
	case st.Gate.State != sched.GateOff:
		return lanesSay
	}
	return lanesFixed
}

// laneLimit is the most lanes a run whose number moves may have: what the whole machine takes of its parallel tests,
// and never fewer than were planned.
func (ex *execution) laneLimit(per shard.Cost, parallel int) int {
	ask := shard.Ask{Per: per, Tests: parallel, MemoryUnknown: ex.r.d.Sched.MemoryUnknown()}
	if ex.iso != nil && ex.iso.tenant != "" {
		ask.Level = shard.LevelTenant
	}
	n := shard.PlanMachine(ex.wholeMachine(), ask).Shards
	if ex.lim.limit > 0 {
		n = min(n, ex.lim.limit)
	}
	return max(ex.localShards, n)
}

// modeName is the run's mode, as run.planned says it.
func (ex *execution) modeName() string {
	if ex.lim.slow {
		return ModeSlow
	}
	return ModeFast
}

// laneRequest is what a lane above the first asks of the scheduler: a lane at level, without what the run pays once.
func laneRequest(run, level string, per shard.Cost) sched.Request {
	if level != shard.LevelTenant { // any other lane that may be added has a stack and a database of its own
		level = shard.LevelIsolated
	}
	each := shard.DemandOf(level, per).Each
	cost := sched.Cost{CPUs: (each.MilliCPUs + 999) / 1000, MilliCPUs: each.MilliCPUs, Memory: each.Memory, Docker: each.Docker}
	return sched.Request{Cost: cost, Label: run, CountsDocker: each.Docker > 0}
}

// laneOpener starts lane n's environment. run takes batches until there is none left for the lane, closes the
// environment and says what went wrong; drop closes it without running anything. Cancelling ctx while it opens leaves
// nothing behind.
type laneOpener func(ctx context.Context, n int) (run func() error, drop func(), err error)

// openLane is the laneOpener of a run's own lanes, which take their batches from plan.
func (ex *execution) openLane(plan planner, letter string) laneOpener {
	return func(ctx context.Context, n int) (func() error, func(), error) {
		ex.putShard(n, store.StateRunning, ex.laneLog(n), sched.Cost{}, 0)
		e, err := ex.buildLaneEnv(ctx, n, &ex.mem)
		if err != nil {
			return nil, nil, err
		}
		return func() error { return ex.runBatches(e, n, plan, letter) }, e.close, nil
	}
}

type lanePhase int

const (
	laneOpening lanePhase = iota
	laneOpen
	laneClosing // it takes no more batches
)

type crewLane struct {
	phase lanePhase
	try   int             // of the raiser, when it was added
	ctx   context.Context // bounds the lane's services
	// cancel stops the lane while it opens. Once it has opened it is called only after its environment is closed:
	// the services end with ctx.
	cancel context.CancelFunc
}

// crew is the lanes of a run whose number moves, and the planner they take their batches from. In warn it is only that
// planner: it watches the batches end and says what it would have done.
//
// The run holds one grant, the base, for its stack and one lane, until it ends; each lane above the first adds an extra
// one, and a lane that closes gives back one while there is one. A single raiser adds lanes, one try per reopen window
// after the planned ones. When a lane does not open the next tries are further and further apart: each one starts a stack,
// and what broke it seldom goes away in seconds.
type crew struct {
	planner
	ex    *execution
	total int // the tests the planner holds
	warn  bool

	// Set before run, not for warn.
	base    *sched.Grant
	extra   sched.Request // what a lane above the first asks for
	planned int
	max     int
	open    laneOpener

	mu       sync.Mutex
	lanes    map[int]*crewLane // a number is never used twice
	next     int               // of the next lane
	first    int               // the lowest number that opened, 0 while none has
	extras   []*sched.Grant
	handed   int  // tests handed out
	stopping bool // no lane is added any more
	said     int  // the count the last lanes.changed named
	try      int  // how many times lanes were added
	failed   int  // the last of those with a lane that did not open
	fails    int  // tries in a row that ended so
	rest     int  // windows the raiser still sits out because of them
	warned   bool
	errs     []error

	stop   chan struct{} // closed with stopping
	raised chan struct{} // closed when the raiser has ended
	wg     sync.WaitGroup
}

// maxRest is the most reopen windows the raiser sits out: four minutes.
const maxRest = 15

func (ex *execution) newCrew(plan planner, total int) *crew {
	return &crew{planner: plan, ex: ex, total: total, lanes: map[int]*crewLane{}, next: 1, said: -1, try: 1,
		stop: make(chan struct{}), raised: make(chan struct{})}
}

// run opens the planned lanes, as many as are granted, and returns when every lane has closed and the raiser has
// stopped: then the run holds the base and nothing else.
func (c *crew) run() error {
	// Held for all of the first lanes: none can fail or retire before the others count as opening.
	c.mu.Lock()
	c.add(nil)
	stale := c.fill(c.planned)
	c.note("")
	c.mu.Unlock()
	go c.raise(stale)
	c.wg.Wait()
	c.mu.Lock()
	c.halt()
	c.mu.Unlock()
	<-c.raised
	return errors.Join(c.errs...)
}

// raise makes one try per reopen window, whether or not a batch ended. unread says that the first lanes were cut short
// by an old reading: they are tried again soon.
func (c *crew) raise(unread bool) {
	defer close(c.raised)
	window := sched.DefaultThresholds().Reopen
	first, wait := unread, window
	for {
		if unread {
			wait = time.Second
		}
		timer, stop := machine.NewTimer(c.ex.r.d.clock, wait)
		select {
		case <-c.stop:
			stop()
			return
		case <-c.ex.ctx.Done():
			stop()
			return
		case <-timer:
			stop()
		}
		wait = window
		c.mu.Lock()
		if c.rest > 0 {
			c.rest--
			unread = false
			c.mu.Unlock()
			continue
		}
		c.try++
		upTo := len(c.lanes) + 1
		if first {
			upTo = c.planned
		}
		unread = c.fill(upTo)
		first = first && unread
		c.note("")
		c.mu.Unlock()
	}
}

// fill adds lanes while tests are left, up to upTo and the limit, each with a grant of its own from a try that never
// waits. It reports a try refused because the machine's reading was old. The caller holds mu.
func (c *crew) fill(upTo int) (stale bool) {
	for len(c.lanes) < min(upTo, c.max) && !c.stopping && c.handed < c.total && c.ex.ctx.Err() == nil {
		g, stale := c.ex.r.d.Sched.Try(c.extra)
		if g == nil {
			return stale
		}
		c.add(g)
	}
	return false
}

// add starts the next lane; extra is its grant, nil for the one the base covers. The caller holds mu.
func (c *crew) add(extra *sched.Grant) {
	n := c.next
	c.next++
	ctx, cancel := context.WithCancel(c.ex.ctx)
	l := &crewLane{try: c.try, ctx: ctx, cancel: cancel}
	c.lanes[n] = l
	if extra != nil {
		c.extras = append(c.extras, extra)
		c.observe()
	}
	c.wg.Add(1)
	go c.lane(n, l)
}

// observe makes the grants the run holds now the ones that hear what it uses. The caller holds mu.
func (c *crew) observe() {
	c.ex.mem.hold(append(sched.Grants{c.base}, c.extras...))
}

// lane is one lane from start to teardown.
func (c *crew) lane(n int, l *crewLane) {
	defer c.wg.Done()
	defer l.cancel()
	run, drop, err := c.open(l.ctx, n)
	if err == nil {
		c.mu.Lock()
		// An environment borrowed from the shared stack does not look at ctx.
		if err = l.ctx.Err(); err == nil {
			l.phase = laneOpen
			c.fails, c.rest = 0, 0
			if c.first == 0 || n < c.first {
				c.first = n
			}
		}
		c.mu.Unlock()
		if err != nil {
			drop()
		}
	}
	if err != nil {
		c.notOpened(n, l, err)
		return
	}
	err = run()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gone(n)
	if err != nil {
		c.errs = append(c.errs, err)
	}
	c.settle()
}

// notOpened ends a lane that never opened: it fails the run only when tests are left and no other lane is open or
// opening to take them.
func (c *crew) notOpened(n int, l *crewLane, err error) {
	ex := c.ex
	c.Release(n)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gone(n)
	left := c.handed < c.total && ex.ctx.Err() == nil
	state := store.StateFailed
	if c.handed >= c.total && ex.ctx.Err() == nil {
		state = store.StatePassed // stopped: there was nothing left for it
	}
	switch {
	case left && !c.anyLive() && !c.stopping:
		var broken *stackError
		if errors.As(err, &broken) {
			ex.setInfra(broken.reason)
		}
		c.errs = append(c.errs, fmt.Errorf("shard %d: %w", n, err))
	case left:
		why := trim(report.Scrub(err.Error()), 300)
		c.say("lane %d did not open: %s", n, why)
		if l.try != c.failed { // the lanes of one try fail together
			c.failed = l.try
			c.rest = min(1<<c.fails, maxRest+1) - 1
			c.fails = min(c.fails+1, 10)
		}
		appendLine(ex.laneLog(n), "localci: the lane did not open: "+why)
	}
	ex.putShard(n, state, ex.laneLog(n), sched.Cost{}, 0)
	c.settle()
}

// gone drops a lane whose environment is closed and gives back one extra grant, if there is one: the base covers the
// last lane, whichever it is. The caller holds mu.
func (c *crew) gone(n int) {
	delete(c.lanes, n)
	if last := len(c.extras) - 1; last >= 0 {
		g := c.extras[last]
		c.extras = c.extras[:last]
		c.observe()
		g.Release()
	}
}

// settle follows a lane that left: with none open or opening no other is added. The caller holds mu.
func (c *crew) settle() {
	if !c.anyLive() {
		c.halt()
	}
	c.note("")
}

func (c *crew) anyLive() bool {
	for _, l := range c.lanes {
		if l.phase != laneClosing {
			return true
		}
	}
	return false
}

// halt ends the adding of lanes, and stops the ones still opening. The caller holds mu.
func (c *crew) halt() {
	if c.stopping {
		return
	}
	c.stopping = true
	close(c.stop)
	for _, l := range c.lanes {
		if l.phase == laneOpening && l.cancel != nil {
			l.cancel()
		}
	}
}

// note says how many lanes are open or opening, when that changed. why is what made the run lower them. The caller
// holds mu.
func (c *crew) note(why string) {
	if c.warn {
		return
	}
	n := 0
	for _, l := range c.lanes {
		if l.phase != laneClosing {
			n++
		}
	}
	if n != c.said {
		c.said = n
		c.ex.emit(0, "lanes.changed", "", "", map[string]any{"lanes": n, "max": c.max, "why": why})
	}
}

// Next gives lane n its next batch, or none when the lane is to retire.
func (c *crew) Next(ctx context.Context, n int) (memo.Work, error) {
	if c.brake(n) {
		// The lane retires without another Next: a memoized lane may be waiting for what its last batch built.
		c.planner.Release(n)
		return memo.Work{Done: true}, nil
	}
	w, err := c.planner.Next(ctx, n)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.warn && c.lanes[n] == nil {
		c.lanes[n] = &crewLane{phase: laneOpen}
	}
	c.handed += len(w.Tests)
	if w.Done && err == nil {
		c.lanes[n].phase = laneClosing
		c.note("")
	}
	if c.handed >= c.total {
		c.halt()
	}
	return w, err
}

// Release ends the batch lane n has, and the lane takes no other: when its command crashed or the run is stopping this
// is where the crew learns it. From here, not only once the environment has closed, the lane does not count as one that
// can take what is left, and with no other open or opening none is added.
func (c *crew) Release(n int) {
	c.mu.Lock()
	switch l := c.lanes[n]; {
	case c.warn:
		delete(c.lanes, n)
	case l != nil && l.phase == laneOpen: // one that never opened is notOpened's
		l.phase = laneClosing
		c.settle()
	}
	c.mu.Unlock()
	c.planner.Release(n)
}

// brake says whether lane n retires now: the gate is closed, tests are left and another lane has opened to take them.
// A lane that is still opening does not count, for it may fail. Asking and retiring are one step under mu.
func (c *crew) brake(n int) bool {
	gate := c.ex.r.d.Sched.Stats().Gate
	if gate.State != sched.GateClosed {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	l := c.lanes[n]
	if l == nil || c.handed >= c.total {
		return false
	}
	others := false
	for m, o := range c.lanes {
		others = others || m != n && o.phase == laneOpen
	}
	if !others {
		return false
	}
	if c.warn {
		if !c.warned {
			c.warned = true
			c.say("would have retired a lane: %s", gate.Reason)
		}
		return false
	}
	l.phase = laneClosing
	c.note(gate.Reason)
	return true
}

func (c *crew) say(format string, args ...any) {
	if log := c.ex.r.d.Logger; log != nil {
		log.Printf("run %s: "+format, append([]any{c.ex.id}, args...)...)
	}
}

func appendLine(path, line string) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintln(f, line)
}
