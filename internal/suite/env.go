package suite

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nesolva/localci/internal/exec"
	"github.com/nesolva/localci/internal/sched"
	"github.com/nesolva/localci/internal/shard"
	"github.com/nesolva/localci/internal/store"
)

// shardEnv is what one shard owns while it runs: a database cloned from the template, free ports and the
// stack's processes. Shard 0 is the serial group's (and the reruns').
type shardEnv struct {
	ex     *execution
	n      int
	dbName string
	dbURL  string
	shared bool // dbName is the run's shared database: the run owns it, close() leaves it
	// listing is the listing the primary sent for this shard, on a worker; "" elsewhere.
	listing string
	mem     *memWatch // what the services' samples feed: the run's, or on a worker the shard's own
	// ctx is what the environment was opened with. It bounds the life of its services too.
	ctx context.Context

	mu       sync.Mutex
	opening  bool   // a lane of a crew is opening it: a service that ends is the lane's failure, not the run's
	died     string // why a service ended while opening
	ports    map[string]int
	portList []int
	out      string // $LOCALCI_OUTPUT_DIR of the invocation in progress
	svcs     []*exec.Service
	// What the shard was seen to use. The services of the stack run together and beside the test command, so their
	// peaks add up; the invocations of the test command (the first run, reruns, memo batches) run one after another,
	// so only the largest counts.
	svcKB, invKB   int64
	svcPct, invPct float64   // percent of one core
	busy           exec.Busy // of every invocation of the test command
	once           sync.Once
}

// openEnv clones the database and starts the stack, ready to take the tests in ids.
func (ex *execution) openEnv(ctx context.Context, n int, ids []shard.TestID) (*shardEnv, error) {
	return ex.openEnvIn(ctx, n, ids, &ex.mem, 0)
}

// openEnvIn is openEnv for a stack whose memory feeds mem. On a worker gen is the generation of the shard the primary
// handed out, and it names the database too: the worker can be given a shard again while it still closes the last
// generation of it. 0 is a shard of the machine's own run. A stack that does not start marks the run as an
// infrastructure failure.
func (ex *execution) openEnvIn(ctx context.Context, n int, ids []shard.TestID, mem *memWatch, gen int) (*shardEnv, error) {
	e, err := ex.buildEnv(ctx, n, ids, mem, gen)
	var broken *stackError
	if errors.As(err, &broken) {
		ex.setInfra(broken.reason)
	}
	return e, err
}

// buildEnv is openEnvIn for a caller that decides what a stack that does not start means for the run: it gets a
// *stackError and nothing is marked. Cancelling ctx while the environment opens leaves no process, service or
// database behind and is no one's failure. ctx bounds the services too, so once buildEnv has returned an
// environment, cancel it only after close.
func (ex *execution) buildEnv(ctx context.Context, n int, ids []shard.TestID, mem *memWatch, gen int) (*shardEnv, error) {
	return ex.build(ctx, n, ids, mem, gen, false)
}

// buildLaneEnv is buildEnv for a lane of a crew: a service of its stack that ends before the environment is open
// ends the lane, which never opened, not the run (P8 of specs/Lanes.tla). The crew decides what that means.
func (ex *execution) buildLaneEnv(ctx context.Context, n int, mem *memWatch) (*shardEnv, error) {
	return ex.build(ctx, n, nil, mem, 0, true)
}

