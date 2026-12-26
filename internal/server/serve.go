package server

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nesolva/localci/internal/affected"
	"github.com/nesolva/localci/internal/capacity"
	"github.com/nesolva/localci/internal/checks"
	"github.com/nesolva/localci/internal/config"
	"github.com/nesolva/localci/internal/event"
	"github.com/nesolva/localci/internal/explore"
	"github.com/nesolva/localci/internal/flow"
	"github.com/nesolva/localci/internal/forge"
	"github.com/nesolva/localci/internal/machine"
	"github.com/nesolva/localci/internal/machine/state"
	"github.com/nesolva/localci/internal/notify"
	"github.com/nesolva/localci/internal/sched"
	"github.com/nesolva/localci/internal/store"
	"github.com/nesolva/localci/internal/suite"
	"github.com/nesolva/localci/internal/update"
)

// Options start a whole localci: the server, the runners and the pull request watcher.
type Options struct {
	Config  *config.Effective
	Reload  func() (*config.Effective, error) // what the Settings page and /api/config read
	DataDir string
	Machine capacity.Machine
	Log     *log.Logger
	// Ready is called with the TCP address once the server listens (the API socket is listening by then:
	// FindSocket(DataDir) says where).
	Ready func(addr string)
	// Port overrides server.port; -1 means "any free port" (tests).
	Port int
	// WorkerPort overrides server.worker_port the same way; WorkerReady is called with the worker listener's address.
	WorkerPort  int
	WorkerReady func(addr string)
	// Forge replaces GitHub; nil uses GitHub when a token is found.
	Forge forge.Forge
	// Notifier shows a desktop notification when a run started by hand ends in a `notify.on` state; nil: none.
	Notifier notify.Sender
	// Probe and Clock replace the readings of this machine and the time that dates them (tests); nil uses the real ones.
	Probe machine.Probe
	Clock machine.Clock
	// Shared is the account through which every localci on this machine shares its capacity (see sched.WithShared);
	// nil shares nothing.
	Shared *state.Account
	// Version is the localci that runs, Exe its executable, and Restart what replaces this process by a newer one
	// (it ends ctx). A nil Restart, or a version that is not a release, offers no updates.
	Version string
	Exe     string
	Restart func(path string)
}

