// Package estimate says how long the runs that have not finished still need. It reads only the store, so the API, the
// CLI and the dashboard give the same answer.
package estimate

import (
	"context"

	"github.com/nesolva/localci/internal/store"
)

// Estimate is what is known of a run's time, in milliseconds; a zero field is unknown.
type Estimate struct {
	// Left is until the run ends, its wait included. It is at least 1 while it is known, also for a run past its time.
	Left int64
	// StartsIn is the part of Left a queued run spends behind the runs of its suite ahead of it.
	StartsIn int64
	// Usual is how long runs like this one take: the median of the last ones that passed.
	Usual int64
}

// Work is the tests of a suite run that has begun, the median of each one measured and how often each needed another
// attempt lately: what its estimate came from, for a caller that shows them too.
type Work struct {
	Tests   []store.Test
	Medians map[string]int64
	Again   map[string]float64
}

// Slow says a time stands out from the usual one: by half, and by enough seconds for a person to care.
func Slow(ms, usual int64) bool { return usual > 0 && ms > usual*3/2 && ms-usual > 3000 }

// All estimates every active run, by id.
func All(ctx context.Context, st *store.Store, now int64) (map[string]Estimate, error) {
	runs, err := st.ActiveRuns(ctx)
	if err != nil {
		return nil, err
	}
	out, _, err := Of(ctx, st, runs, now)
	return out, err
}

// Of is All for active runs the caller has read already: all of them, oldest first, as ActiveRuns gives them.
func Of(ctx context.Context, st *store.Store, runs []store.Run, now int64) (map[string]Estimate, map[string]Work, error) {
	var err error
	work := map[string]Work{}
	out := make(map[string]Estimate, len(runs))
	// A suite runs one run at a time, oldest first (ActiveRuns' order): ahead is what those before still need, -1 once
	// one of them is unknown.
	ahead := map[string]int64{}
	for _, r := range runs {
		var e Estimate
		if e.Usual, err = st.UsualDuration(ctx, r); err != nil {
			return nil, nil, err
		}
		own := e.Usual
		if r.State != store.StateQueued {
			w := Work{}
			if r.Kind == store.KindSuite {
				if w, err = workOf(ctx, st, r); err != nil {
					return nil, nil, err
				}
				work[r.ID] = w
			}
			own = left(r, w, e.Usual, now)
		}
		switch {
		case r.Kind == store.KindSuite:
			before := ahead[r.Suite]
			if r.State == store.StateQueued && before > 0 {
				e.StartsIn = before
			}
			if own == 0 || before < 0 {
				ahead[r.Suite] = -1
			} else {
				e.Left = e.StartsIn + own
				ahead[r.Suite] = e.Left
			}
		case r.State != store.StateQueued: // checks run side by side: when a queued one starts is up to the machine
			e.Left = own
		}
		out[r.ID] = e
	}
	return out, work, nil
}

func workOf(ctx context.Context, st *store.Store, run store.Run) (w Work, err error) {
	if w.Tests, err = st.RunTests(ctx, run.ID); err != nil || len(w.Tests) == 0 {
		return w, err
	}
	ids := make([]string, len(w.Tests))
	for i, t := range w.Tests {
		ids[i] = t.ID
	}
	if w.Medians, err = st.MedianDurations(ctx, ids); err != nil {
		return w, err
	}
	w.Again, err = st.Again(ctx, run.Suite)
	return w, err
}

// left is what a run that has begun still needs: its slowest shard, then its serial group and the attempts it repeats
// alone, from the median of every test. A run with no tests to go by (a check, a suite that is still preparing) needs
// what is left of the usual time.
func left(r store.Run, w Work, usual, now int64) int64 {
	var ofUsual int64
	if usual > 0 {
		ofUsual = usual
		if r.Started > 0 {
			ofUsual = max(usual-(now-r.Started), 1)
		}
	}
	need, begun := byShard(w.Tests, w.Medians, now)
	if need == nil {
		return ofUsual
	}
	var parallel int64
	for n, ms := range need {
		if n != 0 {
			parallel = max(parallel, ms)
		}
	}
	total := parallel + need[0] + repeats(r, w, need[0] > 0)
	if !begun { // the stack is still starting: the usual time knows about that, the tests do not
		total = max(total, ofUsual)
	}
	return max(total, 1)
}

// repeats is what running failed tests again, alone, will add: the ones that failed already, and of the ones still to
// come as much as they needed lately. The first of them pays for a stack, unless the serial group brings one anyway.
func repeats(r store.Run, w Work, serial bool) int64 {
	var ms, none float64
	none = 1 // how likely it is that nothing is repeated
	var first int64
	for _, t := range w.Tests {
		if t.Started > 0 && (first == 0 || t.Started < first) {
			first = t.Started
		}
		if t.Shard == 0 {
			if t.Status == store.TestRunning || t.Retry > 0 {
				serial = true // its stack is up
			}
			continue
		}
		share, own := w.Again[t.ID], float64(w.Medians[t.ID])
		switch {
		case !Done(t.Status):
			// A test that passes alone is run once more, to be sure.
			ms += share * 2 * own
			none *= 1 - share
		case t.Retry == 0 && (t.Status == "failed" || t.Status == "timedout"):
			if share > 0 && own > 0 {
				ms += 2 * own
			} else {
				ms += float64(t.MS) // it will most likely fail the same way
			}
			none = 0
		}
	}
	if !serial && r.Started > 0 && first > r.Started {
		ms += (1 - none) * float64(first-r.Started) // as long as the shards' own stacks took
	}
	return int64(ms)
}

// byShard is what the unfinished tests of each shard need, and whether any test has begun. A test never measured counts
// as the mean of the ones known. nil when nothing is known of any test.
func byShard(tests []store.Test, medians map[string]int64, now int64) (need map[int]int64, begun bool) {
	var sum, n int64
	for _, t := range tests {
		d := medians[t.ID]
		if d == 0 && Done(t.Status) {
			d = t.MS
		}
		if d > 0 {
			sum += d
			n++
		}
	}
	if n == 0 {
		return nil, false
	}
	need = map[int]int64{}
	for _, t := range tests {
		if t.Status != store.TestQueued {
			begun = true
		}
		if Done(t.Status) {
			continue
		}
		d := medians[t.ID]
		if d == 0 {
			d = sum / n
		}
		if t.Started > 0 {
			d = max(d-(now-t.Started), 0)
		}
		need[t.Shard] += d
	}
	return need, begun
}

// Done reports whether a test with this status has ended.
func Done(status string) bool {
	return status != store.TestQueued && status != store.TestRunning && status != ""
}
