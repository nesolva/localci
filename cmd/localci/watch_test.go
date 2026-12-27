package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nesolva/localci/internal/server"
)

// watched is a server that takes the runs of a watch and says about each what the test tells it.
type watched struct {
	mu    sync.Mutex
	asked []server.SubmitRequest
	state map[string]string
	stop  []string
	away  bool
}

type lockedBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func (w *watched) runs() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.asked)
}

func (w *watched) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	w.mu.Lock()
	defer w.mu.Unlock()
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	switch {
	case w.away:
		panic(http.ErrAbortHandler) // the connection drops, as it does when a server goes
	case r.Method == "POST" && len(parts) == 2:
		var q server.SubmitRequest
		json.NewDecoder(r.Body).Decode(&q)
		w.asked = append(w.asked, q)
		json.NewEncoder(rw).Encode(server.SubmitResult{Runs: []server.Run{{ID: fmt.Sprint(len(w.asked)), State: "queued"}}})
	case r.Method == "POST":
		w.stop = append(w.stop, parts[2])
		rw.Write([]byte("{}"))
	case parts[len(parts)-1] == "failures":
		run := failedRun()
		run.ID, run.State = parts[2], "running"
		var l server.FailureList
		if s := w.state[run.ID]; s != "" {
			run.State = s
			if s == "failed" {
				for i := range 5 {
					l.Failures = append(l.Failures, server.Failure{File: "pay.spec.ts", Line: 7, Title: fmt.Sprintf("pays %d", i), Message: "no button\n  at x"})
				}
			}
		}
		l.Run = run
		json.NewEncoder(rw).Encode(l)
	default:
		http.NotFound(rw, r)
	}
}

func TestWatchRunsEverySave(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("needs git")
	}
	defer func(d time.Duration) { watchEvery = d }(watchEvery)
	watchEvery = 60 * time.Millisecond
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	write := func(f, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, f), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("pay.js", "one\n")
	write(".gitignore", "*.log\n")
	commitAll(t, repo, "first", "https://github.com/acme/web.git")
	t.Chdir(repo)
	t.Setenv("LOCALCI_BY", "ana")
	data := t.TempDir()
	t.Setenv("XDG_DATA_HOME", data)
	if _, err := server.LoadToken(filepath.Join(data, "localci")); err != nil {
		t.Fatal(err)
	}
	srv, out := &watched{state: map[string]string{}}, &lockedBuffer{}
	url := onSocket(t, srv)

	ctx, stop := context.WithCancel(t.Context())
	done := make(chan int, 1)
	defer func(f func() (context.Context, context.CancelFunc)) { watchUntil = f }(watchUntil)
	watchUntil = func() (context.Context, context.CancelFunc) { return ctx, func() {} }
	go func() {
		done <- run([]string{"watch", "--socket", url, "--grep", "pay", "--mode", "slow", "--max-shards", "2"}, out, out)
	}()
	until := func(what string, ok func() bool) {
		t.Helper()
		for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("never: %s; output:\n%s", what, out)
			}
		}
	}
	quiet := func(n int, why string) {
		t.Helper()
		time.Sleep(8 * watchEvery)
		if got := srv.runs(); got != n {
			t.Fatalf("%s: %d runs, want %d; output:\n%s", why, got, n, out)
		}
	}
	says := func(text string) func() bool { return func() bool { return strings.Contains(out.String(), text) } }

	until("the first run", func() bool { return srv.runs() == 1 })
	quiet(1, "nothing was saved")
	write("pay.js", "two\n")
	until("a run of the change", func() bool { return srv.runs() == 2 })
	write("pay.js", "two\n")
	write("server.log", "noise\n")
	quiet(2, "saved unchanged, and an ignored file")
	write("new.js", "x\n")
	quiet(2, "a file git does not know")
	srv.mu.Lock()
	srv.state["2"] = "failed"
	srv.mu.Unlock()
	until("how it ended", says("  2 more\n"))
	for _, want := range []string{"#1 started", "#2 started", "#2 failed", "  pay.spec.ts:7 pays 0: no button\n"} {
		if !says(want)() {
			t.Errorf("the output lacks %q:\n%s", want, out)
		}
	}
	gitIn(t, repo, "add", ".")
	gitIn(t, repo, "commit", "-q", "-m", "second")
	until("the file that is no longer new", func() bool { return srv.runs() == 3 })

	srv.mu.Lock()
	srv.away = true
	srv.mu.Unlock()
	write("pay.js", "three\n")
	until("a word about the server", says("waiting for it"))
	srv.mu.Lock()
	srv.away = false
	srv.mu.Unlock()
	until("the change once it is back", func() bool { return srv.runs() == 4 })
	until("the name of the new run", says("#4 started"))
	stop()
	if code := <-done; code != exitOK {
		t.Errorf("exit %d", code)
	}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if len(srv.stop) != 1 || srv.stop[0] != "4" {
		t.Errorf("stopped %v, want the run that was going", srv.stop)
	}
	if q := srv.asked[1]; !q.Watch || !q.Affected || q.Dir != repo || q.Grep != "pay" || q.By != "ana" || q.Mode != "slow" || q.MaxShards != 2 {
		t.Errorf("asked for %+v", q)
	}
}

