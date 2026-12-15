package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nesolva/localci/internal/server"
	"github.com/nesolva/localci/internal/store"
)

// streamProbe is the request a wait makes to open the event stream: the newest event number, then the stream. The
// older fakes of this package know no events, so they answer it with a plain 404 (the wait goes on by polling) rather
// than failing the test on an unexpected request.
func streamProbe(r *http.Request) bool {
	return r.URL.Path == "/api/events" || (r.URL.Path == "/api/runs" && r.URL.Query().Get("since") == "9223372036854775807")
}

// evServer is a server with an event log and one run, 42, that is running until the test ends it. It records what the
// client asked of it.
type evServer struct {
	t   *testing.T
	url string

	mu       sync.Mutex
	log      []store.Event // the log, seq = index + 1
	ended    bool
	since    []string      // the cursor of each stream opened
	opened   chan struct{} // closed on the first stream request
	released chan struct{} // closed when the first stream's handler returns: the client let go of it
	onOpen   func(s *evServer)
	// refuse answers /api/events with this status; cutAfterOpen ends the stream as soon as it is open;
	// noCursor answers the cursor request with 404.
	refuse       int
	cutAfterOpen bool
	noCursor     bool
	// endInRead ends the run while the client's read number endInRead of run 42 is in flight, and answers that read
	// with the state from before the end, as a read that raced the end would.
	endInRead int
	reads     int
}

func newEvServer(t *testing.T, tune func(*evServer)) *evServer {
	s := &evServer{t: t, opened: make(chan struct{}), released: make(chan struct{})}
	if tune != nil {
		tune(s)
	}
	var once sync.Once
	s.url = onSocket(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/runs/42":
			s.mu.Lock()
			s.reads++
			racing := s.reads == s.endInRead
			run := failedRun()
			if !s.ended {
				run.State, run.Finished = "running", 0
			}
			s.mu.Unlock()
			if racing {
				s.end()
				time.Sleep(200 * time.Millisecond) // the end event reaches the client before this answer does
			}
			json.NewEncoder(w).Encode(server.RunDetail{Run: run})
		case "/api/runs": // the newest event number, as the list gives it
			if s.noCursor {
				http.NotFound(w, r)
				return
			}
			s.mu.Lock()
			n := int64(len(s.log))
			s.mu.Unlock()
			json.NewEncoder(w).Encode(server.RunList{Runs: []server.Run{}, Cursor: n})
		case "/api/events":
			if s.refuse != 0 {
				http.Error(w, "no", s.refuse)
				return
			}
			s.mu.Lock()
			s.since = append(s.since, r.URL.Query().Get("since"))
			s.mu.Unlock()
			first := false
			once.Do(func() { first = true })
			if first {
				defer close(s.released)
				close(s.opened)
			}
			if s.onOpen != nil {
				s.onOpen(s)
			}
			s.stream(w, r)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	return s
}

func (s *evServer) opens() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.since)
}

// end is the run's end: its row changes and its event goes into the log.
func (s *evServer) end() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ended = true
	data, _ := json.Marshal(map[string]string{"state": "failed"})
	s.log = append(s.log, store.Event{Seq: int64(len(s.log)) + 1, Run: "42", Kind: "run.state", Data: data})
}

// other is an event of another run: a stream that wakes on it is wrong.
func (s *evServer) other() {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, _ := json.Marshal(map[string]string{"state": "passed"})
	s.log = append(s.log, store.Event{Seq: int64(len(s.log)) + 1, Run: "43", Kind: "run.state", Data: data})
}

// stream serves the log after the cursor and then what is appended, until the client goes.
func (s *evServer) stream(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	fmt.Fprint(w, "retry: 2000\n\n")
	rc := http.NewResponseController(w)
	rc.Flush()
	if s.cutAfterOpen {
		return
	}
	var last int64
	fmt.Sscan(r.URL.Query().Get("since"), &last)
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		s.mu.Lock()
		var next []store.Event
		if int64(len(s.log)) > last {
			next = append(next, s.log[last:]...)
		}
		s.mu.Unlock()
		for _, e := range next {
			b, _ := json.Marshal(e)
			fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", e.Seq, e.Kind, b)
			last = e.Seq
		}
		fmt.Fprint(w, ": ping\n\n")
		if rc.Flush() != nil {
			return
		}
		select {
		case <-tick.C:
		case <-r.Context().Done():
			return
		}
	}
}

// waitIn runs `localci wait 42` in the background and says when it returns.
func waitIn(t *testing.T, url string, args ...string) (done <-chan struct{}, out, errb *strings.Builder, code *int) {
	t.Helper()
	ch := make(chan struct{})
	out, errb, code = &strings.Builder{}, &strings.Builder{}, new(int)
	data := t.TempDir()
	t.Setenv("XDG_DATA_HOME", data)
	if _, err := server.LoadToken(data + "/localci"); err != nil {
		t.Fatal(err)
	}
	go func() {
		defer close(ch)
		*code = run(append([]string{"wait", "--socket", url, "42"}, args...), out, errb)
	}()
	return ch, out, errb, code
}

func within(t *testing.T, ch <-chan struct{}, d time.Duration, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(d):
		t.Fatalf("not within %s: %s", d, what)
	}
}

func setPoll(t *testing.T, d time.Duration) {
	old := pollEvery
	pollEvery = d
	t.Cleanup(func() { pollEvery = old })
}

