package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nesolva/localci/internal/server"
	"github.com/nesolva/localci/internal/store"
)

// pollEvery is how often wait asks the server; tests shorten it.
var pollEvery = time.Second

// restartGrace is how long a wait for a queued run puts up with a server that is away.
var restartGrace = 30 * time.Second

func init() {
	register("wait", "wait for runs to finish and say how they ended", true,
		agent("wait", "<id…> [--timeout 30m]", func(fs *flag.FlagSet) {
			fs.Duration("timeout", defaultWait, "give up after this long (exit 4)")
		}, func(e *env, ids []string) int {
			if len(ids) == 0 {
				fmt.Fprintln(e.err, "usage: localci wait <id…>")
				return exitUsage
			}
			d, _ := time.ParseDuration(e.fs.Lookup("timeout").Value.String())
			return waitFor(e, ids, d)
		}))
}

// waitFor blocks until every run is finished, printing each one's line as it ends, and returns the exit code of
// the worst outcome. While a run waits to start, stderr says why: stdout is what scripts read.
func waitFor(e *env, ids []string, timeout time.Duration) int {
	deadline := time.Now().Add(timeout)
	pending := append([]string(nil), ids...)
	var codes []int
	said := map[string]string{} // the kind of reason last said for each run
	var ends *endStream
	defer func() { ends.close() }()
	tried := false
	queued := map[string]bool{} // the runs that had not started when last seen
	var away time.Time          // since when the server does not answer
	for len(pending) > 0 {
		var still []string
		var held []string // the runs of still that are not running, so may be waiting
		for _, id := range pending {
			var r server.RunDetail
			if err := e.c.get("/api/runs/"+id, &r); err != nil {
				// A server that restarts for an update keeps the runs that wait; one that was running is over.
				var ae *apiError
				if !errors.As(err, &ae) || !ae.away || !queued[id] {
					return e.fail(err)
				}
				if away.IsZero() {
					away = time.Now()
					fmt.Fprintln(e.err, "localci does not answer: waiting for it to come back")
				}
				if time.Since(away) > restartGrace {
					return e.fail(err)
				}
				still = append(still, id)
				continue
			}
			away = time.Time{}
			queued[id] = r.State == store.StateQueued
			if !store.Terminal(r.State) {
				still = append(still, id)
				if r.State != store.StateRunning {
					held = append(held, id)
				}
				continue
			}
			if e.json {
				e.emit("run", r.Run)
			} else {
				fmt.Fprintln(e.out, runLine(r.Run))
			}
			codes = append(codes, exitOf(r.Run))
		}
		pending = still
		if len(pending) == 0 {
			break
		}
		if !tried {
			// Something is still running: from here the stream only shortens the sleeps. It is open, and knows the
			// runs, before they are read again, so an end after this point is either in the stream or in what the
			// next read says. Each later track only drops runs that ended.
			tried = true
			if ends = openEnds(e.c, time.Until(deadline)); ends != nil {
				ends.track(pending)
				continue
			}
		}
		ends.track(pending)
		if time.Now().After(deadline) {
			for _, id := range pending {
				if e.json {
					e.emit("timeout", struct {
						Run string `json:"run"`
					}{id})
				} else {
					fmt.Fprintf(e.out, "#%s still not finished after %s · localci wait %s\n", id, fmtDur(timeout), id)
				}
			}
			return exitTimeout
		}
		if len(held) > 0 {
			sayWhy(e, held, said, time.Until(deadline))
		}
		ends.sleep(min(pollEvery, max(time.Until(deadline), 0)))
	}
	return worst(codes...)
}

// endStream is the server's event stream, which only wakes a wait early: the decision is always the run read from the
// API, and the poll goes on as before. A stream that cannot open, ends or misses an event costs the poll's delay. The
// nil stream is one that is not there.
type endStream struct {
	cancel context.CancelFunc
	wake   chan struct{} // one wake-up is kept; more coalesce
	gone   chan struct{} // closed when the stream is over, whatever the reason

	mu   sync.Mutex
	runs []string // the runs a wait is still for
}

// openEnds opens the stream from the newest event, or returns nil when it cannot. Its client has no overall timeout
// (a wait may last longer than the API client's), on the same transport; opening gets at most limit, and a few seconds.
func openEnds(c *client, limit time.Duration) *endStream {
	var l server.RunList
	if c.get("/api/runs?limit=1&since="+fmt.Sprint(int64(math.MaxInt64)), &l) != nil { // no run is newer: only the cursor
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	opening := time.AfterFunc(max(min(limit, 5*time.Second), time.Millisecond), cancel)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/api/events?since=%d", base, l.Cursor), nil)
	if err != nil {
		cancel()
		return nil
	}
	hc := *c.hc
	hc.Timeout = 0
	resp, err := hc.Do(req)
	opening.Stop()
	if err != nil || resp.StatusCode != http.StatusOK {
		if resp != nil {
			resp.Body.Close()
		}
		cancel()
		return nil
	}
	s := &endStream{cancel: cancel, wake: make(chan struct{}, 1), gone: make(chan struct{})}
	go s.read(resp.Body)
	return s
}

// read wakes on the end of a run the wait is for. Other events are not news.
func (s *endStream) read(body io.ReadCloser) {
	defer close(s.gone)
	defer body.Close()
	sc := bufio.NewScanner(body)
	sc.Buffer(nil, 1<<20)
	var kind string
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "event: "):
			kind = line[len("event: "):]
		case strings.HasPrefix(line, "data: ") && kind == "run.state":
			var ev struct {
				Run  string
				Data struct{ State string }
			}
			if json.Unmarshal([]byte(line[len("data: "):]), &ev) == nil && store.Terminal(ev.Data.State) && s.waitsFor(ev.Run) {
				select {
				case s.wake <- struct{}{}:
				default:
				}
			}
		case line == "":
			kind = ""
		}
	}
}

func (s *endStream) waitsFor(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Contains(s.runs, id)
}

// track says which runs the wait is still for.
func (s *endStream) track(ids []string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.runs = slices.Clone(ids)
	s.mu.Unlock()
}

// sleep waits for d or, with a stream, for the end of a run, whichever comes first.
func (s *endStream) sleep(d time.Duration) {
	if s == nil {
		time.Sleep(d)
		return
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
	case <-s.wake:
	case <-s.gone:
		<-t.C // the stream is over: the poll goes on alone
	}
}

func (s *endStream) close() {
	if s != nil {
		s.cancel()
	}
}

// sayWhy prints what each run waits for, once for every kind of reason: a new figure is not news. It only informs,
// so a queue that cannot be read says nothing, and it never takes longer than what is left of the wait.
func sayWhy(e *env, ids []string, said map[string]string, left time.Duration) {
	hc := *e.c.hc
	hc.Timeout = max(min(hc.Timeout, left), time.Millisecond) // zero would mean no limit
	c := *e.c
	c.hc = &hc
	var q server.Queue
	if c.get("/api/queue", &q) != nil {
		return
	}
	for _, r := range q.Runs {
		text := waitingText(r)
		if text == "" || !slices.Contains(ids, r.ID) || said[r.ID] == r.Waiting.Why {
			continue
		}
		said[r.ID] = r.Waiting.Why
		fmt.Fprintf(e.err, "#%s %s\n", r.ID, text)
	}
}
