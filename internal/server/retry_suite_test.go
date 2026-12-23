package server

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/nesolva/localci/internal/forge"
	"github.com/nesolva/localci/internal/store"
	"github.com/nesolva/localci/internal/suite"
)

// A retry of a full pull request run replaces a label run that is still queued. The replaced run leaves its
// status to the run that replaces it, so the retry must report for itself or `localci/<suite>` stays pending.
func TestRetrySupersedesLabelRunStatusPosted(t *testing.T) {
	// Every run of the suite waits for the gate file before it reports a passing test.
	gate := filepath.Join(t.TempDir(), "gate")
	rg := newPullRig(t, "label: run-e2e", "while [ ! -f '"+gate+"' ]; do sleep 0.05; done", 1, 2)
	label := forge.Trigger{Kind: forge.KindLabel, Label: "run-e2e", Repo: "acme/web", PR: 1, Branch: "feat", Head: rg.sha, Base: "main", Attempt: 1}

	// A finished full run: the one to retry.
	if err := os.WriteFile(gate, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := rg.d.Handle(rg.ctx, label); err != nil {
		t.Fatal(err)
	}
	runs, _ := rg.st.Runs(rg.ctx, 0)
	first, err := rg.runner.Wait(rg.ctx, runs[0].ID)
	if err != nil || first.State != store.StatePassed {
		t.Fatalf("first run = %+v, %v", first, err)
	}

	// Another pull request's run holds the suite, so the next label run for pull request 1 waits in the queue.
	os.Remove(gate)
	if _, err := rg.runner.Submit(suite.Request{Suite: "e2e", Trigger: "label",
		Heads: []suite.Head{{Head: forge.Head{Repo: "acme/web", Branch: "other", SHA: rg.sha, PR: 2}}}}); err != nil {
		t.Fatal(err)
	}
	if err := rg.d.Handle(rg.ctx, label); err != nil {
		t.Fatal(err)
	}
	res, err := rg.srv.retrySuite(rg.ctx, first, requestedBy)
	if err != nil || len(res.Runs) != 1 {
		t.Fatalf("retry = %+v, %v", res, err)
	}
	retry := res.Runs[0].ID
	if err := os.WriteFile(gate, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := rg.runner.Wait(rg.ctx, retry); err != nil {
		t.Fatal(err)
	}

	last := waitSuccess(rg.fg, func(p posted) bool { return p.st.Suite == "e2e" && p.sha == rg.sha })
	if last.State != forge.StateSuccess || last.TargetURL != "http://x/runs/"+retry {
		t.Fatalf("last status of localci/e2e = %+v, want success from the retry %s: it is pending for ever", last, retry)
	}
}
