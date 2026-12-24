package store

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
)

// The planned tests of a run are there from the start, queued; each keeps the moment it began, and those that never
// began are gone once the run ends, so a finished run counts only what ran.
func TestPlannedTestsAreQueuedUntilTheRunEnds(t *testing.T) {
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	putRun(t, s, "r", StateRunning, 1)
	if err := s.PlanTests(ctx, []Test{{Run: "r", Shard: 1, ID: "a", Title: "A"}, {Run: "r", Shard: 2, ID: "b", Title: "B"}}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutTest(ctx, Test{Run: "r", Shard: 1, ID: "a", Title: "A", Status: TestRunning, Started: 500}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutTest(ctx, Test{Run: "r", Shard: 1, ID: "a", Title: "A", Status: "passed", MS: 20}); err != nil {
		t.Fatal(err)
	}
	got, err := s.RunTests(ctx, "r")
	if err != nil || len(got) != 2 {
		t.Fatalf("tests = %+v, %v; want both planned tests", got, err)
	}
	if got[0].Status != "passed" || got[0].Started != 500 || got[1].Status != TestQueued || got[1].Started != 0 {
		t.Errorf("tests = %+v", got)
	}
	if err := s.SetRunOutcome(ctx, "r", StateCancelled, "", ""); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.RunTests(ctx, "r"); len(got) != 1 || got[0].ID != "a" {
		t.Errorf("after the run ended: %+v, want only what ran", got)
	}
}

func TestActiveAndRecentRuns(t *testing.T) {
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	for i, state := range []string{StatePassed, StateRunning, StateFailed, StateQueued, StatePreparing} {
		putRun(t, s, fmt.Sprint(i), state, int64(i+1))
	}
	ids := func(runs []Run, err error) (out []string) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range runs {
			out = append(out, r.ID)
		}
		return out
	}
	if got := ids(s.ActiveRuns(ctx)); !slices.Equal(got, []string{"1", "3", "4"}) {
		t.Errorf("active = %v, want the oldest first", got)
	}
	if got := ids(s.RecentRuns(ctx, 1, true)); !slices.Equal(got, []string{"2"}) {
		t.Errorf("last finished = %v", got)
	}
	if got := ids(s.RecentRuns(ctx, 2, false)); !slices.Equal(got, []string{"4", "3"}) {
		t.Errorf("last = %v", got)
	}
}

// Only passed runs with the same filter say how long a run takes: a failed one may have stopped early.
func TestUsualDurationComparesLikeWithLike(t *testing.T) {
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	put := func(id, state, filter string, ms int64) {
		t.Helper()
		if err := s.PutRun(ctx, Run{ID: id, Suite: "web", Kind: KindSuite, State: state, Filter: filter, Created: 1, Started: 1000, Finished: 1000 + ms}); err != nil {
			t.Fatal(err)
		}
	}
	put("a", StatePassed, "", 100)
	put("b", StatePassed, "", 300)
	put("c", StatePassed, "", 200)
	put("d", StateFailed, "", 9000)
	put("e", StatePassed, `--grep "pay"`, 10)
	if err := s.PutRun(ctx, Run{ID: "x", Suite: "web", Kind: KindSuite, State: StatePassed, Trigger: "explore", Created: 1, Started: 1000, Finished: 99_000}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		run  Run
		want int64
	}{
		{"an exploration", Run{ID: "x", Suite: "web", Kind: KindSuite, Trigger: "explore"}, 0},
		{"the whole suite", Run{Suite: "web", Kind: KindSuite}, 200},
		{"not itself", Run{ID: "a", Suite: "web", Kind: KindSuite}, 250},
		{"a filter of its own", Run{Suite: "web", Kind: KindSuite, Filter: `--grep "pay"`}, 10},
		{"never ran", Run{Suite: "api", Kind: KindSuite}, 0},
		{"affected", Run{Suite: "web", Kind: KindSuite, Affected: true}, 0},
	} {
		if got, err := s.UsualDuration(ctx, c.run); err != nil || got != c.want {
			t.Errorf("%s: %d, %v; want %d", c.name, got, err, c.want)
		}
	}
}
