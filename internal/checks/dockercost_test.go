package checks

import (
	"context"
	"github.com/nesolva/localci/internal/exec"
	"os"
	"path/filepath"
	"testing"

	"github.com/nesolva/localci/internal/capacity"
)

// A check that starts containers asks the scheduler for the Docker VM's memory, whichever way it starts them (a job
// container, a service, a third-party action run through act); a check that stays on the host asks for none, so it
// is never held back by the VM. Every admission carries its run's id, and every grant goes back exactly once.
func TestDockerCostOfChecks(t *testing.T) {
	wf := `name: CI
on: [pull_request]
jobs:
  host:
    runs-on: ubuntu-latest
    steps:
      - run: echo on the host
  boxed:
    runs-on: ubuntu-latest
    container: alpine:3
    steps:
      - run: echo in a box
  served:
    runs-on: ubuntu-latest
    services:
      db:
        image: postgres:16
    steps:
      - run: echo with a service
  actioned:
    runs-on: ubuntu-latest
    steps:
      - uses: acme/some-action@v1
`
	// A docker that is not running: the checks that need it stop at once, the admission has happened by then.
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	fx := newFixture(t, wf)
	fx.runner.Act = func(context.Context, ActJob) (exec.Result, error) { return exec.Result{}, nil }
	head := fx.pull("20", map[string]string{"feature.txt": "x\n"})

	sub := fx.submit(fx.request(20, head))
	asked := map[string]Cost{}
	for _, r := range sub.Runs {
		c, ok := fx.admit.costs[r.RunID]
		if !ok {
			t.Fatalf("%s was never admitted under its run id", r.Name)
		}
		asked[r.Name] = c
	}
	want := map[string]int64{"host": 0, "boxed": capacity.DockerMemPerCheck, "served": capacity.DockerMemPerCheck, "actioned": capacity.DockerMemPerCheck}
	for name, docker := range want {
		got, ok := asked[name]
		if !ok {
			t.Fatalf("no admission for %q (have %v)", name, asked)
		}
		if got.Docker != docker {
			t.Errorf("%s asks %d Docker bytes, want %d", name, got.Docker, docker)
		}
	}
	for i, g := range fx.admit.grants {
		if g.released != 1 {
			t.Errorf("grant %d was released %d times, want once", i, g.released)
		}
	}
	if fx.admit.cur != 0 {
		t.Errorf("%d checks still hold a grant", fx.admit.cur)
	}
}

// A step on the host is a process tree the scheduler can see: the check tells its grant what that tree holds, and
// that it holds nothing once the step has ended. The grant goes back once.
func TestHostStepEndsItsObservation(t *testing.T) {
	fx := newFixture(t, ciWorkflow)
	t.Setenv("RUNLOG", filepath.Join(t.TempDir(), "run.log"))
	head := fx.pull("21", map[string]string{"feature.txt": "x\n"})
	id := fx.submit(fx.request(21, head)).Runs[0].RunID
	g := fx.admit.byRun[id]
	if g == nil {
		t.Fatal("the check was never admitted under its run id")
	}
	if len(g.observed) == 0 || g.observed[len(g.observed)-1] != 0 {
		t.Errorf("observed = %v, want it to end at 0 once the step is gone", g.observed)
	}
	if g.released != 1 {
		t.Errorf("released %d times, want once", g.released)
	}
}