func (ex *execution) build(ctx context.Context, n int, ids []shard.TestID, mem *memWatch, gen int, lane bool) (*shardEnv, error) {
	if e, ok := ex.borrowStack(n, ids); ok {
		return e, nil
	}
	e := &shardEnv{ex: ex, n: n, ports: map[string]int{}, mem: mem, ctx: ctx, opening: lane}
	ex.mu.Lock()
	for _, id := range ids {
		ex.envOf[string(id)] = e
	}
	ex.mu.Unlock()

	if ex.db != nil {
		// dbName is set only once the clone is ours: close() drops it, and a clone that failed because the
		// name exists means the database belongs to someone else.
		name := shard.WorkerShardName(ex.instance(), ex.suite.Name, ex.id, n, gen)
		// A clone is made with the run's context, not ctx: one cut off half-way may leave a database that nothing
		// drops. checkLogSchema then fails on a cancelled ctx, and close drops it.
		if ex.iso != nil && ex.iso.shared != "" && n >= 1 && n <= ex.iso.nShared {
			name, e.shared = ex.iso.shared, true
		} else if err := ex.db.drv.Clone(ex.ctx, ex.db.tpl, name); err != nil {
			e.close()
			return nil, fmt.Errorf("clone database: %w", err)
		} else if err := ex.checkLogSchema(ctx, name); err != nil {
			e.dbName = name // ours: close() drops it
			e.close()
			return nil, err
		}
		e.dbName = name
		url, err := ex.db.urlFor(e.dbName)
		if err != nil {
			e.close()
			return nil, err
		}
		e.dbURL = url
	}
	for _, sv := range ex.suite.Stack {
		if err := ctx.Err(); err != nil {
			e.close()
			return nil, err
		}
		if err := e.startService(ctx, sv); err != nil {
			e.close()
			return nil, fmt.Errorf("stack %s: %w", sv.Name, err)
		}
		if err := e.diedOpening(false); err != nil {
			e.close()
			return nil, err
		}
	}
	if err := e.diedOpening(true); err != nil {
		e.close()
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		e.close()
		return nil, err
	}
	return e, nil
}

// diedOpening is the error of a lane whose environment lost a service before it was open, nil otherwise. done says
// the stack is up: from then on a service that ends is the stack lost, as for any open environment.
func (e *shardEnv) diedOpening(done bool) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.died != "" {
		return &stackError{reason: e.died, err: errors.New(e.died)}
	}
	if done {
		e.opening = false
	}
	return nil
}

func (e *shardEnv) templ() env {
	return env{shard: e.n, run: e.ex.id, dbName: e.dbName, dbURL: e.dbURL,
		port: func(name string) (int, error) {
			e.mu.Lock()
			defer e.mu.Unlock()
			if p, ok := e.ports[name]; ok {
				return p, nil
			}
			ps, err := exec.FreePorts(1)
			if err != nil {
				return 0, err
			}
			e.ports[name] = ps[0]
			e.portList = append(e.portList, ps[0])
			return ps[0], nil
		},
		dir: e.ex.dir,
	}
}

// dir resolves {{dir "repo"}}: where the run checked the repository out.
func (ex *execution) dir(repo string) (string, error) {
	if d, ok := ex.dirs[repo]; ok {
		return d, nil
	}
	return "", fmt.Errorf("{{dir %q}}: repository is not in the suite", repo)
}

// coreEnv is what every process of the shard gets; it wins over the suite's own env.
func (e *shardEnv) coreEnv() []string {
	out := append([]string{"LOCALCI_SHARD=" + fmt.Sprint(e.n), "LOCALCI_RUN=" + e.ex.id}, e.tenantEnv()...)
	if e.dbURL != "" {
		out = append(out, "LOCALCI_DB_URL="+e.dbURL, "LOCALCI_DB_NAME="+e.dbName)
	}
	return append(out, e.ex.leaseEnv()...)
}

// hold makes g the reservation that the run is inside from here on.
func (ex *execution) hold(g *sched.Grant) {
	ex.grant = g
	if ex.dbCommand != nil {
		ex.dbCommand.Env = ex.leaseEnv()
	}
}

// leaseEnv names the run's reservation to a command it starts, so that a `localci lease` or `serve` inside it works
// within that room instead of waiting for it. Empty when none is written in the machine's account; on a worker too.
func (ex *execution) leaseEnv() []string {
	if ex.grant == nil {
		return nil
	}
	if id := ex.grant.ID(); id != "" {
		return []string{"LOCALCI_LEASE=" + id}
	}
	return nil
}

