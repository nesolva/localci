package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nesolva/localci/internal/server"
)

// poll is what the server says at one poll of a wait: the state of run 42 and what it waits for.
type poll struct {
	state       string
	why, detail string
}

// scripted serves one step of polls per read of run 42, so a wait goes through them without depending on the clock;
// the last one repeats. queue answers GET /api/queue with the step in course, and counts the reads of it.
func scripted(t *testing.T, queue func(w http.ResponseWriter, run server.Run), polls ...poll) (url string, asked func() int) {
	t.Helper()
	var mu sync.Mutex
	at, reads := -1, 0
	runAt := func() server.Run {
		p := polls[min(max(at, 0), len(polls)-1)]
		r := failedRun()
		r.State = p.state
		if p.why != "" {
			r.Waiting = &server.Waiting{Why: p.why, Detail: p.detail}
		}
		return r
	}
	url = onSocket(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		switch req.URL.Path {
		case "/api/runs/42":
			at++
			r := runAt()
			r.Waiting = nil // the run's own answer has no reason: only the queue has it
			mu.Unlock()
			json.NewEncoder(w).Encode(server.RunDetail{Run: r})
		case "/api/queue":
			reads++
			r := runAt()
			mu.Unlock()
			queue(w, r)
		default:
			mu.Unlock()
			if !streamProbe(req) {
				t.Errorf("unexpected request %s", req.URL.Path)
			}
			http.NotFound(w, req)
		}
	}))
	return url, func() int { mu.Lock(); defer mu.Unlock(); return reads }
}

// queueOf answers like the server does: the run that is not finished, beside another one that waits for something
// else and is not the command's to talk about.
func queueOf(w http.ResponseWriter, run server.Run) {
	other := queuedRun()
	other.ID, other.Waiting = "43", &server.Waiting{Why: "load", Detail: "load 40.0 is over 15.0"}
	json.NewEncoder(w).Encode(server.Queue{Runs: []server.Run{run, other}})
}

// fastPolls makes a wait go through its polls at once.
func fastPolls(t *testing.T) {
	pollEvery = time.Millisecond
	t.Cleanup(func() { pollEvery = time.Second })
}

var heldThenDone = []poll{
	{state: "queued", why: "memory", detail: "needs 8 GiB, 2 GiB free"},
	{state: "queued", why: "memory", detail: "needs 8 GiB, 3 GiB free"},
	{state: "queued", why: "queued", detail: "1 ahead"},
	{state: "failed"},
}

// A wait says why its run has not started, once per kind of reason, on stderr; what scripts read (stdout and the
// exit code) is what it was.
func TestWaitSaysWhyARunWaits(t *testing.T) {
	fastPolls(t)
	for _, args := range [][]string{{"wait", "42"}, {"wait", "42", "--json"}} {
		url, _ := scripted(t, queueOf, heldThenDone...)
		out, errb, code := cli(t, url, args...)
		if want := "#42 waiting: needs 8 GiB, 2 GiB free\n#42 waiting: 1 ahead\n"; errb != want {
			t.Errorf("%v: stderr = %q, want %q", args, errb, want)
		}
		if code != exitFailed {
			t.Errorf("%v: exit %d, want %d", args, code, exitFailed)
		}
		quiet, _ := scripted(t, queueOf, poll{state: "failed"})
		if want, _, _ := cli(t, quiet, args...); out != want {
			t.Errorf("%v: stdout = %q, want %q", args, out, want)
		}
	}
}

// A run that has prepared and waits for its shards is held too.
func TestWaitSaysWhyAPreparingRunWaits(t *testing.T) {
	fastPolls(t)
	url, _ := scripted(t, queueOf, poll{state: "preparing", why: "swap", detail: "swapping out"}, poll{state: "failed"})
	if _, errb, _ := cli(t, url, "wait", "42"); errb != "#42 waiting: swapping out\n" {
		t.Errorf("stderr = %q", errb)
	}
}

func TestWaitSaysWhyOnlyWhileARunIsHeld(t *testing.T) {
	fastPolls(t)
	url, asked := scripted(t, queueOf, poll{state: "running"}, poll{state: "running"}, poll{state: "failed"})
	if _, errb, _ := cli(t, url, "wait", "42"); errb != "" || asked() != 0 {
		t.Errorf("stderr = %q, queue read %d times; a running run waits for nothing", errb, asked())
	}
}

// The reason is extra: a server that does not give it, or cannot give the queue, changes nothing.
func TestWaitSaysWhyIsNeverAnError(t *testing.T) {
	fastPolls(t)
	for name, queue := range map[string]func(http.ResponseWriter, server.Run){
		"a server without the field": func(w http.ResponseWriter, r server.Run) {
			r.Waiting = nil
			queueOf(w, r)
		},
		"a queue that fails": func(w http.ResponseWriter, _ server.Run) {
			http.Error(w, "database is locked", http.StatusInternalServerError)
		},
	} {
		url, asked := scripted(t, queue, heldThenDone...)
		out, errb, code := cli(t, url, "wait", "42")
		if code != exitFailed || errb != "" || !strings.HasPrefix(out, "#42 failed") || asked() == 0 {
			t.Errorf("%s: exit %d, stdout %q, stderr %q, queue read %d times", name, code, out, errb, asked())
		}
	}
}

// --timeout holds while a run waits, even when the queue does not answer.
func TestWaitSaysWhyKeepsTheTimeout(t *testing.T) {
	fastPolls(t)
	release := make(chan struct{})
	held := poll{state: "queued", why: "memory", detail: "no room"}
	for name, c := range map[string]struct {
		queue  func(http.ResponseWriter, server.Run)
		stderr string
	}{
		"the queue answers": {queueOf, "#42 waiting: no room\n"},
		"the queue hangs":   {func(http.ResponseWriter, server.Run) { <-release }, ""},
	} {
		url, _ := scripted(t, c.queue, held)
		start := time.Now()
		out, errb, code := cli(t, url, "wait", "42", "--timeout", "200ms")
		if code != exitTimeout || out != "#42 still not finished after 0.2s · localci wait 42\n" {
			t.Errorf("%s: exit %d, stdout %q", name, code, out)
		}
		if errb != c.stderr {
			t.Errorf("%s: stderr = %q, want %q", name, errb, c.stderr)
		}
		if d := time.Since(start); d > 20*time.Second {
			t.Errorf("%s: returned after %s", name, d)
		}
	}
	close(release)
}
