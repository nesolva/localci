package suite

import (
	"context"
	"fmt"
	"maps"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nesolva/localci/internal/shard"
	"github.com/nesolva/localci/internal/store"
)

func numbered(prefix string, n int) []string {
	ids := make([]string, n)
	for i := range ids {
		ids[i] = fmt.Sprintf("%s%02d", prefix, i+1)
	}
	return ids
}

// drain hands batches to lanes as they get free, on a simulated clock in which each test takes took[id], and returns
// when each lane ended and what each was handed.
func drain(t *testing.T, p planner, lanes int, took map[string]time.Duration) (ends []time.Duration, got [][]string) {
	t.Helper()
	ends, got = make([]time.Duration, lanes), make([][]string, lanes)
	done := make([]bool, lanes)
	for {
		n := -1
		for i := range lanes {
			if !done[i] && (n < 0 || ends[i] < ends[n]) {
				n = i
			}
		}
		if n < 0 {
			return ends, got
		}
		w, err := p.Next(context.Background(), n+1)
		if err != nil || (!w.Done && len(w.Tests) == 0) {
			t.Fatalf("lane %d: %+v, %v", n+1, w, err)
		}
		done[n] = w.Done
		for _, id := range w.Tests {
			ends[n] += took[id]
			got[n] = append(got[n], id)
		}
		p.Release(n + 1)
	}
}

// The medians are wrong for half the tests, and a split made once from them puts that half on one lane: it ends four
// minutes after the other. Handed out in batches, the lanes end within one batch of each other.
func TestBatchesEverywhereEndsLanesWithinOneBatch(t *testing.T) {
	ids := make([]shard.TestID, 24)
	medians, took := map[shard.TestID]time.Duration{}, map[string]time.Duration{}
	for i, id := range numbered("t", 24) {
		ids[i], medians[shard.TestID(id)] = shard.TestID(id), 30*time.Second
	}
	fixed := shard.Plan(ids, medians, 2, nil)
	for lane, d := range []time.Duration{40 * time.Second, 20 * time.Second} {
		for _, id := range fixed.Shards[lane] {
			took[string(id)] = d
		}
	}

	ends, got := drain(t, newBatchPlanner(ids, medians, 2), 2, took)
	if spread := (ends[0] - ends[1]).Abs(); spread > 80*time.Second { // one batch: two tests of 40 s at most
		t.Errorf("the lanes ended at %v, %s apart", ends, spread)
	}
	if n := len(got[0]) + len(got[1]); n != len(ids) {
		t.Errorf("%d tests were handed out, want %d", n, len(ids))
	}
}

// A suite shorter than a batch per lane is still spread over the lanes: the first to ask does not take it all.
func TestBatchesEverywhereSharesAShortSuite(t *testing.T) {
	ids := []shard.TestID{"a", "b", "c", "d"} // nothing is known: 10 s each
	_, got := drain(t, newBatchPlanner(ids, nil, 2), 2, map[string]time.Duration{"a": 1, "b": 1, "c": 1, "d": 1})
	if len(got[0]) != 2 || len(got[1]) != 2 {
		t.Fatalf("the lanes were handed %v, want two tests each", got)
	}
}

// Whatever the tests, their durations (some unknown) and the order in which lanes ask or are released, every test is
// handed out exactly once, and a lane that was told it is done stays done.
func TestBatchesEverywhereHandsEveryTestOutOnce(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	for run := range 500 {
		tests, lanes := rng.IntN(60), 1+rng.IntN(8)
		ids := make([]shard.TestID, tests)
		medians := map[shard.TestID]time.Duration{}
		for i := range ids {
			ids[i] = shard.TestID(strconv.Itoa(i))
			if rng.IntN(4) > 0 {
				medians[ids[i]] = time.Duration(rng.IntN(200_000)) * time.Millisecond
			}
		}
		p := newBatchPlanner(ids, medians, lanes)
		handed := map[string]int{}
		done := map[int]bool{}
		for len(done) < lanes {
			lane := 1 + rng.IntN(lanes)
			if rng.IntN(3) == 0 {
				p.Release(lane)
				continue
			}
			w, err := p.Next(context.Background(), lane)
			if err != nil || (!w.Done && len(w.Tests) == 0) || (done[lane] && !w.Done) {
				t.Fatalf("run %d, lane %d: %+v, %v (done before: %v)", run, lane, w, err, done[lane])
			}
			if w.Done {
				done[lane] = true
			}
			for _, id := range w.Tests {
				handed[id]++
			}
		}
		for _, id := range ids {
			if handed[string(id)] != 1 {
				t.Fatalf("run %d (%d tests, %d lanes): test %s was handed out %d times", run, tests, lanes, id, handed[string(id)])
			}
		}
		if len(handed) != tests {
			t.Fatalf("run %d: %d ids handed out, want %d", run, len(handed), tests)
		}
	}
}

// invocations are the test commands the run started: the shard of each and how many tests it was given.
func (g *rig) invocations() (shards []string, tests int) {
	g.t.Helper()
	for _, l := range readLines(filepath.Join(g.shared, "shards.log")) {
		f := strings.Fields(l)
		if len(f) == 0 { // a command has made the file and not written its line yet
			continue
		}
		n, err := strconv.Atoi(f[len(f)-1])
		if err != nil {
			g.t.Fatalf("invocation %q", l)
		}
		shards, tests = append(shards, f[0]), tests+n
	}
	return shards, tests
}