func (e *shardEnv) userEnv(m map[string]string) ([]string, error) {
	var out []string
	for _, k := range slices.Sorted(maps.Keys(m)) {
		v, err := e.templ().expand(m[k])
		if err != nil {
			return nil, fmt.Errorf("env %s: %w", k, err)
		}
		out = append(out, k+"="+v)
	}
	return out, nil
}

func (e *shardEnv) startService(ctx context.Context, sv Service) error {
	t := e.templ()
	cmd, err := t.expand(sv.Run)
	if err != nil {
		return err
	}
	user, err := e.userEnv(sv.Env)
	if err != nil {
		return err
	}
	ready := exec.Ready{Log: sv.Ready.Log, Timeout: sv.Ready.Timeout}
	if sv.Ready.HTTP != "" {
		if ready.HTTP, err = t.expand(sv.Ready.HTTP); err != nil {
			return err
		}
	}
	if sv.Ready.TCP != "" {
		s, err := t.expand(sv.Ready.TCP)
		if err != nil {
			return err
		}
		if _, err := fmt.Sscan(s, &ready.TCP); err != nil {
			return fmt.Errorf("ready.tcp %q is not a port", s)
		}
	}
	spec := exec.Spec{Cmd: cmd, Dir: e.ex.dirs[sv.Repo], Env: append(user, e.coreEnv()...),
		LogPath:   filepath.Join(e.ex.logDir, fmt.Sprintf("shard-%d.%s.log", e.n, slug(sv.Name))),
		KillGrace: 5 * time.Second, SampleEvery: time.Second, Nice: e.ex.nice()}
	src := e.mem.source()
	spec.OnSample = e.mem.onSample(src)
	svc, err := exec.StartService(ctx, spec, ready)
	if err != nil {
		e.mem.drop(src)
		if ctx.Err() != nil || e.ex.ctx.Err() != nil { // cancelled while it waited: it did not meet a broken stack
			return err
		}
		why := err.Error()
		var se *exec.ServiceError
		if errors.As(err, &se) {
			why = se.Reason // without the end of its log, which is in the shard's log file
		}
		return &stackError{reason: fmt.Sprintf("stack %s did not start: %s", sv.Name, why), err: err}
	}
	e.mu.Lock()
	e.svcs = append(e.svcs, svc)
	e.mu.Unlock()
	go func() { <-svc.Done(); e.mem.drop(src) }()
	svc.OnExit(func(r exec.Result) { e.serviceDied(sv.Name, r) })
	return nil
}

// stackError is a stack that did not start: the infrastructure's failure, not the tests'. reason is what the run
// says if it goes down with it (see setInfra).
type stackError struct {
	reason string
	err    error
}

func (e *stackError) Error() string { return e.err.Error() }
func (e *stackError) Unwrap() error { return e.err }

// serviceDied is the stack losing a service before anyone stopped it. Tests that run on from here prove nothing
// (and a rerun on a dead stack proves less), so the run is an infrastructure failure and ends now: the processes
// of the test commands still running are stopped and their tests end interrupted.
func (e *shardEnv) serviceDied(name string, r exec.Result) {
	ex := e.ex
	if ex.ctx.Err() != nil || e.ctx.Err() != nil { // the run or the environment is ending: its context took it down
		return
	}
	e.mu.Lock()
	if e.opening {
		e.died = fmt.Sprintf("stack %s exited before the lane opened (code %d)", name, r.ExitCode)
		e.mu.Unlock()
		appendLine(ex.laneLog(e.n), "localci: "+e.died)
		return
	}
	e.mu.Unlock()
	ex.setInfra(fmt.Sprintf("stack %s exited before the run ended (code %d)", name, r.ExitCode))
	ex.cancel(errInfra)
}

