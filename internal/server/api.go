package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nesolva/localci/internal/estimate"
	"github.com/nesolva/localci/internal/event"
	"github.com/nesolva/localci/internal/report"
	"github.com/nesolva/localci/internal/sched"
	"github.com/nesolva/localci/internal/store"
)

const (
	defaultLimit = 50
	maxLimit     = 500
)

func (s *Server) routes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/runs", s.submit)
	mux.HandleFunc("GET /api/runs", s.runs)
	mux.HandleFunc("GET /api/runs/{id}", s.run)
	mux.HandleFunc("GET /api/runs/{id}/failures", s.failures)
	mux.HandleFunc("GET /api/runs/{id}/affected", s.affected)
	mux.HandleFunc("GET /api/runs/{id}/log", s.log)
	mux.HandleFunc("POST /api/runs/{id}/cancel", s.cancel)
	mux.HandleFunc("POST /api/runs/{id}/retry", s.retry)
	mux.Handle("GET /api/events", event.SSE(s.d.Store, s.d.Bus))
	mux.HandleFunc("GET /api/queue", s.queue)
	mux.HandleFunc("GET /api/workers", s.workers)
	mux.HandleFunc("POST /api/workers/token", s.workerToken)
	mux.HandleFunc("POST /api/workers/{name}/revoke", s.workerRevoke)
	s.triageRoutes(mux)
	s.exploreRoutes(mux)
	s.dashboardRoutes(mux)
	s.historyRoutes(mux)
	mux.HandleFunc("GET /api/config", s.config)
	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) { fail(w, http.StatusNotFound, "no such endpoint") })
}

func (s *Server) lastSeq(ctx context.Context) int64 {
	n, _ := s.d.Store.LastSeq(ctx)
	return n
}

// summarize turns a stored run into what the API returns.
func (s *Server) summarize(ctx context.Context, r store.Run) Run {
	return s.summarizeAll(ctx, []store.Run{r})[0]
}

// summarizeAll is summarize for a list; what the active runs still need is worked out once for all of them.
func (s *Server) summarizeAll(ctx context.Context, runs []store.Run) []Run {
	out := make([]Run, 0, len(runs))
	var left map[string]estimate.Estimate
	for _, r := range runs {
		if left == nil && !store.Terminal(r.State) {
			left, _ = estimate.All(ctx, s.d.Store, time.Now().UnixMilli())
		}
		sum := s.counted(ctx, r)
		if e, ok := left[r.ID]; ok {
			sum.ETAMS, sum.StartsInMS, sum.UsualMS = e.Left, e.StartsIn, e.Usual
		}
		out = append(out, sum)
	}
	return out
}

// counted is a stored run with its tests counted.
func (s *Server) counted(ctx context.Context, r store.Run) Run {
	out := Run{ID: r.ID, Suite: r.Suite, Kind: r.Kind, State: r.State, Reason: r.Reason, Infra: r.Infra, Outcome: r.Outcome,
		Trigger: r.Trigger, RequestedBy: r.RequestedBy, Filter: r.Filter,
		Created: r.Created, Started: r.Started, Finished: r.Finished, Affected: r.Affected}
	if len(r.Heads) > 0 {
		json.Unmarshal(r.Heads, &out.Heads)
	}
	if c, err := s.d.Store.TestCounts(ctx, r.ID); err == nil {
		out.Tests, out.Passed, out.Failed = c.Total, c.Passed, c.Failed
	}
	planned := false
	if ev, ok, _ := s.d.Store.FirstEvent(ctx, r.ID, "run.planned"); ok {
		var p struct{ Tests, Shards, Max int }
		if json.Unmarshal(ev.Data, &p) == nil {
			out.Tests = max(out.Tests, p.Tests)
			out.Shards = p.Shards
			planned = p.Max > 0
		}
	}
	// Only a run whose lanes move says a maximum, and only such a run ever has the event: for any other, reading the
	// run's events for it would find nothing.
	if planned && !store.Terminal(r.State) {
		if ev, ok, _ := s.d.Store.LastLanes(ctx, r.ID); ok {
			var l Lanes
			if json.Unmarshal(ev.Data, &l) == nil {
				out.Lanes = &l
			}
		}
	}
	return out
}

var runStates = []string{store.StateQueued, store.StatePreparing, store.StateRunning, store.StatePassed, store.StateFailed, store.StateCancelled, store.StateReused}

