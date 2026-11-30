package workflow

import "testing"

// An object is truthy, as on GitHub, also one with no text form (an alias that points back into itself).
func TestAnObjectWithoutATextFormIsTruthy(t *testing.T) {
	const wf = `on: pull_request
jobs:
  loop:
    runs-on: x
    strategy:
      matrix:
        cfg: [&x {a: *x}]
    if: matrix.cfg
    steps: [{run: echo loop}]
`
	res := PlanWorkflows("0123abc", Event{Name: "pull_request", Repo: "acme/shop", Branch: "main"},
		map[string][]byte{".github/workflows/ci.yml": []byte(wf)})
	if len(res.Checks) != 1 {
		t.Errorf("planned %+v, skipped %+v, want the job", res.Checks, res.Skipped)
	}
}