// Under tenant isolation a lane runs batch after batch on one stack and in one tenant.
func TestBatchesEverywhereTenantLaneKeepsItsStackAndTenant(t *testing.T) {
	ids := numbered("pass", 8) // nothing is known, 80 s in all: more than one batch
	g := newRig(t, strings.Replace(fakeSuite(tenantKeys), "shards: 2", "shards: 1", 1), ids, 4)
	run := g.run(Request{Suite: "e2e", Heads: mainHead()})
	g.mustPass(run)

	if shards, tests := g.invocations(); !slices.Equal(shards, []string{"1", "1"}) || tests != len(ids) {
		t.Fatalf("test commands ran on shards %v with %d tests in all, want two batches of lane 1 holding %d", shards, tests, len(ids))
	}
	if flows := readLines(filepath.Join(g.shared, "tenant.log")); len(flows) != 1 {
		t.Errorf("the tenant flow ran %d times, want once: %v", len(flows), flows)
	}
	if stacks := pidsIn(filepath.Join(g.shared, "stack.pids")); len(stacks) != 1 {
		t.Errorf("%d stacks were started, want one", len(stacks))
	}
	all := g.attempts(run.ID)
	if len(all) != len(ids) || len(last(all)) != len(ids) {
		t.Errorf("stored %d attempts of %d tests, want each of %d once", len(all), len(last(all)), len(ids))
	}
	if !isFile(filepath.Join(g.data, "logs", run.ID, "shard-1.b2.ndjson")) {
		t.Error("the second batch has no report of its own (shard-1.b2.ndjson)")
	}
}

// Under shared-db a shard's tests were chosen together by what they write: they run in one command, however long.
func TestBatchesEverywhereLeaveSharedDBShardsWhole(t *testing.T) {
	ids := numbered("pass", 16) // 80 s for each of the two shards
	g := newRig(t, fakeSuite("    isolation: shared-db\n    writes: report\n"), ids, 4)
	for _, id := range ids {
		if err := g.st.PutWrites(context.Background(), store.WriteSet{Suite: "e2e", Test: id, Tables: []string{"t_" + id}}); err != nil {
			t.Fatal(err)
		}
	}
	g.mustPass(g.run(Request{Suite: "e2e", Heads: mainHead()}))
	if shards, tests := g.invocations(); len(shards) != 2 || tests != len(ids) {
		t.Fatalf("test commands ran on shards %v with %d tests, want one per shard", shards, tests)
	}
}

// A batch whose command crashes ends its lane and fails the run. The other lanes take the rest; with no lane left the
// tests never handed out are still in the run, as not run, and nothing runs twice. The lane's row shows the log of the
// batch that broke.
func TestBatchesEverywhereACrashedBatchFailsTheRunAndLosesNoTest(t *testing.T) {
	ids := slices.Concat(numbered("a", 6), []string{"crash"}, numbered("d", 9)) // batches: a01-a06, crash d01-d05, d06-d09
	for _, c := range []struct {
		name        string
		lanes       string
		passed      []string
		invocations int
	}{
		{"another lane is left", "shards: 2", slices.Concat(numbered("a", 6), numbered("d", 9)[5:]), 3},
		{"no lane is left", "shards: 1", numbered("a", 6), 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := newRig(t, strings.Replace(fakeSuite(""), "shards: 2", c.lanes, 1), ids, 4)
			run := g.run(Request{Suite: "e2e", Heads: mainHead()})
			if run.State != store.StateFailed || !strings.Contains(run.Reason, "exited with code 3") {
				t.Fatalf("run %s (%s), want failed with the crash", run.State, run.Reason)
			}
			all := g.attempts(run.ID)
			times := map[string]int{}
			for _, a := range all {
				times[a.Test]++
			}
			times["crash"]-- // it has the row of its begin and the one of its interruption
			if len(times) != len(ids) || slices.Max(slices.Collect(maps.Values(times))) != 1 {
				t.Fatalf("attempts by test %v, want each of %d once", times, len(ids))
			}
			for id, a := range last(all) {
				want := "interrupted"
				if slices.Contains(c.passed, id) {
					want = "passed"
				}
				if a.Status != want {
					t.Errorf("%s: %s, want %s", id, a.Status, want)
				}
			}
			if shards, _ := g.invocations(); len(shards) != c.invocations {
				t.Errorf("test commands ran on shards %v, want %d", shards, c.invocations)
			}
			rows, err := g.st.Shards(context.Background(), run.ID)
			if err != nil {
				t.Fatal(err)
			}
			broke := 0
			for _, sh := range rows {
				if sh.State != store.StateFailed {
					continue
				}
				broke++
				if log := strings.Join(readLines(sh.LogPath), "\n"); !strings.Contains(log, "crashing on purpose") {
					t.Errorf("shard %d's log %s is not the one of the batch that crashed: %q", sh.N, filepath.Base(sh.LogPath), log)
				}
			}
			if broke != 1 {
				t.Errorf("%d shards failed, want one: %+v", broke, rows)
			}
		})
	}
}