func (s *Server) runs(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	cursor := s.lastSeq(ctx)
	var since int64
	var newer time.Duration
	if v := r.URL.Query().Get("since"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n >= 0 {
			since = n
		} else if d, err := time.ParseDuration(v); err == nil && d > 0 {
			newer = d
		} else {
			fail(w, http.StatusBadRequest, "since is an event number or a duration like 30m, got %q", v)
			return
		}
	}
	limit := defaultLimit
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			fail(w, http.StatusBadRequest, "limit must be a positive number, got %q", v)
			return
		}
		limit = min(n, maxLimit)
	}
	q := r.URL.Query()
	find := store.RunQuery{Suite: q.Get("suite"), State: q.Get("state"), By: q.Get("by"), Branch: q.Get("branch"), Text: q.Get("q"),
		Seq: since, Limit: limit}
	if find.State != "" && find.State != "active" && !slices.Contains(runStates, find.State) {
		fail(w, http.StatusBadRequest, "state is active or one of %s, got %q", strings.Join(runStates, ", "), find.State)
		return
	}
	if newer > 0 {
		find.Since = time.Now().Add(-newer).UnixMilli()
	}
	all, total, err := s.d.Store.FindRuns(ctx, find)
	if err != nil {
		fail(w, http.StatusInternalServerError, "%v", err)
		return
	}
	writeJSON(w, http.StatusOK, RunList{Runs: s.summarizeAll(ctx, all), Total: total, Cursor: cursor})
}

func (s *Server) find(w http.ResponseWriter, r *http.Request) (store.Run, bool) {
	id := r.PathValue("id")
	run, err := s.d.Store.Run(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		fail(w, http.StatusNotFound, "no run %s", id)
		return run, false
	}
	if err != nil {
		fail(w, http.StatusInternalServerError, "%v", err)
		return run, false
	}
	return run, true
}

func (s *Server) run(w http.ResponseWriter, r *http.Request) {
	run, ok := s.find(w, r)
	if !ok {
		return
	}
	d := RunDetail{Run: s.summarize(r.Context(), run)}
	if run.StackMem > 0 {
		d.Stack = &StackInfo{CPUs: run.StackCPU, Memory: run.StackMem}
	}
	if shards, err := s.d.Store.Shards(r.Context(), run.ID); err == nil {
		for _, sh := range shards {
			d.ShardList = append(d.ShardList, ShardInfo{N: sh.N, State: sh.State, Label: ShardLabel(sh.N), LogPath: sh.LogPath})
		}
	}
	if evs, err := s.d.Store.RunEvents(r.Context(), run.ID); err == nil {
		for _, e := range evs {
			var p PrepareInfo
			if e.Kind == "prepare" && json.Unmarshal(e.Data, &p) == nil {
				d.Prepare = append(d.Prepare, p)
			}
			var plan PlanInfo
			if e.Kind == "run.planned" && json.Unmarshal(e.Data, &plan) == nil && plan.said() {
				d.Plan = &plan
			}
		}
	}
	if run.State == store.StateRunning {
		d.Now = s.runningTests(r.Context(), run.ID)
	}
	writeJSON(w, http.StatusOK, d)
}

// runningTests is what each shard of a run is doing now.
func (s *Server) runningTests(ctx context.Context, run string) []RunningTest {
	tests, err := s.d.Store.RunTests(ctx, run)
	if err != nil {
		return nil
	}
	var out []RunningTest
	var ids []string
	for _, t := range tests {
		if t.Status == store.TestRunning {
			out = append(out, RunningTest{Shard: t.Shard, Label: ShardLabel(t.Shard), Test: t.ID, Title: t.Title, File: t.File,
				Line: t.Line, Started: t.Started})
			ids = append(ids, t.ID)
		}
	}
	usual, _ := s.d.Store.MedianDurations(ctx, ids)
	for i := range out {
		out[i].UsualMS = usual[out[i].Test]
	}
	return out
}

