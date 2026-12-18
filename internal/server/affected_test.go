package server

import (
	"context"
	"encoding/json"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/nesolva/localci/internal/config"
	"github.com/nesolva/localci/internal/event"
	"github.com/nesolva/localci/internal/forge"
	"github.com/nesolva/localci/internal/sched"
	"github.com/nesolva/localci/internal/store"
	"github.com/nesolva/localci/internal/suite"
)

// pushForge resolves every trigger to one pull request head.
type pushForge struct {
	recordForge
	head forge.Head
}

func (f *pushForge) ResolveHeads(context.Context, []string, forge.Trigger) ([]forge.Head, error) {
	return []forge.Head{f.head}, nil
}

// planRecorder runs every test as affected, records the branch each run was asked to diff against and hands the
// report of each finished run to done when it is set.
type planRecorder struct {
	mu   sync.Mutex
	got  []string
	done chan suite.DoneInput
}

func (p *planRecorder) Plan(_ context.Context, in suite.PlanInput) (suite.Plan, error) {
	p.mu.Lock()
	p.got = append(p.got, in.Request.Base)
	p.mu.Unlock()
	d, _ := json.Marshal(map[string]any{"all": true, "total": len(in.Tests)})
	return suite.Plan{All: true, Detail: d}, nil
}

func (p *planRecorder) Done(_ context.Context, in suite.DoneInput) {
	if p.done != nil {
		p.done <- in
	}
}

func (p *planRecorder) bases() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.got...)
}

// passingTest is a suite test script whose one test passes.
const passingTest = `printf '{"v":1,"t":"begin","ts":1,"shard":1,"total":1}\n{"v":1,"t":"test.begin","ts":1,"test":"t1","file":"a.spec.ts","title":"x","line":1}\n{"v":1,"t":"test.end","ts":2,"test":"t1","status":"passed","ms":1,"retry":0}\n{"v":1,"t":"end","ts":3,"status":"passed"}\n' >> "$LOCALCI_REPORT"`

// pullRig is a suite "e2e" on acme/web whose pull requests all point at one commit.
type pullRig struct {
	sha    string
	st     *store.Store
	runner *suite.Runner
	fg     *pushForge
	d      *Dispatcher
	srv    *Server
	ctx    context.Context
}

// newPullRig serves pull requests prs (head: the first) with a suite on trigger ("push: true" or "label: run-e2e");
// gate is a shell line that runs before the passing test.
func newPullRig(t *testing.T, trigger, gate string, prs ...int) *pullRig {
	t.Helper()
	skipWithoutGit(t)
	src := t.TempDir()
	gitIn(t, src, "init", "-q", "-b", "main")
	gitIn(t, src, "commit", "-q", "--allow-empty", "-m", "head")
	sha := gitIn(t, src, "rev-parse", "HEAD")
	for _, pr := range prs {
		gitIn(t, src, "update-ref", "refs/pull/"+strconv.Itoa(pr)+"/head", sha)
	}
	suites, err := suite.ParseYAML([]byte("suites:\n  e2e:\n    repos: [acme/web]\n    trigger: {" + trigger + "}\n    test:\n      run: |\n        " +
		gate + "\n        " + passingTest + "\n      list: printf '{\"test\":\"t1\",\"file\":\"a.spec.ts\",\"title\":\"x\",\"line\":1}\\n'\n"))
	if err != nil {
		t.Fatal(err)
	}
	st := openStore(t)
	bus := event.NewBus()
	runner, err := suite.New(suite.Deps{Store: st, Log: event.NewLog(st, bus), Sched: sched.New(2, 0), DataDir: t.TempDir(), Suites: suites,
		RepoURL: func(string) string { return src }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(runner.Close)
	fg := &pushForge{head: forge.Head{Repo: "acme/web", Branch: "feat", SHA: sha, PR: prs[0]}}
	d := &Dispatcher{Forge: fg, Suites: runner, Store: st, Bus: bus, URL: func(id string) string { return "http://x/runs/" + id },
		Config: func() *config.Config { return &config.Config{Repos: []config.Repo{{Name: "acme/web"}}} }}
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	t.Cleanup(cancel)
	srv := New(Deps{Store: st, Bus: bus, Suites: runner,
		Report: func(run, name string, heads []forge.Head, since int64) { go d.report(ctx, run, name, heads, since) }})
	return &pullRig{sha: sha, st: st, runner: runner, fg: fg, d: d, srv: srv, ctx: ctx}
}

// waitSuccess follows the statuses match picks until the last of them is a success (30 seconds at most) and
// returns that last one, or the zero status when none was posted.
func waitSuccess(fg *pushForge, match func(posted) bool) forge.Status {
	var last forge.Status
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline) && last.State != forge.StateSuccess; time.Sleep(20 * time.Millisecond) {
		last = forge.Status{}
		for _, p := range fg.statuses() {
			if match(p) {
				last = p.st
			}
		}
	}
	return last
}

// A push on a pull request runs the affected tests and reports localci/<suite> (affected), never the suite's own
// context, which belongs to the full run that branch protection requires. The gate that holds fork heads back until
// a writer approved that exact head is the watcher's (internal/forge); what reaches Handle has passed it, and the
// run keeps the fork flag so its report teaches nothing.
func TestPushRunsAffectedAndPostsOnlyTheAffectedContext(t *testing.T) {
	rg := newPullRig(t, "push: true", "", 1)
	aff := &planRecorder{done: make(chan suite.DoneInput, 1)}
	rg.runner.SetAffector(aff)

	if err := rg.d.Handle(rg.ctx, forge.Trigger{Kind: forge.KindPush, Repo: "acme/web", PR: 1, Branch: "feat", Head: rg.sha,
		Base: "main", Fork: true, Attempt: 1}); err != nil {
		t.Fatal(err)
	}
	runs, _ := rg.st.Runs(rg.ctx, 0)
	if len(runs) != 1 {
		t.Fatalf("runs = %+v, want one", runs)
	}
	run, err := rg.runner.Wait(rg.ctx, runs[0].ID)
	if err != nil || run.State != store.StatePassed {
		t.Fatalf("run = %+v, %v", run, err)
	}
	if !run.Affected || !run.Fork {
		t.Fatalf("run = %+v, want an affected run carrying the fork flag", run)
	}
	if got := <-aff.done; !got.Fork {
		t.Fatal("the run's report was trusted: a fork's run must not teach the map")
	}

	if last := waitSuccess(rg.fg, func(posted) bool { return true }); last.State != forge.StateSuccess {
		t.Fatalf("statuses = %+v, want a final success", rg.fg.statuses())
	}
	for _, p := range rg.fg.statuses() {
		if forge.Context(p.st.Suite) != "localci/e2e (affected)" {
			t.Fatalf("a status was posted as %q: the full suite's context must stay free for the full run", forge.Context(p.st.Suite))
		}
	}
}
