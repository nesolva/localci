package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"strings"
)

// ErrNotFound is returned when a run does not exist.
var ErrNotFound = errors.New("store: not found")

const runCols = `id, suite, kind, heads, "trigger", requested_by, state, reason, created, started, finished, fork, affected, infra, outcome, filter, rank`

// runSelect is what scanRun reads: runCols and the figures that only SetRunStack writes.
const runSelect = runCols + `, stack_cpu, stack_mem`

type scanner interface{ Scan(...any) error }

// queryAll runs q and reads every row with scan. With no rows the slice is nil.
func queryAll[T any](ctx context.Context, db *sql.DB, q string, args []any, scan func(scanner) (T, error)) ([]T, error) {
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []T
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func scanRun(sc scanner) (Run, error) {
	var r Run
	var heads sql.NullString
	err := sc.Scan(&r.ID, &r.Suite, &r.Kind, &heads, &r.Trigger, &r.RequestedBy, &r.State, &r.Reason,
		&r.Created, &r.Started, &r.Finished, &r.Fork, &r.Affected, &r.Infra, &r.Outcome, &r.Filter, &r.Rank, &r.StackCPU, &r.StackMem)
	if heads.Valid {
		r.Heads = []byte(heads.String)
	}
	return r, err
}

// PutRun inserts or replaces a run (Created defaults to now), then applies the retention policy.
func (s *Store) PutRun(ctx context.Context, r Run) error { return s.PutAsked(ctx, r, nil) }

// PutAsked is PutRun that also keeps what the run was asked for (see PutRequest): both, or neither.
func (s *Store) PutAsked(ctx context.Context, r Run, request json.RawMessage) error {
	if r.Created == 0 {
		r.Created = nowMS()
	}
	if r.Rank == 0 {
		r.Rank = float64(r.Created)
	}
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO runs(`+runCols+`) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(id) DO UPDATE SET suite=excluded.suite, kind=excluded.kind, heads=excluded.heads,
			"trigger"=excluded."trigger", requested_by=excluded.requested_by, state=excluded.state,
			reason=excluded.reason, created=excluded.created, started=excluded.started, finished=excluded.finished,
			fork=excluded.fork, affected=excluded.affected, infra=excluded.infra, outcome=excluded.outcome, filter=excluded.filter`,
			r.ID, r.Suite, r.Kind, nullJSON(r.Heads), r.Trigger, r.RequestedBy, r.State, r.Reason,
			r.Created, r.Started, r.Finished, r.Fork, r.Affected, r.Infra, r.Outcome, r.Filter, r.Rank)
		if err != nil || request == nil {
			return err
		}
		return putRequest(ctx, tx, r.ID, request)
	})
	if err != nil {
		return err
	}
	return s.pruneIfOver(ctx)
}

// SetRunState moves a run to state. started/finished are stamped with now the first time the run reaches
// running / a terminal state.
func (s *Store) SetRunState(ctx context.Context, id, state, reason string) error {
	return s.SetRunOutcome(ctx, id, state, reason, "")
}

// SetRunOutcome is SetRunState with the run's outcome code (see Run.Outcome). One update writes both, so whoever
// sees the final state sees the code too.
func (s *Store) SetRunOutcome(ctx context.Context, id, state, reason, outcome string) error {
	now := nowMS()
	return s.inTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE runs SET state=?, reason=?, outcome=?,
			started = CASE WHEN ?=? AND started=0 THEN ? ELSE started END,
			finished = CASE WHEN ? AND finished=0 THEN ? ELSE finished END WHERE id=?`,
			state, reason, outcome, state, StateRunning, now, Terminal(state), now, id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		if Terminal(state) { // what was planned and never began did not run
			_, err = tx.ExecContext(ctx, `DELETE FROM tests WHERE run=? AND status=?`, id, TestQueued)
		}
		return err
	})
}