// close stops the stack, drops the database and frees the ports. It is safe to call twice.
func (e *shardEnv) close() {
	e.once.Do(func() {
		for i := len(e.svcs) - 1; i >= 0; i-- {
			e.measureService(e.svcs[i].Stop())
		}
		if e.dbName != "" && !e.shared {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(e.ex.ctx), 30*time.Second)
			if err := e.ex.db.drv.Drop(ctx, e.dbName); err != nil {
				e.ex.emit(e.n, "db.drop.failed", "", "", map[string]string{"db": e.dbName, "error": err.Error()})
			}
			cancel()
		}
		exec.ReleasePorts(e.portList...)
		e.ex.mu.Lock()
		for id, env := range e.ex.envOf {
			if env == e {
				delete(e.ex.envOf, id)
			}
		}
		e.ex.mu.Unlock()
	})
}

// measure records one invocation of the test command: invocations ran one after another, so the memory is the largest
// one's; their CPU adds up in e.busy.
func (e *shardEnv) measure(r exec.Result) {
	e.mu.Lock()
	e.invKB = max(e.invKB, r.PeakRSSKB)
	e.invPct = r.BusyCPU
	e.mu.Unlock()
}

// measureService records a service of the stack that has stopped: the services ran together, so their peaks add up.
func (e *shardEnv) measureService(r exec.Result) {
	e.mu.Lock()
	e.svcKB += r.PeakRSSKB
	e.svcPct += r.BusyCPU
	e.mu.Unlock()
}

// cost is what the shard was seen to use.
func (e *shardEnv) cost() (sched.Cost, float64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return sched.Cost{Memory: uint64(e.svcKB+e.invKB) * 1024}, (e.svcPct + e.invPct) / 100
}

type invocation struct {
	res     exec.Result
	crashed bool // the test command ended without finishing its report
}

// invokeSpec is the test command of one invocation, ready to start, and where its report and artifacts go.
type invokeSpec struct {
	spec       exec.Spec
	reportFile string
	outDir     string
}

// buildInvoke writes the list of tests ids and makes the command that runs them. tag distinguishes the files of the
// reruns of one shard.
func (e *shardEnv) buildInvoke(ids []shard.TestID, tag string) (invokeSpec, error) {
	ex := e.ex
	base := fmt.Sprintf("shard-%d%s", e.n, tag)
	testsFile := filepath.Join(ex.logDir, base+".tests")
	reportFile := filepath.Join(ex.logDir, base+".ndjson")
	if err := os.WriteFile(testsFile, []byte(joinIDs(ids)), 0o644); err != nil {
		return invokeSpec{}, err
	}
	t := e.templ()
	cmd, err := t.expand(ex.suite.Test.Run)
	if err != nil {
		return invokeSpec{}, err
	}
	user, err := e.userEnv(ex.suite.Test.Env)
	if err != nil {
		return invokeSpec{}, err
	}
	// The framework's artifacts (screenshots, traces, videos) go next to the logs, not into the workspace: the
	// next checkout cleans the workspace and a rerun of the same shard would empty a shared directory.
	outDir := filepath.Join(ex.logDir, base+".out")
	e.mu.Lock()
	e.out = outDir
	e.mu.Unlock()
	core := append(e.coreEnv(), "LOCALCI_REPORT="+reportFile, "LOCALCI_TESTS="+testsFile, "LOCALCI_OUTPUT_DIR="+outDir)
	// The run's own listing, so the shard need not list again. On a worker it is what the primary sent of its own, if
	// anything.
	if list := cmp.Or(e.listing, filepath.Join(ex.logDir, listLog)); isFile(list) {
		core = append(core, "LOCALCI_LISTING_FILE="+list)
	}
	if ex.r.d.API != "" {
		core = append(core, "LOCALCI_API="+strings.TrimRight(ex.r.d.API, "/")+"/runs/"+ex.id, "LOCALCI_HOOK_TOKEN="+ex.hookToken)
	}
	spec := exec.Spec{Cmd: cmd, Dir: ex.dirs[ex.suite.Test.Repo], Env: append(user, core...),
		LogPath: filepath.Join(ex.logDir, base+".log"), KillGrace: 5 * time.Second, SampleEvery: time.Second, Busy: &e.busy, Nice: ex.nice()}
	return invokeSpec{spec: spec, reportFile: reportFile, outDir: outDir}, nil
}