func (s *Server) failures(w http.ResponseWriter, r *http.Request) {
	run, ok := s.find(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	cursor := s.lastSeq(ctx)
	var since int64
	if v := r.URL.Query().Get("since"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			fail(w, http.StatusBadRequest, "since is an event number, got %q", v)
			return
		}
		since = n
	}
	tests, err := s.d.Store.Failures(ctx, run.ID)
	if err != nil {
		fail(w, http.StatusInternalServerError, "%v", err)
		return
	}
	ends := map[string]int64{}
	if since > 0 {
		ends, _ = s.d.Store.TestEnds(ctx, run.ID)
	}
	arts, _ := s.d.Store.Artifacts(ctx, run.ID)
	out := FailureList{Run: s.summarize(ctx, run), Total: len(tests), Failures: []Failure{}, Cursor: cursor}
	for _, t := range tests {
		if since > 0 && ends[t.ID] <= since {
			continue
		}
		f := failureOf(t, arts)
		f.Location = run.InCheckout(f.Location)
		out.Failures = append(out.Failures, f)
	}
	writeJSON(w, http.StatusOK, out)
}

// failureOf flattens a stored test and its failure report.
func failureOf(t store.Test, arts []store.Artifact) Failure {
	f := Failure{Test: t.ID, Title: t.Title, File: t.File, Line: t.Line, Shard: t.Shard, Label: ShardLabel(t.Shard), MS: t.MS, Status: t.Status, Class: t.Class}
	var rep report.Failure
	if len(t.Failure) > 0 && json.Unmarshal(t.Failure, &rep) == nil {
		f.Step, f.Message = rep.Step, rep.Message
		f.Expected, f.Actual = deref(rep.Expected), deref(rep.Actual)
		f.Location, f.Aria = deref(rep.Location), deref(rep.Aria)
		f.Console, f.Network = rep.Console, rep.Network
		f.Screenshot, f.Trace = deref(rep.Screenshot), deref(rep.Trace)
	}
	// An artifact the reporter stored fills what the report did not carry.
	for _, a := range arts {
		if a.Test != t.ID {
			continue
		}
		switch {
		case a.Kind == "screenshot" && f.Screenshot == "":
			f.Screenshot = a.Path
		case a.Kind == "trace" && f.Trace == "":
			f.Trace = a.Path
		}
	}
	return f
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// log serves a shard's log: the last tail lines (default 400), and with follow=1 whatever is appended until the run
// ends. The default shard is the first one with a failure, else the first.
func (s *Server) log(w http.ResponseWriter, r *http.Request) {
	run, ok := s.find(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	shards, _ := s.d.Store.Shards(ctx, run.ID)
	want := 0
	if v := r.URL.Query().Get("shard"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			fail(w, http.StatusBadRequest, "shard is a number from 1, got %q", v)
			return
		}
		want = n
	} else if fs, _ := s.d.Store.Failures(ctx, run.ID); len(fs) > 0 && fs[0].Shard > 0 {
		want = fs[0].Shard
	}
	var path string
	for _, sh := range shards {
		if sh.LogPath != "" && (want == 0 || sh.N == want) {
			path = sh.LogPath
			break
		}
	}
	follow := r.URL.Query().Get("follow") == "1"
	// It broke before any shard: the step that broke has the last log. Who follows a run that goes on wants its shards.
	if path == "" && want == 0 && (!follow || store.Terminal(run.State)) {
		path = s.lastStageLog(run.ID)
	}
	if path == "" {
		fail(w, http.StatusNotFound, "run %s has no log yet", run.ID)
		return
	}
	tail := 400
	if v := r.URL.Query().Get("tail"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			tail = min(n, 100000)
		}
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Log-Path", path)
	f, err := os.Open(path)
	if err != nil {
		fail(w, http.StatusNotFound, "log %s is not readable", path)
		return
	}
	defer f.Close()
	lines, offset := tailLines(f, tail)
	for _, l := range lines {
		io.WriteString(w, l+"\n")
	}
	if !follow {
		return
	}
	rc := http.NewResponseController(w)
	rc.Flush()
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(300 * time.Millisecond):
		}
		n, _ := io.Copy(w, io.NewSectionReader(f, offset, 1<<30))
		offset += n
		rc.Flush()
		cur, err := s.d.Store.Run(ctx, run.ID)
		if err != nil || (store.Terminal(cur.State) && n == 0) {
			return
		}
	}
}

// lastStageLog is the newest log a suite run wrote before its shards (prepare, template, list), "" when there is none.
func (s *Server) lastStageLog(run string) string {
	logs, _ := filepath.Glob(filepath.Join(s.d.DataDir, "logs", run, "*.log"))
	var newest string
	var at time.Time
	for _, p := range logs {
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() && !fi.ModTime().Before(at) {
			newest, at = p, fi.ModTime()
		}
	}
	return newest
}

