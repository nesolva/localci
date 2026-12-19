package suite

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/nesolva/localci/internal/memo"
	"github.com/nesolva/localci/internal/sched"
	"github.com/nesolva/localci/internal/shard"
	"github.com/nesolva/localci/internal/store"
)

// A lane is one shard number with its environment: its stack or the run's shared one, its tenant and its database. It
// runs the suite's test command once for each batch a planner hands it, so the work is split as lanes get free and not
// only once, when the run is planned. Memo's planner hands tests out in prefix order; batchPlanner is the plain one,
// for the tenant level and for the isolated level when memo has no plan. Under shared-db a shard is chosen by the
// tables its tests write, and a shard of a worker is sent whole: neither takes batches.

const (
	// batchLength is about how much test time, by the medians, one batch holds.
	batchLength = time.Minute
	// unknownTest stands for every test while no duration is known, as in shard.Plan.
	unknownTest = 10 * time.Second
)

// planner hands a run's tests to its lanes, each test once.
type planner interface {
	// Next waits for the lane's next batch; Done says there is none left for it.
	Next(ctx context.Context, lane int) (memo.Work, error)
	// Release ends the batch the lane has.
	Release(lane int)
}

// batchPlanner hands out tests longest first, in batches of about one batchLength.
type batchPlanner struct {
	mu    sync.Mutex
	queue []shard.TestID // not handed out yet
	took  map[shard.TestID]time.Duration
	size  time.Duration // what one batch holds
}

func newBatchPlanner(tests []shard.TestID, medians map[shard.TestID]time.Duration, lanes int) *batchPlanner {
	var known []time.Duration
	for _, id := range tests {
		if d := medians[id]; d > 0 {
			known = append(known, d)
		}
	}
	fill := unknownTest
	if len(known) > 0 {
		slices.Sort(known)
		fill = (known[(len(known)-1)/2] + known[len(known)/2]) / 2
	}
	p := &batchPlanner{queue: slices.Clone(tests), took: map[shard.TestID]time.Duration{}}
	var all time.Duration
	for _, id := range tests {
		d := medians[id]
		if d <= 0 {
			d = fill
		}
		p.took[id] = d
		all += d
	}
	slices.SortFunc(p.queue, func(a, b shard.TestID) int {
		return cmp.Or(cmp.Compare(p.took[b], p.took[a]), cmp.Compare(a, b))
	})
	// A suite shorter than a batch per lane is shared between the lanes: the first to ask would take it all.
	n := time.Duration(max(lanes, 1))
	p.size = min(batchLength, (all+n-1)/n)
	return p
}

// Next never waits. A test goes into the batch while at least half of it fits, so a batch is about p.size, and every
// batch holds at least one test.
func (p *batchPlanner) Next(ctx context.Context, _ int) (memo.Work, error) {
	if err := ctx.Err(); err != nil {
		return memo.Work{Done: true}, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	var n int
	var sum time.Duration
	for n < len(p.queue) && (n == 0 || sum+p.took[p.queue[n]]/2 <= p.size) {
		sum += p.took[p.queue[n]]
		n++
	}
	if n == 0 {
		return memo.Work{Done: true}, nil
	}
	batch := idStrings(p.queue[:n])
	p.queue = p.queue[n:]
	return memo.Work{Tests: batch}, nil
}

// Release does nothing: what was handed out is never handed out again, so the tests of a batch whose command crashed
// stay interrupted, as a crashed shard's do.
func (p *batchPlanner) Release(int) {}

// lanePlan says who hands the local lanes their batches, and the letter their files carry: memo's planner when it
// made a plan, else the plain one. nil keeps the shards of the layout as they are (the shared-db level).
func (ex *execution) lanePlan(medians map[shard.TestID]time.Duration) (planner, string) {
	if _, p := ex.memoState(); p != nil {
		return p, "m"
	}
	if iso := ex.iso; iso != nil && iso.tenant == "" {
		if iso.nShared > 0 || ex.suite.Isolation == shard.LevelSharedDB && (iso.pg != nil || iso.report) {
			return nil, ""
		}
	}
	var ids []shard.TestID
	for _, tids := range ex.layout.Shards[:ex.localShards] {
		ids = append(ids, tids...)
	}
	return newBatchPlanner(ids, medians, ex.localShards), "b"
}

// runLane runs lane n from start to teardown: one environment, and one test command per batch until there is none
// left or a batch breaks. The files of the batches after the first are tagged with letter and their number.
func (ex *execution) runLane(n int, plan planner, letter string) error {
	log := filepath.Join(ex.logDir, fmt.Sprintf("shard-%d.log", n))
	ex.putShard(n, store.StateRunning, log, sched.Cost{}, 0)
	e, err := ex.openEnv(ex.ctx, n, nil)
	if err != nil {
		plan.Release(n)
		ex.putShard(n, store.StateFailed, log, sched.Cost{}, 0)
		return fmt.Errorf("shard %d: %w", n, err)
	}
	defer e.close()
	var runErr error
	broke := "" // the log of the first batch that went wrong: the lane's row shows it
	cut := false
	for k := 1; runErr == nil; k++ {
		w, err := plan.Next(ex.ctx, n)
		if err != nil {
			cut = true // the run is stopping
			break
		}
		if w.Done {
			break
		}
		ex.mu.Lock()
		for _, id := range w.Tests {
			ex.envOf[id] = e
		}
		ex.mu.Unlock()
		tag := ""
		if k > 1 {
			tag = fmt.Sprintf(".%s%d", letter, k)
		}
		inv, err := e.invoke(ex.ctx, testIDs(w.Tests), modeParallel, tag)
		switch {
		case err != nil:
			runErr = err
		case inv.crashed:
			runErr = errors.New(crashReason(n, inv.res))
		}
		if broke == "" && (runErr != nil || ex.laneFailed(n)) {
			broke = filepath.Join(ex.logDir, fmt.Sprintf("shard-%d%s.log", n, tag))
		}
	}
	plan.Release(n)
	e.close()
	cost, cpu := e.cost()
	state := store.StatePassed
	if runErr != nil || cut || ex.laneFailed(n) {
		state = store.StateFailed
	}
	ex.putShard(n, state, cmp.Or(broke, log), cost, cpu)
	return runErr
}

// recordUnrun records as interrupted the tests of the local lanes that no test command was given. A lane that ends
// early leaves what it never took to the others; with none left those are still tests of the run that did not pass, as
// a crashed shard's are, and a rerun of what failed finds them.
func (ex *execution) recordUnrun() {
	failure, _ := json.Marshal(map[string]any{"step": "", "message": "the run ended before a shard ran this test"})
	for i, tids := range ex.layout.Shards[:ex.localShards] {
		for _, tid := range tids {
			id := string(tid)
			ex.mu.Lock()
			_, ran := ex.attempts[id]
			t := ex.tests[id]
			ex.mu.Unlock()
			if ran {
				continue
			}
			row := store.Test{Run: ex.id, Shard: i + 1, ID: id, File: t.File, Title: t.Title, Line: t.Line,
				Status: "interrupted", Failure: failure, Retry: ex.nextAttempt(id)}
			ex.mu.Lock()
			ex.results = append(ex.results, attempt{id: id, lane: row.Shard, mode: modeParallel, start: time.Now(), end: time.Now(), row: row})
			ex.mu.Unlock()
			ex.r.d.Store.PutTest(ex.bg, row)
		}
	}
}
