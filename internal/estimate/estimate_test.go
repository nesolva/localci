package estimate

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/nesolva/localci/internal/store"
)

const now = 1_000_000

type bench struct {
	t  *testing.T
	st *store.Store
}

func newBench(t *testing.T) bench {
	st, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return bench{t, st}
}

func (b bench) must(err error) {
	b.t.Helper()
	if err != nil {
		b.t.Fatal(err)
	}
}

func (b bench) run(r store.Run) {
	b.t.Helper()
	if r.Kind == "" {
		r.Kind = store.KindSuite
	}
	b.must(b.st.PutRun(context.Background(), r))
}

func (b bench) test(run string, shard int, id, status string, started, ms, median int64) {
	b.t.Helper()
	b.must(b.st.PutTest(context.Background(), store.Test{Run: run, Shard: shard, ID: id, Status: status, Started: started, MS: ms}))
	if median > 0 {
		b.must(b.st.RecordDuration(context.Background(), id, median))
	}
}

func (b bench) all() map[string]Estimate {
	b.t.Helper()
	e, err := All(context.Background(), b.st, now)
	b.must(err)
	return e
}

func (b bench) history(suite string, ms int64) {
	b.run(store.Run{ID: "past-" + suite, Suite: suite, State: store.StatePassed, Created: 1, Started: 1000, Finished: 1000 + ms})
}

// What is left is the slowest shard and then the serial group, less what the running tests have already done.
func TestLeftIsTheSlowestShardAndThenTheSerialGroup(t *testing.T) {
	b := newBench(t)
	b.run(store.Run{ID: "r", Suite: "web", State: store.StateRunning, Created: now - 9000, Started: now - 9000})
	b.test("r", 1, "a", "passed", now-9000, 5000, 5000)
	b.test("r", 1, "b", store.TestRunning, now-1000, 0, 4000) // 3 s to go
	b.test("r", 1, "c", store.TestQueued, 0, 0, 2000)
	b.test("r", 2, "d", store.TestRunning, now-9000, 0, 4000) // past its time: any moment now
	b.test("r", 0, "s", store.TestQueued, 0, 0, 1000)
	if got := b.all()["r"]; got.Left != 6000 || got.StartsIn != 0 {
		t.Errorf("estimate = %+v, want 3 s + 2 s + the serial 1 s", got)
	}
}

func TestATestNeverMeasuredCountsAsTheMeanOfTheOthers(t *testing.T) {
	b := newBench(t)
	b.run(store.Run{ID: "r", Suite: "web", State: store.StateRunning, Created: now, Started: now})
	b.test("r", 1, "a", "passed", now-3000, 3000, 0)
	b.test("r", 1, "new", store.TestQueued, 0, 0, 0)
	if got := b.all()["r"]; got.Left != 3000 {
		t.Errorf("left = %d, want 3000", got.Left)
	}
}

// Each run of a suite waits for those ahead of it; another suite does not.
func TestAQueuedRunWaitsForTheRunsAheadOfIt(t *testing.T) {
	b := newBench(t)
	b.history("web", 10_000)
	b.run(store.Run{ID: "1", Suite: "web", State: store.StateRunning, Created: 10, Started: now - 4000})
	b.run(store.Run{ID: "2", Suite: "web", State: store.StateQueued, Created: 20})
	b.run(store.Run{ID: "3", Suite: "web", State: store.StateQueued, Created: 30, Filter: "never seen"})
	b.run(store.Run{ID: "4", Suite: "web", State: store.StateQueued, Created: 40})
	b.run(store.Run{ID: "5", Suite: "api", State: store.StateQueued, Created: 50})
	got := b.all()
	for id, want := range map[string]Estimate{
		"1": {Left: 6000, Usual: 10_000},
		"2": {Left: 16_000, StartsIn: 6000, Usual: 10_000},
		"3": {StartsIn: 16_000}, // when it starts is known, how long it takes is not
		"4": {Usual: 10_000},    // behind a run of unknown length
		"5": {},                 // nothing is known of its suite
	} {
		if got[id] != want {
			t.Errorf("run %s: %+v, want %+v", id, got[id], want)
		}
	}
}

// Late is not unknown: a run past its usual time says it is about to end.
func TestARunPastItsTimeIsStillKnown(t *testing.T) {
	b := newBench(t)
	b.history("web", 1000)
	b.run(store.Run{ID: "r", Suite: "web", State: store.StatePreparing, Created: 10, Started: now - 60_000})
	if got := b.all()["r"]; got.Left != 1 {
		t.Errorf("left = %d, want 1", got.Left)
	}
}

// A test that needed another attempt in half of the last runs adds half of what repeating it takes, and one that failed
// already adds all of it; the first repeat waits for a stack of its own.
func TestLeftCountsTheTestsThatWillBeRepeated(t *testing.T) {
	b := newBench(t)
	for id, flaky := range map[string]bool{"p1": true, "p2": false} {
		b.run(store.Run{ID: id, Suite: "web", State: store.StatePassed, Created: 1})
		b.test(id, 1, "f", "passed", 1, 1000, 0)
		if flaky {
			b.must(b.st.PutTest(context.Background(), store.Test{Run: id, Shard: 0, ID: "f", Status: "passed", Retry: 1, MS: 1000}))
		}
	}
	b.run(store.Run{ID: "r", Suite: "web", State: store.StateRunning, Created: 10, Started: now - 7000})
	b.test("r", 1, "a", "passed", now-3000, 3000, 3000) // the stack took 4 s
	b.test("r", 1, "f", store.TestQueued, 0, 0, 1000)
	if got := b.all()["r"].Left; got != 1000+1000+2000 {
		t.Errorf("left = %d, want the test, half of its two repeats and half a stack: 4000", got)
	}
	for _, status := range []string{"failed", "timedOut"} {
		b.test("r", 1, "f", status, now-1000, 1000, 0)
		if got := b.all()["r"].Left; got != 2000+4000 {
			t.Errorf("%s: left = %d, want two repeats and a stack: 6000", status, got)
		}
	}
}
