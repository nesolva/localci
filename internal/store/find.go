package store

import (
	"context"
	"strings"
)

// RunQuery picks runs out of the history. Every field that is set must match; text matches anywhere, in any case.
type RunQuery struct {
	Suite  string // exact
	State  string // a run state, or "active" for the ones that have not ended
	By     string // who asked for it
	Branch string // the branch of any of its heads
	Text   string // #id for one run, else its id, suite, filter, who asked, or a repository, branch or commit of it
	Seq    int64  // only runs an event newer than this one touched
	Since  int64  // only runs created at or after this time (unix ms), and the active ones
	Limit  int
	Offset int
}

// headsOf makes the heads column safe to walk: a row without any, or with text that is not JSON, has none.
const headsOf = `json_each(CASE WHEN json_valid(heads) THEN heads ELSE '[]' END)`

// FindRuns returns the runs q picks, newest first, and how many there are beyond its limit and offset.
func (s *Store) FindRuns(ctx context.Context, q RunQuery) ([]Run, int, error) {
	var where []string
	var args []any
	and := func(cond string, vals ...any) {
		where = append(where, cond)
		args = append(args, vals...)
	}
	active := []any{StateQueued, StatePreparing, StateRunning}
	if q.Suite != "" {
		and(`suite=?`, q.Suite)
	}
	switch q.State {
	case "":
	case "active":
		and(`state IN (?,?,?)`, active...)
	default:
		and(`state=?`, q.State)
	}
	if q.By != "" {
		and(`instr(lower(requested_by), lower(?))>0`, q.By)
	}
	if q.Branch != "" {
		and(`EXISTS (SELECT 1 FROM `+headsOf+` WHERE instr(lower(value->>'$.branch'), lower(?))>0)`, q.Branch)
	}
	if id, number := strings.CutPrefix(q.Text, "#"); number {
		and(`id=?`, id)
	} else if t := q.Text; t != "" {
		and(`(id=? OR instr(lower(suite||' '||filter||' '||requested_by), lower(?))>0 OR EXISTS (SELECT 1 FROM `+headsOf+`
			WHERE instr(lower(coalesce(value->>'$.repo','')||' '||coalesce(value->>'$.branch','')||' '||coalesce(value->>'$.sha','')), lower(?))>0))`,
			t, t, t)
	}
	if q.Seq > 0 {
		and(`id IN (SELECT DISTINCT run FROM events WHERE seq>?)`, q.Seq)
	}
	if q.Since > 0 {
		and(`(created>=? OR state IN (?,?,?))`, append([]any{q.Since}, active...)...)
	}
	from := ` FROM runs`
	if len(where) > 0 {
		from += ` WHERE ` + strings.Join(where, ` AND `)
	}
	var total int
	if err := s.r.QueryRowContext(ctx, `SELECT COUNT(*)`+from, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	limit := q.Limit
	if limit <= 0 {
		limit = -1
	}
	runs, err := queryAll(ctx, s.r, `SELECT `+runSelect+from+` ORDER BY created DESC, rowid DESC LIMIT ? OFFSET ?`,
		append(args, limit, q.Offset), scanRun)
	return runs, total, err
}

// Facets are the values a person can pick from to narrow the history, each list in alphabetical order.
type Facets struct{ Suites, By, Branches []string }

// maxFacet bounds each list: past it, typing is quicker than picking.
const maxFacet = 100

// RunFacets returns the suites, people and branches of the stored runs.
func (s *Store) RunFacets(ctx context.Context) (f Facets, err error) {
	list := func(q string) []string {
		if err != nil {
			return nil
		}
		var out []string
		out, err = queryAll(ctx, s.r, q+` ORDER BY 1 LIMIT ?`, []any{maxFacet}, func(sc scanner) (v string, err error) { return v, sc.Scan(&v) })
		return out
	}
	f.Suites = list(`SELECT DISTINCT suite FROM runs`)
	f.By = list(`SELECT DISTINCT requested_by FROM runs WHERE requested_by<>''`)
	f.Branches = list(`SELECT DISTINCT value->>'$.branch' FROM runs, ` + headsOf + ` WHERE coalesce(value->>'$.branch','') NOT IN ('','HEAD')`)
	return f, err
}

// Again is how often a test needed more than one attempt lately: 0 to 1, over the runs of the suite that had it.
// Tests that never did are absent. Runs of forks and those the infrastructure broke say nothing about a test.
func (s *Store) Again(ctx context.Context, suite string) (map[string]float64, error) {
	rows, err := s.r.QueryContext(ctx, `WITH last AS (SELECT id FROM runs WHERE suite=? AND kind=? AND fork=0 AND infra=''
			AND state IN (?,?) ORDER BY created DESC LIMIT 10),
		again AS (SELECT test, COUNT(DISTINCT run) AS n FROM tests WHERE retry>0 AND run IN (SELECT id FROM last) GROUP BY test)
		SELECT test, 1.0*n/(SELECT COUNT(*) FROM last JOIN tests t ON t.run=last.id AND t.test=again.test AND t.retry=0) FROM again`,
		suite, KindSuite, StatePassed, StateFailed)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]float64{}
	for rows.Next() {
		var test string
		var share *float64 // NULL when the first attempt left no row
		if err := rows.Scan(&test, &share); err != nil {
			return nil, err
		}
		out[test] = 1
		if share != nil {
			out[test] = min(*share, 1)
		}
	}
	return out, rows.Err()
}

