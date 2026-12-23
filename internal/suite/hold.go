package suite

import (
	"context"
	"encoding/json"

	"github.com/nesolva/localci/internal/store"
)

// Hold stops runs from starting while on: the ones that run go on, new ones wait in line. It is what lets a busy server
// restart for an update.
func (r *Runner) Hold(on bool) {
	r.mu.Lock()
	r.held = on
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
}

func (r *Runner) keepRequest(ctx context.Context, id string, req Request) error {
	if req.Explore != nil {
		return nil
	}
	b, err := json.Marshal(asked{req.Heads, req.Tests, req.Trigger, req.RequestedBy, req.Fork, req.Affected, req.First})
	if err != nil {
		return err
	}
	return r.d.Store.PutRequest(ctx, id, b)
}

// Asked is what a stored run was asked for; false when that was not kept.
func (r *Runner) Asked(ctx context.Context, run store.Run) (Request, bool) {
	b, err := r.d.Store.Request(ctx, run.ID)
	var a asked
	if err != nil || b == nil || json.Unmarshal(b, &a) != nil {
		return Request{}, false
	}
	return Request{Suite: run.Suite, Heads: a.Heads, Tests: a.Tests, Trigger: a.Trigger, RequestedBy: a.RequestedBy,
		Fork: a.Fork, Affected: a.Affected, First: a.First}, true
}

// Restored is a run that waited when the last server ended.
type Restored struct {
	ID string
	Request
}

// Restore puts the runs the last server parked back in line, in their order and under their ids, and returns them. A run
// whose suite is gone from the configuration is cancelled. Call it once, before anything else is submitted.
func (r *Runner) Restore(ctx context.Context) ([]Restored, error) {
	runs, err := r.d.Store.Parked(ctx)
	if err != nil {
		return nil, err
	}
	if err := r.d.Store.Unpark(ctx); err != nil {
		return nil, err
	}
	var out []Restored
	for _, run := range runs {
		req, ok := r.Asked(ctx, run)
		s := r.suites[run.Suite]
		if !ok || s == nil {
			r.finishRun(run.ID, store.StateCancelled, "suite "+run.Suite+" is no longer configured", "")
			continue
		}
		r.enqueue(s, run.ID, req, run.Rank, false) // the line is in order already
		out = append(out, Restored{run.ID, req})
	}
	return out, nil
}