// Start serves until ctx is done: runs suites and checks, watches the configured repositories, and answers the API
// and the dashboard on 127.0.0.1. Runs that a previous process left unfinished are cancelled first.
func Start(ctx context.Context, o Options) error {
	if o.Log == nil {
		o.Log = log.New(os.Stderr, "", log.LstdFlags)
	}
	cfg := &o.Config.Config
	if err := store.Harden(o.DataDir); err != nil {
		return fmt.Errorf("data directory %s: %w", o.DataDir, err)
	}
	st, err := store.Open(filepath.Join(o.DataDir, "localci.db"))
	if err != nil {
		return fmt.Errorf("open the state database: %w", err)
	}
	defer st.Close()
	token, err := LoadToken(o.DataDir)
	if err != nil {
		return fmt.Errorf("write token: %w", err)
	}

	port := cfg.Server.Port
	if o.Port != 0 {
		port = max(o.Port, 0)
	}
	l, err := Listen(port)
	if err != nil {
		return fmt.Errorf("listen on 127.0.0.1:%d: %w (is another `localci serve` running? change server.port)", port, err)
	}
	defer l.Close()
	sl, sockPath, err := ListenSocket(o.DataDir)
	if err != nil {
		return fmt.Errorf("api socket: %w", err)
	}
	defer RemovePointer(o.DataDir)
	defer sl.Close()
	base := "http://" + l.Addr().String()

	bus := event.NewBus()
	elog := event.NewLog(st, bus)
	sc := newScheduler(ctx, cfg, o)

	suites, err := suite.FromConfig(cfg.Suites)
	if err != nil {
		return fmt.Errorf("suites: %w", err)
	}
	hub := NewWorkerHub(0)
	runner, err := suite.New(suite.Deps{Store: st, Log: elog, Sched: sc, Logger: o.Log, DataDir: o.DataDir, Suites: suites, API: base,
		Remote: hub, RemoteForks: cfg.Workers.Forks, MaxShards: cfg.Capacity.MaxShards, RepoURL: localRepoURL(cfg.Repos)})
	if err != nil {
		return err
	}
	defer runner.Close()
	flow.Attach(runner, &flow.Service{Store: st, DataDir: o.DataDir})
	if err := (&affected.Planner{Store: st}).Register(runner); err != nil {
		return err
	}

	url := func(run string) string { return base + "/runs/" + run }
	cr := &checks.Runner{
		Options: checks.Options{DataDir: o.DataDir, MergeRef: cfg.Fidelity.MergeRef, PathFilters: cfg.Fidelity.PathFilters,
			Toolchains: cfg.Fidelity.Toolchains, DockerCache: cfg.Fidelity.DockerCache, URL: url,
			SkipWorkflows: map[string][]string{}},
		Store: st, Admit: checkAdmitter{sc, o.Log}, Log: elog, Context: ctx, Act: checks.RunAct,
	}
	for _, r := range cfg.Repos {
		cr.Options.SkipWorkflows[r.Name] = r.SkipWorkflows
	}

	var fg forge.Forge = o.Forge
	if fg == nil && len(cfg.Repos) > 0 {
		if tok, err := forge.ResolveToken(); err != nil {
			o.Log.Printf("pull requests are not watched: %v", err)
		} else {
			fg = forge.NewGitHub(withErrors(forge.OptionsFromConfig(cfg, tok), o.Log))
		}
	}
	cr.Forge = fg

	if err := cancelLeftovers(ctx, st, elog, fg, o.Log); err != nil {
		return err
	}

	go sweepLeftovers(ctx, st, suites, o.DataDir, o.Log)

	var d *Dispatcher
	if fg != nil && len(cfg.Repos) > 0 {
		d = &Dispatcher{Forge: fg, Suites: runner, Checks: cr, Store: st, Bus: bus,
			Config: func() *config.Config { return cfg }, URL: url, Log: o.Log}
	}
	var ex *explore.Service
	if ecfg, err := explore.Parse(cfg.Explore); err != nil {
		return err
	} else if ecfg != nil {
		if ex, err = explore.New(*ecfg, runner, st); err != nil {
			return err
		}
		ex.Log = o.Log.Printf
		go ex.Schedule(ctx)
	}
	var wl net.Listener
	var wcert *tls.Certificate
	var wfp string
	wport := cfg.Server.WorkerPort
	if o.WorkerPort != 0 {
		wport = max(o.WorkerPort, 0)
	}
	if c, fp, err := LoadWorkerCert(o.DataDir, o.Log.Printf); err != nil {
		o.Log.Printf("workers are off: certificate: %v", err)
	} else if wl, err = ListenWorker(cfg.Server.Listen, wport); err != nil {
		o.Log.Printf("workers are off: listen on port %d: %v (change server.worker_port)", wport, err)
	} else {
		wcert, wfp = &c, fp
		defer wl.Close()
	}
	deps := Deps{Explore: ex, ExploreCtx: ctx, Store: st, Bus: bus, Suites: runner, Checks: cr, Sched: sc, Config: o.Reload,
		Machine: o.Machine, DataDir: o.DataDir, Token: token, Socket: sockPath,
		WorkerCert: wcert, WorkerFingerprint: wfp, WorkerListen: cfg.Server.Listen, Workers: hub}
	deps.Version = o.Version
	if o.Restart != nil {
		deps.Update = update.New(update.Options{Version: o.Version, Exe: o.Exe, DataDir: o.DataDir, Restart: o.Restart,
			Logf: o.Log.Printf,
			// Suite runs that wait stay in line for the next process (see suite.Runner.Restore); checks are not held.
			Hold: runner.Hold,
			Done: ctx.Done(),
			Active: func(ctx context.Context) (suites, checks int, err error) {
				runs, err := st.ActiveRuns(ctx)
				for _, r := range runs {
					if r.Kind == store.KindCheck {
						checks++
					}
				}
				return runner.Busy(), checks, err
			},
			Changed: func() { elog.Append(context.WithoutCancel(ctx), store.Event{Kind: "update.state"}) }})
		if cfg.Update.Check {
			go deps.Update.Watch(ctx)
		}
	}
	for _, su := range suites {
		deps.GitRepos = append(deps.GitRepos, su.Repos...)
	}
	if wl != nil {
		deps.WorkerPort = wl.Addr().(*net.TCPAddr).Port
	}
	if d != nil {
		deps.Report = func(run, name string, heads []forge.Head, since int64) { go d.report(ctx, run, name, heads, since) }
	}
	since, _ := st.LastSeq(ctx)
	back, dropped, err := runner.Restore(ctx)
	if err != nil {
		return fmt.Errorf("runs that waited for the restart: %w", err)
	}
	for _, r := range dropped {
		o.Log.Printf("run %s: %s", r.ID, r.Reason)
		postEnded(ctx, fg, r, r.Reason, o.Log)
	}
	for _, r := range back {
		o.Log.Printf("run %s of suite %s is back in line", r.ID, r.Suite)
		if deps.Report != nil {
			reportSuite(deps.Report, r.ID, r.Request, since)
		}
	}
	srv := New(deps)
	if o.Notifier != nil && slices.Contains(cfg.Notify.On, "slow") {
		go notify.WatchSlow(ctx, st, o.Notifier, url, o.Log.Printf)
	}
	if o.Notifier != nil {
		go notify.Watch(ctx, st, bus, cfg.Notify.On, o.Notifier, url, o.Log.Printf)
	}

	if d != nil {
		go func() {
			if err := fg.Watch(ctx, func(t forge.Trigger) error { return d.Handle(ctx, t) }); err != nil && ctx.Err() == nil {
				o.Log.Printf("watching pull requests stopped: %v", err)
			}
		}()
	}

	if o.Ready != nil {
		o.Ready(l.Addr().String())
	}
	o.Log.Printf("localci serving the dashboard at %s and the API on %s", base, sockPath)
	sctx, stopSocket := context.WithCancel(ctx)
	sockDone := make(chan error, 1)
	go func() { sockDone <- srv.ServeSocket(sctx, sl) }()
	workDone := make(chan error, 1)
	if wl != nil {
		o.Log.Printf("workers join at port %d (%s)", deps.WorkerPort, cfg.Server.Listen)
		if o.WorkerReady != nil {
			o.WorkerReady(wl.Addr().String())
		}
		go func() { workDone <- srv.ServeWorkers(sctx, wl) }()
	} else {
		workDone <- nil
	}
	err = srv.Serve(ctx, l)
	stopSocket()
	if serr := <-sockDone; err == nil {
		err = serr
	}
	<-workDone
	cr.Wait()
	return err
}