// invoke runs the suite's test command once for ids and ingests its report. tag distinguishes the files of
// the reruns of one shard.
func (e *shardEnv) invoke(ctx context.Context, ids []shard.TestID, m mode, tag string) (invocation, error) {
	ex := e.ex
	is, err := e.buildInvoke(ids, tag)
	if err != nil {
		return invocation{}, err
	}
	spec, reportFile := is.spec, is.reportFile
	src := ex.mem.source()
	spec.OnSample = ex.mem.onSample(src)
	ing := newIngest(ex, e.n, m)
	started := time.Now()
	stopTail, tailDone := ing.follow(reportFile)
	defer ex.mem.drop(src)
	p, err := exec.Start(ctx, spec)
	if err != nil {
		stopTail()
		<-tailDone
		return invocation{}, err
	}
	res := p.Wait()
	ex.mem.drop(src)
	stopTail()
	<-tailDone
	e.measure(res)
	crashed := ing.finish(res, ids) // tests that never reported end as interrupted, even when stopped
	if ctx.Err() != nil {
		return invocation{res: res}, ctx.Err()
	}
	if ing.versionErr != nil {
		return invocation{res: res, crashed: crashed}, ing.versionErr
	}
	if err := e.settleTenant(m, ids, started); err != nil {
		return invocation{res: res}, err
	}
	return invocation{res: res, crashed: crashed}, nil
}

func crashReason(n int, res exec.Result) string {
	if res.ExitCode == 0 {
		return fmt.Sprintf("shard %d: the test command wrote no complete report (is the reporter installed?)", n)
	}
	return fmt.Sprintf("shard %d: the test command exited with code %d before finishing", n, res.ExitCode)
}

// runShard runs one parallel shard from start to teardown.
func (ex *execution) runShard(n int, ids []shard.TestID) error {
	log := filepath.Join(ex.logDir, fmt.Sprintf("shard-%d.log", n))
	ex.putShard(n, store.StateRunning, log, sched.Cost{}, 0)
	e, err := ex.openEnv(ex.ctx, n, ids)
	if err != nil {
		ex.putShard(n, store.StateFailed, log, sched.Cost{}, 0)
		return fmt.Errorf("shard %d: %w", n, err)
	}
	defer e.close()
	inv, err := e.invoke(ex.ctx, ids, modeParallel, "")
	e.close()
	cost, cpu := e.cost()
	state := store.StatePassed
	if err != nil || inv.crashed || ex.laneFailed(n) {
		state = store.StateFailed
	}
	ex.putShard(n, state, log, cost, cpu)
	if err != nil {
		return err
	}
	if inv.crashed {
		return errors.New(crashReason(n, inv.res))
	}
	return nil
}

