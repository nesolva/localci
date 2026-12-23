// Package compare says what changed between two runs of a suite: which tests broke, which were fixed and which got slower
// or faster.
package compare

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	"github.com/nesolva/localci/internal/store"
)

// Test is one test in both runs. A status is "" where the test did not run.
type Test struct {
	ID     string `json:"test"`
	Title  string `json:"title"`
	File   string `json:"file"`
	Before string `json:"before,omitempty"` // its status in the older run
	After  string `json:"after,omitempty"`
	WasMS  int64  `json:"was_ms,omitempty"`
	IsMS   int64  `json:"is_ms,omitempty"`
}

// Result is what changed from run From to run To. The lists are ordered by what matters most: time by how much of it
// changed, the rest by file and title.
type Result struct {
	From, To store.Run
	Broke    []Test // passed before, fails now
	Fixed    []Test // failed before, passes now
	Failing  []Test // fails in both
	Slower   []Test // passes in both, and takes much longer
	Faster   []Test
	Added    []Test // only in To
	Gone     []Test // only in From
	Same     int    // tests with nothing to say
}

// ErrDifferent is returned for two runs whose tests cannot be told against each other.
type ErrDifferent struct{ From, To store.Run }

func (e ErrDifferent) Error() string {
	return fmt.Sprintf("run %s is of %s and run %s is of %s: compare two runs of the same suite", e.From.ID, e.From.Suite, e.To.ID, e.To.Suite)
}

// Runs compares two finished or running runs of one suite.
func Runs(ctx context.Context, st *store.Store, from, to store.Run) (Result, error) {
	res := Result{From: from, To: to}
	if from.Suite != to.Suite || from.Kind != to.Kind || from.Kind != store.KindSuite {
		return res, ErrDifferent{from, to}
	}
	was, err := st.RunTests(ctx, from.ID)
	if err != nil {
		return res, err
	}
	is, err := st.RunTests(ctx, to.ID)
	if err != nil {
		return res, err
	}
	before := make(map[string]store.Test, len(was))
	for _, t := range was {
		before[t.ID] = t
	}
	for _, t := range is {
		b, both := before[t.ID]
		delete(before, t.ID)
		c := Test{ID: t.ID, Title: cmp.Or(t.Title, t.ID), File: t.File, Before: b.Status, After: t.Status, WasMS: b.MS, IsMS: t.MS}
		switch {
		case !both:
			res.Added = append(res.Added, c)
		case failed(t.Status) && failed(b.Status):
			res.Failing = append(res.Failing, c)
		case failed(t.Status):
			res.Broke = append(res.Broke, c)
		case failed(b.Status) && t.Status == "passed":
			res.Fixed = append(res.Fixed, c)
		case t.Status == "passed" && b.Status == "passed" && much(b.MS, t.MS):
			res.Slower = append(res.Slower, c)
		case t.Status == "passed" && b.Status == "passed" && much(t.MS, b.MS):
			res.Faster = append(res.Faster, c)
		default:
			res.Same++
		}
	}
	for _, t := range before {
		res.Gone = append(res.Gone, Test{ID: t.ID, Title: cmp.Or(t.Title, t.ID), File: t.File, Before: t.Status, WasMS: t.MS})
	}
	for _, l := range [][]Test{res.Broke, res.Fixed, res.Failing, res.Added, res.Gone} {
		slices.SortFunc(l, func(a, b Test) int {
			return cmp.Or(cmp.Compare(a.File, b.File), cmp.Compare(a.Title, b.Title), cmp.Compare(a.ID, b.ID))
		})
	}
	slices.SortStableFunc(res.Slower, func(a, b Test) int { return cmp.Compare(b.IsMS-b.WasMS, a.IsMS-a.WasMS) })
	slices.SortStableFunc(res.Faster, func(a, b Test) int { return cmp.Compare(b.WasMS-b.IsMS, a.WasMS-a.IsMS) })
	return res, nil
}

// Previous is the run before r to compare it with: the last one that ended by itself and ran the same tests. False when
// there is none.
func Previous(ctx context.Context, st *store.Store, r store.Run) (store.Run, bool, error) {
	if r.Kind != store.KindSuite || r.Affected {
		return store.Run{}, false, nil
	}
	return st.RunBefore(ctx, r)
}

func failed(status string) bool {
	return status == "failed" || status == "timedout" || status == "interrupted"
}

// much says b is a lot longer than a: by a third, and by a second, for a test is measured once in each run.
func much(a, b int64) bool { return a > 0 && b > a*4/3 && b-a >= 1000 }
