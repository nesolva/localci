package server

import (
	"testing"

	"github.com/nesolva/localci/internal/forge"
	"github.com/nesolva/localci/internal/store"
	"github.com/nesolva/localci/internal/suite"
)

// A retry of an affected run supersedes the run it retries (same heads), and the superseded run leaves its status
// to the run that replaces it. The retry must therefore report for itself, for the same diff, or the pull
// request's `(affected)` status stays pending for ever.
func TestRetryOfAnAffectedRunReportsItsOwnStatusAndKeepsTheBase(t *testing.T) {
	rg := newPullRig(t, "push: true", "", 1)
	rec := &planRecorder{}
	rg.runner.SetAffector(rec)

	if err := rg.d.Handle(rg.ctx, forge.Trigger{Kind: forge.KindPush, Repo: "acme/web", PR: 1, Branch: "feat", Head: rg.sha,
		Base: "main", Attempt: 1}); err != nil {
		t.Fatal(err)
	}
	runs, _ := rg.st.Runs(rg.ctx, 0)
	first, err := rg.runner.Wait(rg.ctx, runs[0].ID)
	if err != nil || first.State != store.StatePassed {
		t.Fatalf("first run = %+v, %v", first, err)
	}

	res, err := rg.srv.retrySuite(rg.ctx, first, requestedBy)
	if err != nil || len(res.Runs) != 1 {
		t.Fatalf("retry = %+v, %v", res, err)
	}
	retry := res.Runs[0].ID
	if _, err := rg.runner.Wait(rg.ctx, retry); err != nil {
		t.Fatal(err)
	}

	if got := rec.bases(); len(got) != 2 || got[1] != "main" {
		t.Fatalf("branches the runs diffed against = %v, want the retry to keep main", got)
	}
	own := func(p posted) bool { return p.st.TargetURL == "http://x/runs/"+retry }
	if last := waitSuccess(rg.fg, own); last.State != forge.StateSuccess {
		t.Fatalf("the retry's last status = %+v, want success: nothing reported for it", last)
	}
	for _, p := range rg.fg.statuses() {
		if own(p) && forge.Context(p.st.Suite) != "localci/e2e (affected)" {
			t.Fatalf("the retry posted as %q", forge.Context(p.st.Suite))
		}
	}

	// One that only explained the choice is repeated as that.
	id, err := rg.runner.Submit(suite.Request{Suite: "e2e", Affected: &suite.AffectedRequest{Base: "main", Explain: true}})
	if err != nil {
		t.Fatal(err)
	}
	explained, _ := rg.runner.Wait(rg.ctx, id)
	again, err := rg.srv.retrySuite(rg.ctx, explained, requestedBy)
	if err != nil {
		t.Fatal(err)
	}
	second, _ := rg.runner.Wait(rg.ctx, again.Runs[0].ID)
	if asked, ok := rg.runner.Asked(rg.ctx, second); !ok || asked.Affected == nil || !asked.Affected.Explain {
		t.Fatalf("the repeat of an explanation asks for %+v", asked.Affected)
	}
}
