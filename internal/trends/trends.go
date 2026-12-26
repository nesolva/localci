// Package trends reads the history of a suite: how long it takes and how flaky it is week by week, and the run it got
// slower at.
package trends

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	"github.com/nesolva/localci/internal/store"
)

// Week is the runs of the whole suite in one calendar week.
type Week struct {
	Start   int64 `json:"start"` // its Monday, unix ms
	Runs    int   `json:"runs"`
	Passed  int   `json:"passed"`
	UsualMS int64 `json:"usual_ms,omitempty"` // median of the runs that passed, 0 with none
	Flaky   int   `json:"flaky"`              // runs with at least one flaky test
}

// FlakyShare is the part of the week's runs that had a flaky test, 0 to 1.
func (w Week) FlakyShare() float64 {
	if w.Runs == 0 {
		return 0
	}
	return float64(w.Flaky) / float64(w.Runs)
}

// Change is a commit that is different between two runs.
type Change struct {
	Repo   string `json:"repo"`
	Branch string `json:"branch,omitempty"`
	From   string `json:"from"`
	To     string `json:"to"`
}

// Slowdown is where the suite got slower for good. The change is after run Before and at the latest in run Run, so
// Commits is what to look at; it is empty when both tested the same commits.
type Slowdown struct {
	Run     string   `json:"run"`
	Before  string   `json:"before"`
	When    int64    `json:"when"`
	WasMS   int64    `json:"was_ms"`
	IsMS    int64    `json:"is_ms"`
	Commits []Change `json:"commits,omitempty"`
}

// Suite is the history of one suite.
type Suite struct {
	Name     string    `json:"suite"`
	Weeks    []Week    `json:"weeks"` // oldest first, every week of the period
	Slowdown *Slowdown `json:"slowdown,omitempty"`
}

// MaxWeeks bounds how far back Of looks.
const MaxWeeks = 52

// Of reads the last weeks of a suite, the current one included.
func Of(ctx context.Context, st *store.Store, suite string, weeks int, now time.Time) (Suite, error) {
	out := Suite{Name: suite}
	first := monday(now).AddDate(0, 0, -7*(weeks-1))
	runs, err := st.SuiteHistory(ctx, suite, first.UnixMilli())
	if err != nil {
		return out, err
	}
	i := 0
	for n := range weeks {
		start, end := first.AddDate(0, 0, 7*n), first.AddDate(0, 0, 7*(n+1)).UnixMilli()
		w := Week{Start: start.UnixMilli()}
		var took []int64
		for ; i < len(runs) && runs[i].Created < end; i++ {
			w.Runs++
			if runs[i].Flaky > 0 {
				w.Flaky++
			}
			if runs[i].State == store.StatePassed {
				w.Passed++
				took = append(took, runs[i].Finished-runs[i].Started)
			}
		}
		w.UsualMS = median(took)
		out.Weeks = append(out.Weeks, w)
	}
	out.Slowdown = slowdown(runs)
	return out, nil
}

func monday(t time.Time) time.Time {
	y, m, d := t.Date()
	return time.Date(y, m, d-(int(t.Weekday())+6)%7, 0, 0, 0, 0, t.Location())
}

func median(v []int64) int64 {
	if len(v) == 0 {
		return 0
	}
	v = slices.Clone(v)
	slices.Sort(v)
	return (v[(len(v)-1)/2] + v[len(v)/2]) / 2
}

const (
	minSide = 3  // runs on each side of a change, so that one slow run is not one
	maxRuns = 80 // the newest ones are enough, and the search is quadratic
)

// slowdown splits the runs that passed where two medians describe their times best, and reports the split when the
// second is well above the first.
func slowdown(all []store.Past) *Slowdown {
	var runs []store.Past
	for _, r := range all {
		if r.State == store.StatePassed {
			runs = append(runs, r)
		}
	}
	runs = runs[max(len(runs)-maxRuns, 0):]
	took := make([]int64, len(runs))
	for i, r := range runs {
		took[i] = r.Finished - r.Started
	}
	at, best := 0, int64(0)
	for k := minSide; k <= len(took)-minSide; k++ {
		if off := spread(took[:k]) + spread(took[k:]); at == 0 || off < best {
			at, best = k, off
		}
	}
	if at == 0 {
		return nil
	}
	was, is := median(took[:at]), median(took[at:])
	if is*4 < was*5 || is-was < 2000 { // a quarter, and two seconds
		return nil
	}
	a, b := runs[at-1], runs[at]
	return &Slowdown{Run: b.ID, Before: a.ID, When: b.Created, WasMS: was, IsMS: is, Commits: changes(a.Heads, b.Heads)}
}

// spread is how far the values are from their median, added up.
func spread(v []int64) (sum int64) {
	m := median(v)
	for _, x := range v {
		sum += max(x-m, m-x)
	}
	return sum
}

func changes(from, to json.RawMessage) []Change {
	type head struct{ Repo, Branch, SHA string }
	var a, b []head
	json.Unmarshal(from, &a)
	json.Unmarshal(to, &b)
	var out []Change
	for _, h := range b {
		for _, o := range a {
			if o.Repo == h.Repo && o.SHA != h.SHA && o.SHA != "" && h.SHA != "" {
				out = append(out, Change{Repo: h.Repo, Branch: h.Branch, From: o.SHA, To: h.SHA})
			}
		}
	}
	return out
}