// SetRunInfra records why a run is an infrastructure failure. The first reason stays: it reports whether it was
// the one that set it.
func (s *Store) SetRunInfra(ctx context.Context, id, infra string) (bool, error) {
	res, err := s.w.ExecContext(ctx, `UPDATE runs SET infra=? WHERE id=? AND infra=''`, infra, id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// SetRunStack records what the run's shared stack cost: cpu in cores, mem in bytes.
func (s *Store) SetRunStack(ctx context.Context, id string, cpu float64, mem int64) error {
	_, err := s.w.ExecContext(ctx, `UPDATE runs SET stack_cpu=?, stack_mem=? WHERE id=?`, cpu, mem, id)
	return err
}

// Run returns one run, or ErrNotFound.
func (s *Store) Run(ctx context.Context, id string) (Run, error) {
	r, err := scanRun(s.r.QueryRowContext(ctx, `SELECT `+runSelect+` FROM runs WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Run{}, ErrNotFound
	}
	return r, err
}

// Runs returns the runs touched by an event with seq > since, newest first; since <= 0 returns every run.
func (s *Store) Runs(ctx context.Context, since int64) ([]Run, error) {
	q := `SELECT ` + runSelect + ` FROM runs`
	args := []any{}
	if since > 0 {
		q += ` WHERE id IN (SELECT DISTINCT run FROM events WHERE seq > ?)`
		args = append(args, since)
	}
	return queryAll(ctx, s.r, q+` ORDER BY created DESC, rowid DESC`, args, scanRun)
}

// ActiveRuns returns the runs that are queued, preparing or running, in the order they get their turn. It costs the same
// however long the history is.
func (s *Store) ActiveRuns(ctx context.Context) ([]Run, error) {
	return queryAll(ctx, s.r, `SELECT `+runSelect+` FROM runs WHERE state IN (?,?,?) ORDER BY rank, created, rowid`,
		[]any{StateQueued, StatePreparing, StateRunning}, scanRun)
}

// RecentRuns returns the newest `limit` runs, newest first, finished ones only when finished is set.
func (s *Store) RecentRuns(ctx context.Context, limit int, finished bool) ([]Run, error) {
	q, args := `SELECT `+runSelect+` FROM runs`, []any{}
	if finished {
		q += ` WHERE state NOT IN (?,?,?)`
		args = append(args, StateQueued, StatePreparing, StateRunning)
	}
	return queryAll(ctx, s.r, q+` ORDER BY created DESC, rowid DESC LIMIT ?`, append(args, limit), scanRun)
}

// UsualDuration is the median time (ms) the last 10 passed runs like r took: the same suite or check with the same
// filter. 0 when there is none, for an affected run, whose tests depend on its diff, and for an exploration, which runs no
// tests; explorations do not count for the others either.
func (s *Store) UsualDuration(ctx context.Context, r Run) (int64, error) {
	if r.Affected || r.Trigger == "explore" {
		return 0, nil
	}
	ds, err := queryAll(ctx, s.r, `SELECT finished-started FROM runs WHERE suite=? AND kind=? AND filter=? AND affected=0
		AND "trigger"<>'explore' AND state=? AND started>0 AND finished>started AND id<>? ORDER BY created DESC LIMIT 10`,
		[]any{r.Suite, r.Kind, r.Filter, StatePassed, r.ID}, func(sc scanner) (d int64, err error) { return d, sc.Scan(&d) })
	if err != nil || len(ds) == 0 {
		return 0, err
	}
	slices.Sort(ds)
	return (ds[(len(ds)-1)/2] + ds[len(ds)/2]) / 2, nil
}

// RecoverStale marks runs a crash left preparing or running as queued again and returns them. Call it once at
// start-up, before anything schedules.
func (s *Store) RecoverStale(ctx context.Context) ([]Run, error) {
	var out []Run
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT `+runSelect+` FROM runs WHERE state IN (?,?) ORDER BY created, rowid`,
			StatePreparing, StateRunning)
		if err != nil {
			return err
		}
		for rows.Next() {
			r, err := scanRun(rows)
			if err != nil {
				rows.Close()
				return err
			}
			r.State = StateQueued
			out = append(out, r)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		// A requeued run starts over: it may not use a shared stack this time.
		_, err = tx.ExecContext(ctx, `UPDATE runs SET state=?, started=0, stack_cpu=0, stack_mem=0 WHERE state IN (?,?)`,
			StateQueued, StatePreparing, StateRunning)
		return err
	})
	return out, err
}

// PutShard inserts or replaces a shard.
func (s *Store) PutShard(ctx context.Context, sh Shard) error {
	_, err := s.w.ExecContext(ctx, `INSERT INTO shards(run,n,state,worker,log_path,cost_cpu,cost_mem) VALUES(?,?,?,?,?,?,?)
		ON CONFLICT(run,n) DO UPDATE SET state=excluded.state, worker=excluded.worker, log_path=excluded.log_path,
		cost_cpu=excluded.cost_cpu, cost_mem=excluded.cost_mem`,
		sh.Run, sh.N, sh.State, sh.Worker, sh.LogPath, sh.CostCPU, sh.CostMem)
	return err
}

// Shards returns a run's shards in order.
func (s *Store) Shards(ctx context.Context, run string) ([]Shard, error) {
	return queryAll(ctx, s.r, `SELECT run,n,state,worker,log_path,cost_cpu,cost_mem FROM shards WHERE run=? ORDER BY n`,
		[]any{run}, func(sc scanner) (sh Shard, err error) {
			err = sc.Scan(&sh.Run, &sh.N, &sh.State, &sh.Worker, &sh.LogPath, &sh.CostCPU, &sh.CostMem)
			return sh, err
		})
}

// PlanTests records the tests a run is about to start as queued on their shards, so a reader knows what is still to
// come. A row left by an earlier life of the run starts over.
func (s *Store) PlanTests(ctx context.Context, tests []Test) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		st, err := tx.PrepareContext(ctx, `INSERT INTO tests(run,shard,test,file,title,line,status) VALUES(?,?,?,?,?,?,?)
			ON CONFLICT(run,test,retry) DO UPDATE SET shard=excluded.shard, status=excluded.status, ms=0, started=0,
			failure=NULL, class='', evidence=NULL`)
		if err != nil {
			return err
		}
		defer st.Close()
		for _, t := range tests {
			if _, err := st.ExecContext(ctx, t.Run, t.Shard, t.ID, t.File, t.Title, t.Line, TestQueued); err != nil {
				return err
			}
		}
		return nil
	})
}