const (
	tailWindow = 8 << 20  // the most a tail reads from the end of a log
	tailLine   = 64 << 10 // a longer line is cut, so a client reading the tail line by line never chokes on it
)

// tailLines returns the last n lines of f and the offset after the last byte read, where following resumes. It reads
// backwards from the end, at most tailWindow bytes, so a log of any size or line length costs the same.
func tailLines(f *os.File, n int) ([]string, int64) {
	fi, err := f.Stat()
	if err != nil {
		return nil, 0
	}
	end := fi.Size()
	start, newlines := end, 0
	var chunks [][]byte
	for start > 0 && end-start < tailWindow && newlines <= n { // n lines need n+1 newlines: theirs and the one before
		k := min(64<<10, start, tailWindow-(end-start))
		b := make([]byte, k)
		if _, err := f.ReadAt(b, start-k); err != nil {
			break
		}
		start -= k
		newlines += bytes.Count(b, []byte{'\n'})
		chunks = append(chunks, b)
	}
	slices.Reverse(chunks)
	text := string(bytes.Join(chunks, nil))
	if start > 0 {
		if i := strings.IndexByte(text, '\n'); i >= 0 {
			text = text[i+1:] // the first line is cut in the middle
		}
	}
	text = strings.TrimSuffix(text, "\n")
	if text == "" {
		return nil, end
	}
	lines := strings.Split(text, "\n")
	lines = lines[max(len(lines)-n, 0):]
	for i, l := range lines {
		l = strings.TrimSuffix(l, "\r")
		if len(l) > tailLine {
			cut := tailLine
			for cut > 0 && !utf8.RuneStart(l[cut]) {
				cut--
			}
			l = l[:cut] + "…"
		}
		lines[i] = l
	}
	return lines, end
}

func (s *Server) queue(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	active, err := s.d.Store.ActiveRuns(ctx)
	if err != nil {
		fail(w, http.StatusInternalServerError, "%v", err)
		return
	}
	q := Queue{Runs: s.summarizeAll(ctx, active)}
	if s.d.Sched != nil {
		st := s.d.Sched.Stats()
		q.Waiting = st.Waiting
		q.Gate = gateOf(st.Gate)
		s.explainWaits(q.Runs, st)
		q.Others = s.others(ctx)
	}
	writeJSON(w, http.StatusOK, q)
}

// others is what the other localci on the machine hold and wait for. It waits OthersWait at most for their account:
// one that stays held must not take this server's own runs with it. An account that cannot be read is one row that
// says so, for nothing listed would read as nobody else.
func (s *Server) others(ctx context.Context) []Holder {
	ctx, cancel := context.WithTimeout(ctx, s.d.OthersWait)
	defer cancel()
	others, err := s.d.Sched.Others(ctx)
	if err != nil {
		return []Holder{{State: "unknown", Problem: err.Error()}}
	}
	return holders(others)
}

// holders is what the other localci hold and wait for as the API says it.
func holders(others []sched.Holder) []Holder {
	var out []Holder
	for _, o := range others {
		h := Holder{Label: o.Label, State: "running", MilliCPUs: o.Cost.MilliCPUs, Memory: o.Cost.Memory,
			Docker: o.Cost.Docker, Alone: o.Alone}
		switch {
		case o.Problem != nil:
			h.State, h.Problem = "unreadable", o.Problem.Error()
		case o.Waiting:
			h.State, h.Waiting = "waiting", &Waiting{Why: string(sched.WhyQueued), Detail: "first in line"}
			if o.Ahead > 0 {
				h.Waiting.Detail = fmt.Sprintf("%d ahead", o.Ahead)
			}
		}
		out = append(out, h)
	}
	return out
}

// gateOf is the scheduler's gate as the API says it; nil when the machine is not read.
func gateOf(g sched.Gate) *Gate {
	if g.State == sched.GateOff {
		return nil
	}
	out := &Gate{State: string(g.State), Reason: g.Reason}
	if !g.Since.IsZero() {
		out.Since = g.Since.UnixMilli()
	}
	return out
}