func withErrors(o forge.Options, lg *log.Logger) forge.Options {
	o.OnError = func(err error) { lg.Printf("github: %v", err) }
	return o
}

// restartReason is why a run a previous process left unfinished ends, on the run and on its pull request.
const restartReason = "localci restarted"

// cancelLeftovers marks runs a previous process never finished as cancelled, so nothing shows as running that is not. The
// ones parked for this process go on and are left alone. It appends the run.state event (followers and the dashboard
// learn from events) and, for a run on a pull request, posts a final status so the pull request does not stay pending.
// fg may be nil. Pull requests are run again by their next push or label.
func cancelLeftovers(ctx context.Context, st *store.Store, elog *event.Log, fg forge.Forge, lg *log.Logger) error {
	runs, err := st.Runs(ctx, 0)
	if err != nil {
		return err
	}
	parked, err := st.Parked(ctx)
	if err != nil {
		return err
	}
	for _, r := range runs {
		if store.Terminal(r.State) || slices.ContainsFunc(parked, func(p store.Run) bool { return p.ID == r.ID }) {
			continue
		}
		if state, reason, ok := loggedEnd(ctx, st, r.ID); ok {
			// The run ended and said so (its final status went out), only its row was not saved: keep that result.
			if err := st.SetRunState(ctx, r.ID, state, reason); err != nil {
				return err
			}
			continue
		}
		if err := st.SetRunState(ctx, r.ID, store.StateCancelled, restartReason); err != nil {
			return err
		}
		data, _ := json.Marshal(map[string]string{"state": store.StateCancelled, "reason": restartReason})
		if _, err := elog.Append(ctx, store.Event{Run: r.ID, Kind: "run.state", Data: data}); err != nil {
			return err
		}
		postEnded(ctx, fg, r, restartReason, lg)
	}
	return nil
}

// postEnded says on the heads of a run a past server left that it will not end, so that its status does not stay pending.
func postEnded(ctx context.Context, fg forge.Forge, r store.Run, reason string, lg *log.Logger) {
	var heads []forge.Head
	if fg == nil || json.Unmarshal(r.Heads, &heads) != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := forge.SetStatuses(ctx, fg, heads, forge.Status{Suite: suite.StatusName(r.Suite, r.Affected), State: forge.StateError, Description: reason}); err != nil {
		lg.Printf("status of run %s: %v", r.ID, err)
	}
}

