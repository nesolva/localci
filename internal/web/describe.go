package web

import (
	"cmp"
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/nesolva/localci/internal/estimate"
	"github.com/nesolva/localci/internal/store"
)

// runLabel says which run a row or a card is about: its number, whose it is, and what it tests.
type runLabel struct {
	ID     string
	Suite  string
	Who    string // trigger and author: "manual · ana (claude-code)"
	What   string // "shop main@a1b2c3d + changes"
	Filter string // what narrowed it to some tests, as typed
	Dir    string // the checkout it tests, for the row's title
}

func label(run store.Run) runLabel {
	l := runLabel{ID: run.ID, Suite: run.Suite, Who: who(run.Trigger, run.RequestedBy), Filter: run.Filter}
	if run.Affected && run.Filter == "" {
		l.Filter = "only affected tests"
	}
	var heads []struct {
		Repo, Branch, SHA, Dir string
		PR                     int
		Dirty                  bool
	}
	_ = json.Unmarshal(run.Heads, &heads)
	var parts []string
	for _, h := range heads {
		at := h.SHA[:min(7, len(h.SHA))]
		if h.Branch != "" && h.Branch != "HEAD" {
			at = strings.TrimSuffix(h.Branch+"@"+at, "@")
		}
		s := strings.TrimSpace(path.Base(cmp.Or(h.Repo, h.Dir)) + " " + at)
		if h.PR > 0 && !strings.Contains(run.Trigger, fmt.Sprintf("#%d", h.PR)) {
			s += fmt.Sprintf(" (#%d)", h.PR)
		}
		if h.Dirty {
			s += " + changes"
		}
		parts = append(parts, s)
		l.Dir = cmp.Or(l.Dir, h.Dir)
	}
	l.What = strings.Join(parts, " · ")
	return l
}

// clock is what is known of an active run's time. ETA and Starts are moments, so the page counts down by itself.
type clock struct {
	Since   int64
	Elapsed string
	ETA     int64
	Left    string // "~14 s left"; "" when unknown
	Starts  int64
	StartIn string
	Usual   string
	Slow    bool // well past the usual time
}

func clockOf(run store.Run, e estimate.Estimate, now int64) clock {
	c := clock{Since: cmp.Or(run.Started, run.Created)}
	c.Elapsed = fmtMS(now - c.Since)
	if e.Left > 0 {
		c.ETA, c.Left = now+e.Left, leftText(e.Left)
	}
	if e.StartsIn > 0 {
		c.Starts, c.StartIn = now+e.StartsIn, about(e.StartsIn)
	}
	if e.Usual > 0 {
		c.Usual = fmtSpan(e.Usual)
		c.Slow = run.State != store.StateQueued && slow(now-c.Since, e.Usual)
	}
	return c
}

func slow(ms, usual int64) bool { return estimate.Slow(ms, usual) }

func leftText(ms int64) string {
	if ms < 1500 { // app.js says the same once its countdown gets here
		return "almost done"
	}
	return about(ms) + " left"
}

func about(ms int64) string { return "~" + fmtSpan(ms) }

// fmtSpan is a duration that is an estimate: whole seconds, for tenths would claim to know them.
func fmtSpan(ms int64) string {
	s := max((ms+500)/1000, 1)
	if s < 60 {
		return fmt.Sprintf("%d s", s)
	}
	return fmtMS(s * 1000)
}

// outcome is how a finished run ended, in the words of its row; bad when somebody has to look.
func outcome(run store.Run, failed int) (text string, bad bool) {
	switch {
	case run.State == store.StatePassed:
		return "", false
	case run.State != store.StateFailed:
		return run.State, false
	case run.Infra != "":
		return "infrastructure", true
	case run.Outcome == store.OutcomeTimeout:
		return "timed out", true
	case run.Outcome == store.OutcomeNoTests:
		return "no test matched", true
	case failed == 0:
		return "failed", true
	}
	return fmt.Sprintf("%d failed", failed), true
}

// progress is how far a run is, over all its tests and shard by shard.
type progress struct {
	Done, Total, Failed int
	Pct, FailPct        float64
	Shards              []shardBar
	Lanes               string // how many test processes are open and why no more, where their number moves
	SlowMode            bool
	Queued              int // tests that wait for whichever lane gets free first
}