// runAlone runs the serial group, then reruns each test that failed in parallel alone, so that conflicts show.
func (ex *execution) runAlone() error {
	serial := ex.layout.Serial
	failed := ex.failedParallel()
	probes := ex.probes(failed)
	if len(serial) == 0 && len(failed) == 0 && len(probes) == 0 {
		return nil
	}
	// The shard's log is the one its first command writes.
	log := filepath.Join(ex.logDir, "shard-0.log")
	switch {
	case len(serial) > 0:
	case len(failed) > 0:
		log = filepath.Join(ex.logDir, "shard-0.rerun1.log")
	default:
		log = filepath.Join(ex.logDir, "shard-0.probe.log")
	}
	all := append(append(slices.Clone(serial), failed...), probes...)
	ex.putShard(0, store.StateRunning, log, sched.Cost{}, 0)
	e, err := ex.openEnv(ex.ctx, 0, all)
	if err != nil {
		ex.putShard(0, store.StateFailed, log, sched.Cost{}, 0)
		return fmt.Errorf("serial group: %w", err)
	}
	defer e.close()

	var runErr error
	if len(serial) > 0 {
		inv, err := e.invoke(ex.ctx, serial, modeSerial, "")
		switch {
		case err != nil:
			runErr = err
		case inv.crashed:
			runErr = errors.New(crashReason(0, inv.res))
		}
	}
	if runErr == nil && len(failed) > 0 {
		inv, err := e.invoke(ex.ctx, failed, modeRerun, ".rerun1")
		if err != nil {
			runErr = err
		} else if again := ex.passedAlone(failed); len(again) > 0 && !inv.crashed {
			if _, err := e.invoke(ex.ctx, again, modeRerun, ".rerun2"); err != nil {
				runErr = err
			}
		}
	}
	if runErr == nil && len(failed) > 0 {
		runErr = ex.extraReruns(e, failed)
	}
	if runErr == nil && len(probes) > 0 {
		// Suspects of a shared database run alone only to see what they write; the run never counts as a result.
		if _, err := e.invoke(ex.ctx, probes, modeProbe, ".probe"); err != nil {
			runErr = err
		}
	}
	e.close()
	cost, cpu := e.cost()
	state := store.StatePassed
	if runErr != nil || ex.endedBadly(0) {
		state = store.StateFailed
	}
	ex.putShard(0, state, log, cost, cpu)
	return runErr
}

// observer is what a run tells how much memory it holds now: the run's grant.
type observer interface{ Observe(rss uint64) }

// memWatch adds up what the process trees of one run hold now (its services and its test command) and tells the
// run's grant, so what the grant reserved and has since materialized is not held back twice. It runs inside the
// samples the processes already take: no process, no timer. The zero value is ready to use.
type memWatch struct {
	mu sync.Mutex
	g  observer
	kb map[*memSource]int64
}

// memSource is one process tree whose samples feed a memWatch.
type memSource struct{ ended bool } // ended: a sample that arrives after drop counts for nothing

// source registers a tree. Its samples count until drop.
func (m *memWatch) source() *memSource { return &memSource{} }

// onSample is the Spec.OnSample of a tree: its current size replaces the one before it (the tree's size now, not its
// peak).
func (m *memWatch) onSample(src *memSource) func(exec.Sample) {
	return func(s exec.Sample) {
		m.mu.Lock()
		defer m.mu.Unlock()
		if src.ended {
			return
		}
		if m.kb == nil {
			m.kb = map[*memSource]int64{}
		}
		m.kb[src] = max(s.RSSKB, 0)
		m.tell()
	}
}

// drop ends a tree: it holds nothing from now on.
func (m *memWatch) drop(src *memSource) {
	m.mu.Lock()
	defer m.mu.Unlock()
	src.ended = true
	if _, ok := m.kb[src]; !ok {
		return
	}
	delete(m.kb, src)
	m.tell()
}

// hold makes g the grant that hears the total (sched.Grants when the run holds several); nil ends the observation (the grant is being given back).
func (m *memWatch) hold(g observer) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.g = g
	m.tell()
}

// tell reports the total to the grant, if there is one. The caller holds mu.
func (m *memWatch) tell() {
	if m.g == nil {
		return
	}
	var total int64
	for _, kb := range m.kb {
		total += kb
	}
	m.g.Observe(uint64(total) * 1024)
}

// track makes g the grant the run observes for and returns what ends it: the observation stops, then the grant goes
// back (once, as Grant.Release says).
func (m *memWatch) track(g *sched.Grant) func() {
	m.hold(g)
	return func() {
		m.hold(nil)
		g.Release()
	}
}

// isFile says whether path is an existing regular file.
func isFile(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.Mode().IsRegular()
}
