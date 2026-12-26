package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nesolva/localci/internal/checks"
)

const headRefChecks = `name: CI
on: [pull_request]
jobs:
  unit:
    runs-on: ubuntu-latest
    steps:
      - run: echo tested
  release:
    if: startsWith(github.head_ref, 'release/')
    runs-on: ubuntu-latest
    steps:
      - run: echo releasing
  named:
    if: github.head_ref != ''
    runs-on: ubuntu-latest
    steps:
      - run: echo ${{ github.head_ref }}
`

func newHeadRefRig(t *testing.T) *checksRig {
	t.Helper()
	rg := newChecksRig(t)
	if err := os.WriteFile(filepath.Join(rg.src, ".github", "workflows", "ci.yml"), []byte(headRefChecks), 0o644); err != nil {
		t.Fatal(err)
	}
	rg.git("add", "-A")
	rg.git("commit", "-q", "-m", "head_ref")
	rg.head = rg.git("rev-parse", "HEAD")
	rg.git("update-ref", "refs/pull/1/head", rg.head)
	rg.git("remote", "add", "origin", "https://github.com/acme/web.git")
	return rg
}

// workingTreeChecks is `localci run --checks` in the rig's checkout. It returns the log of each run by check name,
// and the jobs that were skipped.
func (rg *checksRig) workingTreeChecks() (logs map[string]string, skipped map[string]string) {
	rg.t.Helper()
	res, err := rg.srv.submitChecks(rg.t.Context(), SubmitRequest{Checks: true, Dir: rg.src, Force: true})
	if err != nil {
		rg.t.Fatal(err)
	}
	rg.runner.Wait()
	logs, skipped = map[string]string{}, map[string]string{}
	for _, r := range res.Runs {
		run, err := rg.st.Run(rg.t.Context(), r.ID)
		if err != nil {
			rg.t.Fatal(err)
		}
		shards, err := rg.st.Shards(rg.t.Context(), r.ID)
		if err != nil || len(shards) != 1 {
			rg.t.Fatalf("shards of %s: %+v, %v", run.Suite, shards, err)
		}
		b, err := os.ReadFile(shards[0].LogPath)
		if err != nil {
			rg.t.Fatal(err)
		}
		logs[run.Suite] = string(b)
	}
	for _, s := range res.Skipped {
		skipped[s.Job] = s.Reason
	}
	return logs, skipped
}

func TestWorkingTreeChecksSeeTheBranchAsHeadRef(t *testing.T) {
	rg := newHeadRefRig(t)
	rg.git("checkout", "-q", "-b", "release/2.0")

	logs, skipped := rg.workingTreeChecks()

	if _, ok := logs["CI/release"]; !ok {
		t.Errorf("the job that wants a release/ head branch did not run (skipped %v)", skipped)
	}
	if !strings.Contains(logs["CI/named"], "release/2.0") {
		t.Errorf("log of named = %q, want the branch name in it", logs["CI/named"])
	}
}

// A detached HEAD has no branch: git's "HEAD" is not a name to plan with.
func TestWorkingTreeChecksOfADetachedHeadHaveNoHeadRef(t *testing.T) {
	rg := newHeadRefRig(t)
	rg.git("checkout", "-q", "--detach")

	logs, skipped := rg.workingTreeChecks()

	if _, ok := logs["CI/named"]; ok || !strings.Contains(skipped["named"], "github.head_ref") {
		t.Errorf("named ran=%v, skipped %v, want it skipped for want of github.head_ref", ok, skipped)
	}
}

// The branch of a checkout may be one a pull request's author named: it decides conditions and never becomes command
// text.
func TestWorkingTreeBranchNameStaysOutOfCommandText(t *testing.T) {
	rg := newHeadRefRig(t)
	const branch = "x;echo${IFS}injected"
	rg.git("checkout", "-q", "-b", branch)

	logs, skipped := rg.workingTreeChecks()

	log, ok := logs["CI/named"]
	if !ok {
		t.Fatalf("named did not run: its condition sees the real branch (skipped %v)", skipped)
	}
	if !strings.Contains(log, "github.head_ref has characters that are not safe in a command") || strings.Contains(log, branch) {
		t.Errorf("log of named = %q, want the expression left unresolved and the branch nowhere", log)
	}
}

// rowOf runs pull request 1 with a head branch and returns the run of the named check.
func (rg *checksRig) rowOf(check string) (id string) {
	rg.t.Helper()
	sub, err := rg.runner.Submit(rg.t.Context(), checks.Request{Repo: "acme/web", PR: 1, Base: "main", Head: rg.head,
		HeadBranch: "release/2.0", Trigger: "push"})
	if err != nil {
		rg.t.Fatal(err)
	}
	rg.runner.Wait()
	for _, s := range sub.Runs {
		if s.Name == check {
			return s.RunID
		}
	}
	rg.t.Fatalf("%s did not run: %+v", check, sub)
	return ""
}

func TestRetryCheckPlansWithTheRecordedHeadBranch(t *testing.T) {
	rg := newHeadRefRig(t)
	row, err := rg.st.Run(t.Context(), rg.rowOf("release"))
	if err != nil {
		t.Fatal(err)
	}

	res, err := rg.srv.retryCheck(t.Context(), row, requestedBy)

	if err != nil || len(res.Runs) != 1 {
		t.Fatalf("retry = %+v, %v; want the release check to run again", res, err)
	}
}

// A row stored without the head branch cannot get it back (its `branch` is the base): a job that depends on
// github.head_ref stays out, and the answer says why.
func TestRetryCheckOfARowWithoutAHeadBranch(t *testing.T) {
	rg := newHeadRefRig(t)
	row, err := rg.st.Run(t.Context(), rg.rowOf("release"))
	if err != nil {
		t.Fatal(err)
	}
	var heads []map[string]any
	if err := json.Unmarshal(row.Heads, &heads); err != nil || heads[0]["headBranch"] != "release/2.0" {
		t.Fatalf("heads = %s, %v; want a recorded head branch to remove", row.Heads, err)
	}
	delete(heads[0], "headBranch")
	row.Heads, _ = json.Marshal(heads)

	_, err = rg.srv.retryCheck(t.Context(), row, requestedBy)

	var he *httpError
	if !errors.As(err, &he) || he.status != http.StatusConflict {
		t.Fatalf("retry = %v, want a 409", err)
	}
	for _, want := range []string{"localci/CI/release", "head branch was not recorded", "new push"} {
		if !strings.Contains(he.msg, want) {
			t.Errorf("message %q does not say %q", he.msg, want)
		}
	}
}

// With the head branch on record, a check that is gone is the workflow's doing.
func TestRetryCheckOfACheckThatIsGone(t *testing.T) {
	rg := newHeadRefRig(t)
	row, err := rg.st.Run(t.Context(), rg.rowOf("unit"))
	if err != nil {
		t.Fatal(err)
	}
	row.Suite = "CI/gone"

	_, err = rg.srv.retryCheck(t.Context(), row, requestedBy)

	var he *httpError
	if !errors.As(err, &he) || he.status != http.StatusConflict || !strings.Contains(he.msg, "the workflow changed") ||
		strings.Contains(he.msg, "not recorded") {
		t.Fatalf("retry = %v, want a 409 that says the workflow changed", err)
	}
}