// Looking at a checkout does not write to it.
func TestWatchLeavesTheRepositoryAlone(t *testing.T) {
	repo := t.TempDir()
	os.WriteFile(filepath.Join(repo, "a.js"), []byte("one\n"), 0o644)
	commitAll(t, repo, "first", "https://github.com/acme/web.git")
	os.WriteFile(filepath.Join(repo, "a.js"), []byte("two\n"), 0o644)
	snapshot := func() string {
		var b strings.Builder
		filepath.WalkDir(filepath.Join(repo, ".git"), func(p string, d os.DirEntry, err error) error {
			if i, err := d.Info(); err == nil && !d.IsDir() {
				fmt.Fprintln(&b, p, i.Size(), i.ModTime().UnixNano())
			}
			return nil
		})
		return b.String()
	}
	tr, err := openTree(repo)
	if err != nil {
		t.Fatal(err)
	}
	before := snapshot()
	tr.stat()
	id, err := tr.content()
	if err != nil || len(id) < 40 {
		t.Fatalf("content = %q, %v", id, err)
	}
	if snapshot() != before {
		t.Error("something under .git changed")
	}
	if _, err := openTree(t.TempDir()); err == nil {
		t.Error("a directory without git is taken")
	}
}

// A wait outlives a restart while its run is still in line; a run that was going when the server went is an error.
func TestWaitOutlivesARestartOfTheServer(t *testing.T) {
	defer func(p, g time.Duration) { pollEvery, restartGrace = p, g }(pollEvery, restartGrace)
	pollEvery, restartGrace = 10*time.Millisecond, 2*time.Second
	data := t.TempDir()
	t.Setenv("XDG_DATA_HOME", data)
	if _, err := server.LoadToken(filepath.Join(data, "localci")); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		state string
		want  int
	}{{"queued", exitOK}, {"running", exitInfra}} {
		var mu sync.Mutex
		asked := 0
		url := onSocket(t, http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/runs/7" {
				http.NotFound(rw, r)
				return
			}
			mu.Lock()
			asked++
			n := asked
			mu.Unlock()
			run := server.Run{ID: "7", Suite: "e2e", Kind: "suite", State: c.state}
			switch {
			case n > 2 && n < 10:
				panic(http.ErrAbortHandler)
			case n >= 10:
				run.State = "passed"
			}
			json.NewEncoder(rw).Encode(run)
		}))
		var out, errb strings.Builder
		if code := run([]string{"wait", "--socket", url, "7"}, &out, &errb); code != c.want {
			t.Errorf("%s: exit %d, want %d\n%s%s", c.state, code, c.want, out.String(), errb.String())
		}
	}
}