// loggedEnd returns the terminal state a run's event log records, if any.
func loggedEnd(ctx context.Context, st *store.Store, run string) (state, reason string, ok bool) {
	evs, err := st.RunEvents(ctx, run)
	if err != nil {
		return "", "", false
	}
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].Kind != "run.state" {
			continue
		}
		var d struct{ State, Reason string }
		if json.Unmarshal(evs[i].Data, &d) == nil && store.Terminal(d.State) {
			return d.State, d.Reason, true
		}
	}
	return "", "", false
}

// checkAdmitter lets checks wait in the same line as suites. With `capacity.gate: warn` it says when the machine would
// have held a check back.
type checkAdmitter struct {
	s   *sched.Scheduler
	log *log.Logger
}

func (a checkAdmitter) Admit(ctx context.Context, run string, c checks.Cost) (checks.Grant, error) {
	g, err := a.s.AdmitGrant(ctx, sched.Request{Label: run,
		Cost: sched.Cost{CPUs: int(math.Ceil(c.CPU)), Memory: uint64(max(c.Mem, 0)), Docker: uint64(max(c.Docker, 0))}})
	if err != nil {
		return nil, err
	}
	if w := g.Warning(); w != "" && a.log != nil {
		a.log.Print(w)
	}
	return g, nil
}

// newScheduler is the line suites and checks wait in. With the gate on or warn it asks the machine before it admits;
// off (and a configuration that does not say) is the capacity as configured, with nothing read.
func newScheduler(ctx context.Context, cfg *config.Config, o Options) *sched.Scheduler {
	c := cfg.Capacity
	sc := sched.New(c.CPUs, c.Memory).WithDockerMemory(c.DockerMemory)
	var mode sched.Mode
	switch c.Gate {
	case "on":
		mode = sched.ModeOn
	case "warn":
		mode = sched.ModeWarn
	default:
		return sc
	}
	clock := o.Clock
	if clock == nil {
		clock = machine.SystemClock
	}
	probe := o.Probe
	if probe == nil {
		probe = machine.New(clock)
	}
	probe = &reportedProbe{Probe: probe, log: o.Log, holds: mode == sched.ModeOn}

	th := sched.DefaultThresholds()
	th.Reserve = c.Reserve
	if c.MaxLoad > 0 {
		// The gate reopens at two thirds of where it closes, as it does by default.
		th.LoadReopen = c.MaxLoad * th.LoadReopen / th.Load
		th.Load = c.MaxLoad
	}
	opts := []sched.MachineOption{sched.WithMode(mode), sched.WithThresholds(th), sched.WithMemoryLimit(c.Memory),
		sched.WithShared(o.Shared, o.Log.Printf)}
	if c.MemoryUnknown {
		opts = append(opts, sched.WithMemoryUnknown())
	}
	// Read once now so that a machine that cannot be read is said at startup, not at the first run.
	probe.Read(ctx)
	return sc.WithMachine(probe, clock, opts...)
}

// reportedProbe logs when the machine stops being readable and when it can be read again, once each time.
type reportedProbe struct {
	machine.Probe
	log *log.Logger
	// holds says the gate is on, so that a machine that cannot be read slows work down; in warn it only goes unseen.
	holds bool

	mu      sync.Mutex
	failing bool
}

func (p *reportedProbe) Read(ctx context.Context) (machine.Sample, error) {
	smp, err := p.Probe.Read(ctx)
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case err != nil && !p.failing:
		first, _, _ := strings.Cut(err.Error(), "\n")
		if p.holds {
			p.log.Printf("the machine cannot be read, so work starts one at a time: %s", first)
		} else {
			p.log.Printf("the machine cannot be read, so capacity.gate warn has nothing to report: %s", first)
		}
	case err == nil && p.failing:
		p.log.Print("the machine can be read again")
	}
	p.failing = err != nil
	return smp, err
}

// localRepoURL says where suites clone a repository from: the checkout it is mapped to by `repos[].path`, else
// the default (its GitHub address, nil here). A repository that lives only on this machine has no other source.
func localRepoURL(repos []config.Repo) func(string) string {
	paths := map[string]string{}
	for _, r := range repos {
		if r.Path != "" {
			paths[r.Name] = r.Path
		}
	}
	if len(paths) == 0 {
		return nil
	}
	return func(repo string) string {
		if p, ok := paths[repo]; ok {
			return p
		}
		return "https://github.com/" + repo + ".git"
	}
}