// PutTest inserts or replaces one attempt of a test (keyed by run, test id and retry). Started stays as it was when t
// does not say it.
func (s *Store) PutTest(ctx context.Context, t Test) error {
	_, err := s.w.ExecContext(ctx, `INSERT INTO tests(run,shard,test,file,title,line,status,ms,retry,failure,class,evidence,started)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(run,test,retry) DO UPDATE SET shard=excluded.shard, file=excluded.file, title=excluded.title,
		line=excluded.line, status=excluded.status, ms=excluded.ms, failure=excluded.failure, class=excluded.class,
		evidence=excluded.evidence, started=CASE WHEN excluded.started>0 THEN excluded.started ELSE started END`,
		t.Run, t.Shard, t.ID, t.File, t.Title, t.Line, t.Status, t.MS, t.Retry, nullJSON(t.Failure), t.Class,
		nullJSON(t.Evidence), t.Started)
	return err
}

// Failures returns the tests whose last attempt in the run did not pass (a test that passed on a retry is not one).
func (s *Store) Failures(ctx context.Context, run string) ([]Test, error) {
	return queryAll(ctx, s.r, `SELECT `+testCols+`
		FROM tests t WHERE run=? AND status IN ('failed','timedOut','interrupted')
		AND NOT EXISTS (SELECT 1 FROM tests t2 WHERE t2.run=t.run AND t2.test=t.test AND t2.retry>t.retry)
		ORDER BY shard, rowid`, []any{run}, scanTest)
}

// PutStep inserts or replaces a step (typically at step.begin, with OK nil).
func (s *Store) PutStep(ctx context.Context, st Step) error {
	_, err := s.w.ExecContext(ctx, `INSERT INTO steps(run,test,step,parent,title,kind,start,ms,ok) VALUES(?,?,?,?,?,?,?,?,?)
		ON CONFLICT(run,test,step) DO UPDATE SET parent=excluded.parent, title=excluded.title, kind=excluded.kind,
		start=excluded.start, ms=excluded.ms, ok=excluded.ok`,
		st.Run, st.Test, st.ID, st.Parent, st.Title, st.Kind, st.Start, st.MS, nullBool(st.OK))
	return err
}

// EndStep records the duration and outcome of a step already stored.
func (s *Store) EndStep(ctx context.Context, run, test, step string, ms int64, ok bool) error {
	_, err := s.w.ExecContext(ctx, `UPDATE steps SET ms=?, ok=? WHERE run=? AND test=? AND step=?`,
		ms, nullBool(&ok), run, test, step)
	return err
}

func nullBool(b *bool) any {
	if b == nil {
		return nil
	}
	if *b {
		return 1
	}
	return 0
}

// PutArtifact records a file a test produced; the same file is stored once.
func (s *Store) PutArtifact(ctx context.Context, a Artifact) error {
	_, err := s.w.ExecContext(ctx, `INSERT OR IGNORE INTO artifacts(run,test,kind,path) VALUES(?,?,?,?)`,
		a.Run, a.Test, a.Kind, a.Path)
	return err
}

// Artifacts returns a run's artifacts in the order they were recorded.
func (s *Store) Artifacts(ctx context.Context, run string) ([]Artifact, error) {
	return queryAll(ctx, s.r, `SELECT run,test,kind,path FROM artifacts WHERE run=? ORDER BY id`,
		[]any{run}, func(sc scanner) (a Artifact, err error) {
			err = sc.Scan(&a.Run, &a.Test, &a.Kind, &a.Path)
			return a, err
		})
}