// Past is one finished run of a whole suite, for its history. Flaky is how many of its tests were classed flaky.
type Past struct {
	Run
	Flaky int
}

// SuiteHistory returns the runs of every test of a suite created at or after since that passed or failed, oldest first.
// Partial runs, forks and runs the infrastructure broke are left out: their time says nothing about the suite's.
func (s *Store) SuiteHistory(ctx context.Context, suite string, since int64) ([]Past, error) {
	return queryAll(ctx, s.r, `SELECT `+runSelect+`, (SELECT COUNT(DISTINCT test) FROM tests WHERE run=runs.id AND class='flaky')
		FROM runs WHERE suite=? AND kind=? AND created>=? AND state IN (?,?) AND started>0 AND finished>started
			AND filter='' AND affected=0 AND fork=0 AND infra='' AND "trigger"<>'explore' ORDER BY created, rowid`,
		[]any{suite, KindSuite, since, StatePassed, StateFailed}, func(sc scanner) (Past, error) {
			var p Past
			r, err := scanRun(also{sc, &p.Flaky})
			p.Run = r
			return p, err
		})
}

// also scans one more column after those of the scanner it wraps.
type also struct {
	scanner
	last any
}

func (a also) Scan(dst ...any) error { return a.scanner.Scan(append(dst, a.last)...) }

// RunBefore is the last run older than r that passed or failed by its tests and was asked for the same: false when there
// is none.
func (s *Store) RunBefore(ctx context.Context, r Run) (Run, bool, error) {
	runs, err := queryAll(ctx, s.r, `SELECT `+runSelect+` FROM runs WHERE suite=? AND kind=? AND filter=? AND affected=0 AND infra=''
		AND outcome<>? AND state IN (?,?) AND (created<? OR (created=? AND rowid<(SELECT rowid FROM runs WHERE id=?)))
		AND EXISTS (SELECT 1 FROM tests WHERE run=runs.id) ORDER BY created DESC, rowid DESC LIMIT 1`,
		[]any{r.Suite, r.Kind, r.Filter, OutcomeTimeout, StatePassed, StateFailed, r.Created, r.Created, r.ID}, scanRun)
	if err != nil || len(runs) == 0 {
		return Run{}, false, err
	}
	return runs[0], true, nil
}

// SuiteNames returns the suites that have runs, in alphabetical order. Checks are not suites.
func (s *Store) SuiteNames(ctx context.Context) ([]string, error) {
	return queryAll(ctx, s.r, `SELECT DISTINCT suite FROM runs WHERE kind=? ORDER BY 1`, []any{KindSuite},
		func(sc scanner) (v string, err error) { return v, sc.Scan(&v) })
}