// explainWaits says what each run waits for. A run whose admission is labelled with its id gets the reason the
// scheduler gives for its place in the line, whatever its state: a suite run is still `preparing` while it waits for
// its shards' grant. A closed gate that binds holds back every queued run, labelled or not (in warn it holds nothing); a run that is past the queue and not
// in the line is not waiting for anything. With nothing of that in the way, a run behind another of its
// suite waits for that one: runs are all the active ones, in the order they get their turn.
func explainWaits(runs []Run, st sched.Stats, held bool) {
	ahead := map[string]string{}
	byLabel := map[string]int{}
	for i, w := range st.Queue {
		if w.Label != "" {
			byLabel[w.Label] = i
		}
	}
	// The signal that holds the gate is the reason of the head of the line, when there is one.
	closedWhy := sched.WhyQueued
	if len(st.Queue) > 0 {
		closedWhy = st.Queue[0].Why
	}
	for i := range runs {
		r := &runs[i]
		if at, ok := byLabel[r.ID]; ok {
			w := st.Queue[at]
			r.Waiting = &Waiting{Why: string(w.Why), Detail: w.Detail}
			if w.Detail == "" {
				r.Waiting.Detail = fmt.Sprintf("%d ahead", at)
			}
		} else if held && r.State == store.StateQueued && r.Kind == store.KindSuite {
			r.Waiting = &Waiting{Why: "update", Detail: "localci restarts for an update first"}
		} else if r.State == store.StateQueued && st.Gating && st.Gate.State == sched.GateClosed {
			r.Waiting = &Waiting{Why: string(closedWhy), Detail: st.Gate.Reason}
		} else if before := ahead[r.Suite]; before != "" && r.State == store.StateQueued && r.Kind == store.KindSuite {
			r.Waiting = &Waiting{Why: "suite", Detail: "#" + before + " goes first"}
		}
		if r.Kind == store.KindSuite {
			ahead[r.Suite] = r.ID
		}
	}
}

func (s *Server) explainWaits(runs []Run, st sched.Stats) {
	explainWaits(runs, st, s.d.Suites != nil && s.d.Suites.Held())
}

// waits is explainWaits for the dashboard: what each of the active runs waits for, by id.
func (s *Server) waits(active []store.Run) map[string]string {
	if s.d.Sched == nil {
		return nil
	}
	runs := make([]Run, len(active))
	for i, r := range active {
		runs[i] = Run{ID: r.ID, Suite: r.Suite, Kind: r.Kind, State: r.State}
	}
	s.explainWaits(runs, s.d.Sched.Stats())
	out := map[string]string{}
	for _, r := range runs {
		if r.Waiting != nil {
			out[r.ID] = r.Waiting.Detail
		}
	}
	return out
}

func (s *Server) workers(w http.ResponseWriter, r *http.Request) {
	me := Worker{Name: "this machine", CPUs: s.d.Machine.CPUs, Memory: s.d.Machine.FreeMemory}
	if s.d.Sched != nil {
		st := s.d.Sched.Stats()
		me.CPUs, me.Memory = st.Capacity.CPUs, st.Capacity.Memory
		me.UsedCPUs, me.UsedMemory, me.Running = st.UsedCPUs, st.UsedMemory, st.Running
	}
	writeJSON(w, http.StatusOK, Workers{Workers: append([]Worker{me}, s.remoteWorkers(r.Context())...)})
}

func (s *Server) config(w http.ResponseWriter, r *http.Request) {
	if s.d.Config == nil {
		fail(w, http.StatusNotFound, "no configuration loaded")
		return
	}
	eff, err := s.d.Config()
	if err != nil {
		fail(w, http.StatusInternalServerError, "%v", err)
		return
	}
	b, err := eff.JSON()
	if err != nil {
		fail(w, http.StatusInternalServerError, "%v", err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(b)
}

func (s *Server) cancel(w http.ResponseWriter, r *http.Request) {
	run, ok := s.find(w, r)
	if !ok {
		return
	}
	if store.Terminal(run.State) {
		fail(w, http.StatusConflict, "run %s already %s", run.ID, run.State)
		return
	}
	switch {
	case run.Kind == store.KindSuite && s.d.Suites != nil:
		s.d.Suites.Cancel(run.ID)
	case run.Kind == store.KindCheck && s.d.Checks != nil:
		s.d.Checks.Cancel(run.ID)
	default:
		fail(w, http.StatusConflict, "run %s cannot be cancelled by this server", run.ID)
		return
	}
	if cur, err := s.d.Store.Run(r.Context(), run.ID); err == nil {
		run = cur
	}
	writeJSON(w, http.StatusOK, s.summarize(r.Context(), run))
}
