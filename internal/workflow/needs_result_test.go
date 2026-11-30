package workflow

import (
	"strings"
	"testing"
)

// needs.*.result in a condition is the results of the jobs the job needs, and
// contains() on it compares whole items, ignoring case.
func TestConditionReadsTheResultsOfAllNeeds(t *testing.T) {
	const wf = `on: pull_request
jobs:
  build:
    runs-on: x
    steps: [{run: echo build}]
  off:
    if: github.event_name == 'push'
    runs-on: x
    steps: [{run: echo off}]
  on-failure:
    needs: build
    if: always() && contains(needs.*.result, 'failure')
    runs-on: x
    steps: [{run: echo failed}]
  none-skipped:
    needs: build
    if: "!contains(needs.*.result, 'skipped')"
    runs-on: x
    steps: [{run: echo ok}]
  one-skipped:
    needs: [build, off]
    if: always() && !contains(needs.*.result, 'skipped')
    runs-on: x
    steps: [{run: echo ok}]
  has-skipped:
    needs: [build, off]
    if: always() && contains(needs.*.result, 'SKIPPED')
    runs-on: x
    steps: [{run: echo ok}]
  not-a-substring:
    needs: build
    if: contains(needs.*.result, 'succ')
    runs-on: x
    steps: [{run: echo ok}]
  no-needs:
    if: "!contains(needs.*.result, 'success')"
    runs-on: x
    steps: [{run: echo ok}]
  outputs:
    needs: build
    if: contains(needs.*.outputs.changed, 'true')
    runs-on: x
    steps: [{run: echo ok}]
  indexed:
    needs: build
    if: contains(needs.*.result[0], 'success')
    runs-on: x
    steps: [{run: echo ok}]
  compared:
    needs: build
    if: needs.*.result == ''
    runs-on: x
    steps: [{run: echo ok}]
  prefixed:
    needs: build
    if: startsWith(needs.*.result, '')
    runs-on: x
    steps: [{run: echo ok}]
`
	res := PlanWorkflows("0123abc", Event{Name: "pull_request", Repo: "acme/shop", Branch: "main"},
		map[string][]byte{".github/workflows/ci.yml": []byte(wf)})
	planned := map[string]bool{}
	for _, c := range res.Checks {
		planned[c.Job] = true
	}
	for _, job := range []string{"build", "none-skipped", "has-skipped", "no-needs"} {
		if !planned[job] {
			t.Errorf("%s is not planned (skips %+v)", job, res.Skipped)
		}
	}
	skips := map[string]Skip{}
	for _, s := range res.Skipped {
		skips[s.Job] = s
	}
	for _, job := range []string{"on-failure", "one-skipped", "not-a-substring"} {
		if s, ok := skips[job]; !ok || s.Undecided || !strings.HasSuffix(s.Reason, "is false") {
			t.Errorf("%s: skipped=%v %+v, want skipped because its if: is false", job, ok, s)
		}
	}
	for _, job := range []string{"outputs", "indexed", "compared", "prefixed"} {
		if s, ok := skips[job]; !ok || !s.Undecided {
			t.Errorf("%s: skipped=%v %+v, want it left undecided", job, ok, s)
		}
	}
}

// A need whose result is not known (here, jobs that need each other) leaves the
// whole list unknown: nothing is guessed.
func TestAllNeedsResultsStayUnknownWhenOneIs(t *testing.T) {
	const wf = `on: pull_request
jobs:
  a:
    needs: b
    runs-on: x
    steps: [{run: echo a}]
  b:
    needs: a
    if: "!contains(needs.*.result, 'failure')"
    runs-on: x
    steps: [{run: echo b}]
`
	res := PlanWorkflows("0123abc", Event{Name: "pull_request", Repo: "acme/shop", Branch: "main"},
		map[string][]byte{".github/workflows/ci.yml": []byte(wf)})
	for _, s := range res.Skipped {
		if s.Job == "b" && s.Undecided {
			return
		}
	}
	t.Errorf("b was decided: planned %+v, skipped %+v", res.Checks, res.Skipped)
}

// Step text reads needs.<id>.result, but needs.*.result is known only in a
// job's own if:, so in a step it stays unresolved, like the list itself and
// the list outside a job.
func TestAllNeedsResultsInText(t *testing.T) {
	const wf = `on: pull_request
env:
  TOP: ${{ contains(needs.*.result, 'failure') }}
jobs:
  build:
    runs-on: x
    steps: [{run: echo build}]
  report:
    needs: build
    runs-on: x
    steps:
      - run: echo ${{ needs.build.result }} ${{ contains(needs.*.result, 'success') }}
      - run: echo ${{ needs.*.result }}
`
	res := PlanWorkflows("0123abc", Event{Name: "pull_request", Repo: "acme/shop", Branch: "main"},
		map[string][]byte{".github/workflows/ci.yml": []byte(wf)})
	if len(res.Checks) != 2 {
		t.Fatalf("planned %+v, skipped %+v", res.Checks, res.Skipped)
	}
	c := res.Checks[1]
	if got := c.Steps[0].Run; got != "echo success ${{ contains(needs.*.result, 'success') }}" {
		t.Errorf("step 0: %q", got)
	}
	if got := c.Steps[1].Run; got != "echo ${{ needs.*.result }}" {
		t.Errorf("step 1: %q, want the list left unresolved", got)
	}
	if got := c.Env["TOP"]; !strings.Contains(got, "${{") {
		t.Errorf("TOP = %q, want it unresolved: a workflow has no needs", got)
	}
}

// A gate job reads its needs' results in a step's if:. They are not known when
// the plan is made, so the step stays and the check is marked unsupported:
// planning it away would make the gate pass over a failed need.
func TestGateStepOnNeedsResultsIsKept(t *testing.T) {
	const wf = `on: pull_request
jobs:
  test:
    runs-on: x
    steps: [{run: exit 1}]
  gate:
    needs: test
    if: always()
    runs-on: x
    steps:
      - if: contains(needs.*.result, 'failure')
        run: exit 1
      - run: echo ok
`
	res := PlanWorkflows("0123abc", Event{Name: "pull_request", Repo: "acme/shop", Branch: "main"},
		map[string][]byte{".github/workflows/ci.yml": []byte(wf)})
	var gate *Check
	for i := range res.Checks {
		if res.Checks[i].Job == "gate" {
			gate = &res.Checks[i]
		}
	}
	if gate == nil {
		t.Fatalf("gate is not planned: %+v", res.Skipped)
	}
	if len(gate.Steps) != 2 || gate.Steps[0].Run != "exit 1" {
		t.Errorf("steps %+v, want the failing step kept", gate.Steps)
	}
	if !strings.Contains(gate.Unsupported, "needs.*.result") {
		t.Errorf("Unsupported = %q, want it to name needs.*.result", gate.Unsupported)
	}
}