// Timeline returns the run's steps grouped by shard lane (ascending), each lane in start order. Offsets are
// relative to the run's start, or to its earliest step when the run has none.
func (s *Store) Timeline(ctx context.Context, run string) ([]Lane, error) {
	rows, err := s.r.QueryContext(ctx, `SELECT COALESCE((SELECT t.shard FROM tests t WHERE t.run=s.run AND t.test=s.test
			ORDER BY t.retry DESC LIMIT 1), 0), s.test, s.step, s.parent, s.title, s.kind, s.start, s.ms, s.ok
		FROM steps s WHERE s.run=? ORDER BY s.start, s.rowid`, run)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type row struct {
		shard int
		start int64
		st    TimelineStep
	}
	var all []row
	for rows.Next() {
		var r row
		var ok sql.NullBool
		if err := rows.Scan(&r.shard, &r.st.Test, &r.st.ID, &r.st.Parent, &r.st.Title, &r.st.Kind, &r.start,
			&r.st.MS, &ok); err != nil {
			return nil, err
		}
		if ok.Valid {
			v := ok.Bool
			r.st.OK = &v
		}
		all = append(all, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(all) == 0 {
		return nil, nil
	}
	base := all[0].start // rows are ordered by start
	var started int64
	if err := s.r.QueryRowContext(ctx, `SELECT started FROM runs WHERE id=?`, run).Scan(&started); err == nil &&
		started > 0 && started < base {
		base = started
	}
	byShard := map[int]*Lane{}
	for _, r := range all {
		l := byShard[r.shard]
		if l == nil {
			l = &Lane{Shard: r.shard}
			byShard[r.shard] = l
		}
		r.st.Offset = r.start - base
		l.Steps = append(l.Steps, r.st)
	}
	lanes := make([]Lane, 0, len(byShard))
	for _, l := range byShard {
		lanes = append(lanes, *l)
	}
	sort.Slice(lanes, func(i, j int) bool { return lanes[i].Shard < lanes[j].Shard })
	return lanes, nil
}

// RecordDuration stores how long a test took, keeping its 10 most recent measurements.
func (s *Store) RecordDuration(ctx context.Context, test string, ms int64) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO durations(test,ms,ts) VALUES(?,?,?)`, test, ms, nowMS()); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM durations WHERE test=? AND id NOT IN
			(SELECT id FROM durations WHERE test=? ORDER BY id DESC LIMIT 10)`, test, test)
		return err
	})
}

// MedianDurations returns the median of each test's last 10 durations (ms); tests never measured are absent.
func (s *Store) MedianDurations(ctx context.Context, ids []string) (map[string]int64, error) {
	out := map[string]int64{}
	for len(ids) > 0 {
		n := min(len(ids), 500)
		chunk := ids[:n]
		ids = ids[n:]
		args := make([]any, n)
		for i, id := range chunk {
			args[i] = id
		}
		rows, err := s.r.QueryContext(ctx, `SELECT test, ms FROM durations WHERE test IN (`+
			strings.TrimSuffix(strings.Repeat("?,", n), ",")+`) ORDER BY test, id DESC`, args...)
		if err != nil {
			return nil, err
		}
		samples := map[string][]int64{}
		for rows.Next() {
			var id string
			var ms int64
			if err := rows.Scan(&id, &ms); err != nil {
				rows.Close()
				return nil, err
			}
			if len(samples[id]) < 10 {
				samples[id] = append(samples[id], ms)
			}
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
		for id, v := range samples {
			sort.Slice(v, func(i, j int) bool { return v[i] < v[j] })
			if len(v)%2 == 1 {
				out[id] = v[len(v)/2]
			} else {
				out[id] = (v[len(v)/2-1] + v[len(v)/2]) / 2
			}
		}
	}
	return out, nil
}

// AddSerial puts a test in the suite's serial group with its evidence (Since defaults to now).
func (s *Store) AddSerial(ctx context.Context, e SerialEntry) error {
	if e.Since == 0 {
		e.Since = nowMS()
	}
	_, err := s.w.ExecContext(ctx, `INSERT INTO serial(suite,test,evidence,since) VALUES(?,?,?,?)
		ON CONFLICT(suite,test) DO UPDATE SET evidence=excluded.evidence`, e.Suite, e.Test, nullJSON(e.Evidence), e.Since)
	return err
}

// RemoveSerial takes a test out of the serial group.
func (s *Store) RemoveSerial(ctx context.Context, suite, test string) error {
	_, err := s.w.ExecContext(ctx, `DELETE FROM serial WHERE suite=? AND test=?`, suite, test)
	return err
}

// Serial returns the suite's serial group, oldest first.
func (s *Store) Serial(ctx context.Context, suite string) ([]SerialEntry, error) {
	return queryAll(ctx, s.r, `SELECT suite,test,evidence,since FROM serial WHERE suite=? ORDER BY since, test`,
		[]any{suite}, func(sc scanner) (e SerialEntry, err error) {
			var ev sql.NullString
			err = sc.Scan(&e.Suite, &e.Test, &ev, &e.Since)
			if ev.Valid {
				e.Evidence = []byte(ev.String)
			}
			return e, err
		})
}
