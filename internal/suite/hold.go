package suite

import (
	"context"
	"encoding/json"

	"github.com/nesolva/localci/internal/store"
)

// Hold stops runs from starting while on: the ones that run go on, new ones wait in line. It is what lets a busy server
// restart for an update. From the first time on, Close leaves the runs that wait to the next server, held or not.
func (r *Runner) Hold(on bool) {
	r.mu.Lock()
	r.held, r.parks = on, r.parks || on
	var start []string
	for name, q := range r.queues {
		if !on && !q.working && len(q.waiting) > 0 {
			q.working = true
			start = append(start, name)
		}
	}
	r.mu.Unlock()
	for _, name := range start {
		r.wg.Add(1)
		go r.work(name)
	}
}

// Held reports whether runs are kept from starting.
func (r *Runner) Held() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.held
}

// Busy is how many runs have left the line and not finished.
func (r *Runner) Busy() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, q := range r.queues {
		if q.running != nil {
			n++
		}
	}
	return n
}

// asked is a Request as the store keeps it. An exploration is a function of this process, so it is never kept.
type asked struct {
	Heads       []Head           `json:"heads,omitempty"`
	Tests       Filter           `json:"tests"`
	Trigger     string           `json:"trigger,omitempty"`
	RequestedBy string           `json:"requested_by,omitempty"`
	Fork        bool             `json:"fork,omitempty"`
	Affected    *AffectedRequest `json:"affected,omitempty"`
	First       bool             `json:"first,omitempty"`
	Mode        string           `json:"mode,omitempty"`
	MaxShards   int              `json:"max_shards,omitempty"`
	// Passed is how often a parked run was passed already.
	Passed int `json:"passed,omitempty"`
}

// kept is req as the store keeps it, nil when it keeps nothing.
func kept(req Request, passed int) (json.RawMessage, error) {
	if req.Explore != nil {
		return nil, nil
	}
	return json.Marshal(asked{Heads: req.Heads, Tests: req.Tests, Trigger: req.Trigger, RequestedBy: req.RequestedBy, Fork: req.Fork,
		Affected: req.Affected, First: req.First, Mode: req.Mode, MaxShards: req.MaxShards, Passed: passed})
}

// park leaves a run that waits to the next server.
func (r *Runner) park(ctx context.Context, j *job) error {
	b, err := kept(j.req, j.passed)
	if err != nil {
		return err
	}
	if err := r.d.Store.PutRequest(ctx, j.id, b); err != nil {
		return err
	}
	return r.d.Store.Park(ctx, j.id)
}

func (r *Runner) asked(ctx context.Context, run store.Run) (Request, int, bool) {
	b, err := r.d.Store.Request(ctx, run.ID)
	var a asked
	if err != nil || b == nil || json.Unmarshal(b, &a) != nil {
		return Request{}, 0, false
	}
	return Request{Suite: run.Suite, Heads: a.Heads, Tests: a.Tests, Trigger: a.Trigger, RequestedBy: a.RequestedBy,
		Fork: a.Fork, Affected: a.Affected, First: a.First, Mode: a.Mode, MaxShards: a.MaxShards}, a.Passed, true
}

// Asked is what a stored run was asked for; false when that was not kept.
func (r *Runner) Asked(ctx context.Context, run store.Run) (Request, bool) {
	req, _, ok := r.asked(ctx, run)
	return req, ok
}

// Restored is a run that waited when the last server ended.
type Restored struct {
	ID string
	Request
}

// Restore puts the runs the last server parked back in line, in their order and under their ids, and returns them. A run
// whose suite is gone from the configuration is cancelled, and is among the dropped. Call it once, before anything else is
// submitted.
func (r *Runner) Restore(ctx context.Context) (back []Restored, dropped []store.Run, err error) {
	runs, err := r.d.Store.Parked(ctx)
	if err != nil {
		return nil, nil, err
	}
	if err := r.d.Store.Unpark(ctx); err != nil {
		return nil, nil, err
	}
	for _, run := range runs {
		req, passed, ok := r.asked(ctx, run)
		s := r.suites[run.Suite]
		if !ok || s == nil {
			run.Reason = "suite " + run.Suite + " is no longer configured"
			if s != nil {
				run.Reason = "what it was asked to run could not be read"
			}
			r.finishRun(run.ID, store.StateCancelled, run.Reason, "")
			dropped = append(dropped, run)
			continue
		}
		r.enqueue(s, &job{id: run.ID, req: req, rank: run.Rank, first: req.goesFirst(), passed: passed}, (*suiteQueue).append)
		back = append(back, Restored{run.ID, req})
	}
	return back, dropped, nil
}
