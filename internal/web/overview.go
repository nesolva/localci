package web

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"slices"
	"strconv"

	"github.com/nesolva/localci/internal/estimate"
	"github.com/nesolva/localci/internal/store"
)

type overviewView struct {
	Page
	Running []runCard
	Queue   []queueRow
	Recent  []recentRow
}

type runCard struct {
	runLabel
	clock
	progress
	Preparing bool
	Waits     string // what holds it back before its shards start
}

type queueRow struct {
	runLabel
	clock
	Pos   int
	Waits string
}

type recentRow struct {
	runLabel
	State    string
	Bad      bool
	Outcome  string
	Reason   string
	Duration string
	Usual    string // set when the run took much longer than runs like it do
	Finished int64
}

// recentRuns is how many finished runs the overview lists.
const recentRuns = 15

func (s *server) overview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	v := overviewView{Page: Page{Title: "Overview", Nav: "overview", Live: true}}
	v.Seq = s.seq(ctx)
	if err := s.fillOverview(ctx, &v); err != nil {
		s.fail(w, r, err)
		return
	}
	if len(v.Running) > 0 { // the tab says how it goes while another one is open
		if c := v.Running[0]; c.Total > 0 {
			v.Title = fmt.Sprintf("%d/%d %s", c.Done, c.Total, c.Suite)
		}
	}
	s.render(w, http.StatusOK, "overview", v)
}

func (s *server) fillOverview(ctx context.Context, v *overviewView) error {
	now := s.nowMS()
	active, err := s.st.ActiveRuns(ctx)
	if err != nil {
		return err
	}
	left, work, err := estimate.Of(ctx, s.st, active, now)
	if err != nil {
		return err
	}
	var waits map[string]string
	if s.waits != nil && len(active) > 0 {
		waits = s.waits(active)
	}
	for _, run := range active { // the order the queue is served in
		c := clockOf(run, left[run.ID], now)
		c.Slow = c.Slow && waits[run.ID] == "" // it waits, it is not slow
		if run.State == store.StateQueued {
			v.Queue = append(v.Queue, queueRow{runLabel: label(run), clock: c, Pos: len(v.Queue) + 1, Waits: waits[run.ID]})
			continue
		}
		shards, err := s.st.Shards(ctx, run.ID)
		if err != nil {
			return err
		}
		v.Running = append(v.Running, runCard{runLabel: label(run), clock: c, progress: progressOf(shards, work[run.ID], now), Preparing: run.State == store.StatePreparing,
			Waits: waits[run.ID]})
	}
	// Longest-running first: that is the one a person is waiting on.
	slices.SortStableFunc(v.Running, func(a, b runCard) int { return cmp.Compare(a.Since, b.Since) })

	recent, err := s.st.RecentRuns(ctx, recentRuns, true)
	if err != nil {
		return err
	}
	v.Recent, err = s.rows(ctx, recent)
	return err
}

// rows is how finished runs show in a list. An active one among them says only its state.
func (s *server) rows(ctx context.Context, runs []store.Run) ([]recentRow, error) {
	var out []recentRow
	usual := map[string]int64{}
	for _, run := range runs {
		row := recentRow{runLabel: label(run), State: run.State, Finished: run.Finished}
		if run.Finished > 0 && run.Started > 0 {
			row.Duration = fmtMS(run.Finished - run.Started)
		}
		failed := 0
		if run.State == store.StateFailed {
			c, err := s.st.TestCounts(ctx, run.ID)
			if err != nil {
				return nil, err
			}
			failed = c.Failed
		}
		row.Outcome, row.Bad = outcome(run, failed)
		if run.State != store.StateFailed || failed == 0 {
			row.Reason = firstLine(cmp.Or(run.Infra, run.Reason))
		}
		if run.State == store.StatePassed && run.Started > 0 {
			like := run.Suite + "\x00" + run.Kind + "\x00" + run.Filter + "\x00" + strconv.FormatBool(run.Affected || run.Trigger == "explore")
			if _, ok := usual[like]; !ok {
				u, err := s.st.UsualDuration(ctx, run)
				if err != nil {
					return nil, err
				}
				usual[like] = u
			}
			if slow(run.Finished-run.Started, usual[like]) {
				row.Usual = fmtSpan(usual[like])
			}
		}
		out = append(out, row)
	}
	return out, nil
}

// sortShards orders the shards by number, the serial group last: it runs after them.
func sortShards(bs []shardBar) {
	slices.SortFunc(bs, func(a, b shardBar) int {
		if (a.N == 0) != (b.N == 0) {
			return cmp.Compare(b.N, a.N)
		}
		return cmp.Compare(a.N, b.N)
	})
}