type shardBar struct {
	N       int
	Name    string
	Done    int
	Total   int
	Pooled  bool // it takes its tests from the common queue: how many it will run is not known
	Failed  int
	Pct     float64
	FailPct float64
	Now     []nowTest
}

// nowTest is a test that is running.
type nowTest struct {
	ID, Title, File string
	Since           int64
	Elapsed         string
	Usual           string
	Slow            bool
}

func percent(n, of int) float64 {
	if of == 0 {
		return 0
	}
	return float64(n) * 100 / float64(of)
}

func progressOf(shards []store.Shard, w estimate.Work, now int64) progress {
	p := progress{Lanes: lanesText(w.Plan), SlowMode: w.Plan.Mode == "slow"}
	moves := w.Plan.Max > 0
	closed := map[int]bool{} // lanes that left: their numbers are never used again
	at := map[int]int{}
	bar := func(n int) *shardBar {
		i, ok := at[n]
		if !ok {
			i = len(p.Shards)
			at[n] = i
			b := shardBar{N: n, Name: fmt.Sprintf("Shard %d", n), Pooled: w.Plan.Queued(n) || moves && n != 0}
			if n == 0 {
				b.Name = "Serial"
			}
			p.Shards = append(p.Shards, b)
		}
		return &p.Shards[i]
	}
	for _, sh := range shards {
		switch {
		case moves && store.Terminal(sh.State):
			closed[sh.N] = true
		case sh.N != 0: // the serial group shows up once it has a test
			bar(sh.N)
		}
	}
	for _, t := range w.Tests {
		if t.Status == store.TestQueued && w.Plan.Queued(t.Shard) {
			p.Queued++
			continue
		}
		b := bar(t.Shard)
		b.Total++
		if isDone(t.Status) {
			b.Done++
		}
		if isFailed(t.Status) {
			b.Failed++
		}
		if lower(t.Status) == store.TestRunning {
			n := nowTest{ID: t.ID, Title: cmp.Or(t.Title, t.ID), File: t.File, Since: t.Started}
			if t.Started > 0 {
				n.Elapsed = fmtMS(now - t.Started)
			}
			if m := w.Medians[t.ID]; m > 0 {
				n.Usual, n.Slow = fmtMS(m), t.Started > 0 && slow(now-t.Started, m)
			}
			b.Now = append(b.Now, n)
		}
	}
	for i := range p.Shards {
		b := &p.Shards[i]
		b.Pct, b.FailPct = percent(b.Done-b.Failed, b.Total), percent(b.Failed, b.Total)
		p.Done, p.Total, p.Failed = p.Done+b.Done, p.Total+b.Total, p.Failed+b.Failed
	}
	p.Total += p.Queued
	p.Shards = slices.DeleteFunc(p.Shards, func(b shardBar) bool { return b.N != 0 && closed[b.N] })
	p.Pct, p.FailPct = percent(p.Done-p.Failed, p.Total), percent(p.Failed, p.Total)
	sortShards(p.Shards)
	return p
}

// lanesText is "2 of 16 lanes · load 19.0 is over 18.0", "" for a run whose number of lanes does not move.
func lanesText(p estimate.Plan) string {
	if p.Max == 0 || p.Lanes == 0 { // with none open what is left runs alone
		return ""
	}
	s := fmt.Sprintf("%d of %d lanes", p.Lanes, p.Max)
	if p.Why != "" {
		s += " · " + p.Why
	}
	return s
}

// slowTest is one line of "Slowest tests".
type slowTest struct {
	ID, Title, File string
	MS              string
	Usual           string
	Slow            bool
}

// who renders "trigger · by" without dangling separators.
func who(trigger, by string) string {
	parts := make([]string, 0, 2)
	for _, p := range []string{trigger, by} {
		if p = strings.TrimSpace(p); p != "" {
			parts = append(parts, p)
		}
	}
	return strings.Join(parts, " · ")
}

func (s *server) nowMS() int64 { return s.now().Round(time.Millisecond).UnixMilli() }