// A wait is over when its run ends, not at the next poll: with a poll an hour away it still returns at once.
func TestWaitWakesOnTheRunsEnd(t *testing.T) {
	setPoll(t, time.Hour)
	s := newEvServer(t, nil)
	done, out, _, code := waitIn(t, s.url)

	within(t, s.opened, 5*time.Second, "the wait never opened the event stream")
	s.other() // not its run: nothing to wake for
	select {
	case <-done:
		t.Fatalf("returned on another run's event: %q", out.String())
	case <-time.After(100 * time.Millisecond):
	}
	ended := time.Now()
	s.end()
	within(t, done, time.Second, "the run ended and the wait did not notice")
	if late := time.Since(ended); late > time.Second {
		t.Fatalf("returned %s after the end", late)
	}
	if *code != 1 || out.String() != runLine(failedRun())+"\n" {
		t.Fatalf("exit %d, stdout %q", *code, out.String())
	}
	if got := s.opens(); len(got) != 1 || got[0] != "0" {
		t.Fatalf("the stream was opened at %v, want the newest event (0 on an empty log)", got)
	}
	within(t, s.released, 2*time.Second, "the stream stayed open after the wait returned")
}

// The stream opens from the newest event, not from the start of the log, which would replay all of it.
func TestWaitOpensFromTheNewestEvent(t *testing.T) {
	setPoll(t, time.Hour)
	s := newEvServer(t, nil)
	for range 3 {
		s.other()
	}
	done, _, _, _ := waitIn(t, s.url)
	within(t, s.opened, 5*time.Second, "the wait never opened the event stream")
	s.end()
	within(t, done, time.Second, "the wait did not notice the end")
	if got := s.opens(); len(got) != 1 || got[0] != "3" {
		t.Fatalf("the stream was opened at %v, want 3", got)
	}
}

// A stream that cannot be had changes nothing but the delay: the poll decides, with the same output and exit code.
func TestWaitWithoutTheStream(t *testing.T) {
	for name, tune := range map[string]func(*evServer){
		"refused":   func(s *evServer) { s.refuse = http.StatusServiceUnavailable },
		"not found": func(s *evServer) { s.refuse = http.StatusNotFound },
		"cut":       func(s *evServer) { s.cutAfterOpen = true },
		"no cursor": func(s *evServer) { s.noCursor = true },
	} {
		t.Run(name, func(t *testing.T) {
			setPoll(t, 5*time.Millisecond)
			s := newEvServer(t, tune)
			done, out, errb, code := waitIn(t, s.url)
			time.Sleep(60 * time.Millisecond)
			s.end() // no event this client sees
			within(t, done, 5*time.Second, "the poll did not see the end")
			if *code != 1 || out.String() != runLine(failedRun())+"\n" || errb.String() != "" {
				t.Fatalf("exit %d, stdout %q, stderr %q", *code, out.String(), errb.String())
			}
		})
	}
}

// An end that lands after the stream is open and before the run is read is still seen, even with the poll far away.
func TestWaitMissesNoEnd(t *testing.T) {
	setPoll(t, time.Hour)
	s := newEvServer(t, func(s *evServer) { s.onOpen = (*evServer).end })
	done, out, _, code := waitIn(t, s.url)
	within(t, done, 3*time.Second, "an end between opening the stream and reading the run was missed")
	if *code != 1 || out.String() != runLine(failedRun())+"\n" {
		t.Fatalf("exit %d, stdout %q", *code, out.String())
	}
}

// The read right after the stream opens says "running" while the end event is already on its way: the wait must still
// wake on that event, not sleep until the next poll.
func TestWaitMissesNoEndDuringTheFirstRead(t *testing.T) {
	setPoll(t, time.Hour)
	s := newEvServer(t, func(s *evServer) { s.endInRead = 2 }) // read 1 is before the stream opens, read 2 right after
	done, out, _, code := waitIn(t, s.url)
	within(t, done, 3*time.Second, "an end while the run was read again after opening the stream was missed")
	if *code != 1 || out.String() != runLine(failedRun())+"\n" {
		t.Fatalf("exit %d, stdout %q", *code, out.String())
	}
}

// --timeout counts whatever the stream does, and the wait lets go of the stream when it gives up.
func TestWaitTimesOutWithTheStream(t *testing.T) {
	setPoll(t, time.Hour)
	s := newEvServer(t, nil)
	start := time.Now()
	done, out, _, code := waitIn(t, s.url, "--timeout", "300ms")
	within(t, done, 5*time.Second, "--timeout did not end the wait")
	if took := time.Since(start); took < 300*time.Millisecond {
		t.Fatalf("gave up after %s, before the timeout", took)
	}
	if *code != 4 || !strings.Contains(out.String(), "#42 still not finished after 0.3s") {
		t.Fatalf("exit %d, stdout %q", *code, out.String())
	}
	within(t, s.released, 2*time.Second, "the stream stayed open after the wait gave up")
}

// On the real server and its real stream, a wait whose poll is an hour away still returns when the run ends.
func TestWaitWakesOnTheRealServersStream(t *testing.T) {
	url, _ := suiteCheckout(t, oneTestSuite, nil)
	setPoll(t, time.Hour)
	done := make(chan struct{})
	var out, errb string
	var code int
	go func() {
		defer close(done)
		out, errb, code = cliBoth(t, url, "run", "--wait")
	}()
	within(t, done, 30*time.Second, "the run ended and the wait did not notice")
	// The sample suite has no reporter, so its run ends failed: what matters is that the wait saw it end.
	if code != 1 || !strings.Contains(out, "#1 failed") {
		t.Fatalf("exit %d\nstdout: %s\nstderr: %s", code, out, errb)
	}
}
