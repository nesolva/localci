package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nesolva/localci/internal/store"
	"github.com/nesolva/localci/internal/update"
)

func press(t *testing.T, url, origin, key string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest("POST", url, nil)
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	if key != "" {
		req.Header.Set(pageKeyHeader, key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// The update button is the one write the TCP port takes: only from a page this server rendered.
func TestOnlyTheDashboardCanPressUpdate(t *testing.T) {
	r := newRigWith(t, func(d *Deps) { d.Version = "0.2.2" })
	resp := do(t, "GET", r.tcp.URL+"/", "", "")
	page, _ := io.ReadAll(resp.Body)
	_, key, _ := strings.Cut(string(page), `data-key="`)
	key, _, _ = strings.Cut(key, `"`)
	if len(key) < 20 {
		t.Fatalf("the page carries no key: %q", key)
	}
	for _, c := range []struct {
		name, path, origin, key string
		want                    int
	}{
		{"another site", "/update", "https://evil.example", key, 403},
		{"another port of this machine", "/update", "http://127.0.0.1:1", key, 403},
		{"no origin", "/update", "", key, 403},
		{"no key", "/update", r.tcp.URL, "", 403},
		{"a wrong key", "/update", r.tcp.URL, key[1:] + "x", 403},
		{"the API's own route", "/api/update", r.tcp.URL, key, 403},
		{"the dashboard", "/update", r.tcp.URL, key, 409}, // let through; this build has nothing to update to
	} {
		if code, body := press(t, r.tcp.URL+c.path, c.origin, c.key); code != c.want {
			t.Errorf("%s: %d %s, want %d", c.name, code, body, c.want)
		}
	}
	var st update.Status
	getJSON(t, r.tcp.URL+"/api/update", &st)
	if st.Current != "0.2.2" || st.Latest != "" {
		t.Errorf("status = %+v", st)
	}
	if resp := doVia(t, r.sock, "POST", sockURL+"/api/update", ""); resp.StatusCode != 401 && resp.StatusCode != 403 {
		t.Errorf("without the token over the socket: %d", resp.StatusCode)
	}
}

// The API says whose run it is, what narrowed it, what each shard does now and how long is left.
func TestARunSaysWhoWhatAndHowLong(t *testing.T) {
	srv, st := newServer(t)
	ctx := t.Context()
	put := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	put(st.PutRun(ctx, store.Run{ID: "0", Suite: "e2e", Kind: store.KindSuite, State: store.StatePassed, Created: 1, Started: 1000, Finished: 61_000}))
	put(st.PutRun(ctx, store.Run{ID: "1", Suite: "e2e", Kind: store.KindSuite, State: store.StateRunning, Created: 2,
		RequestedBy: "ana (claude-code)", Filter: `--grep "pay"`}))
	put(st.PlanTests(ctx, []store.Test{{Run: "1", Shard: 1, ID: "a", Title: "pays", File: "pay.spec.ts", Line: 3}, {Run: "1", ID: "b", Title: "refunds"}}))
	put(st.PutTest(ctx, store.Test{Run: "1", Shard: 1, ID: "a", Title: "pays", File: "pay.spec.ts", Line: 3, Status: store.TestRunning, Started: 5}))
	put(st.RecordDuration(ctx, "a", 900))
	put(st.PutRun(ctx, store.Run{ID: "2", Suite: "e2e", Kind: store.KindSuite, State: store.StateQueued, Created: 3}))

	var d RunDetail
	getJSON(t, srv.URL+"/api/runs/1", &d)
	if d.RequestedBy != "ana (claude-code)" || d.Filter != `--grep "pay"` || d.Tests != 2 || d.ETAMS <= 0 {
		t.Errorf("run = %+v", d.Run)
	}
	if len(d.Now) != 1 || d.Now[0] != (RunningTest{Shard: 1, Test: "a", Title: "pays", File: "pay.spec.ts", Line: 3, Started: 5, UsualMS: 900}) {
		t.Errorf("now = %+v", d.Now)
	}
	var q Queue
	getJSON(t, srv.URL+"/api/queue", &q)
	if len(q.Runs) != 2 || q.Runs[1].StartsInMS <= 0 || q.Runs[1].UsualMS != 60_000 || q.Runs[1].ETAMS != q.Runs[1].StartsInMS+60_000 {
		t.Errorf("queue = %+v", q.Runs)
	}
}

// A run that broke before any shard started still has a log to read: the one of the step that broke.
func TestLogOfARunThatBrokeBeforeItsShards(t *testing.T) {
	var data string
	r := newRigWith(t, func(d *Deps) { data = d.DataDir })
	if err := r.st.PutRun(context.Background(), store.Run{ID: "1", Suite: "e2e", Kind: store.KindSuite, State: store.StateFailed}); err != nil {
		t.Fatal(err)
	}
	if resp := do(t, "GET", r.tcp.URL+"/api/runs/1/log", "", ""); resp.StatusCode != 404 {
		t.Errorf("with no log at all: %d", resp.StatusCode)
	}
	dir := filepath.Join(data, "logs", "1")
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "list.log"), []byte("Error: no config\n"), 0o644)
	resp := do(t, "GET", r.tcp.URL+"/api/runs/1/log", "", "")
	if b, _ := io.ReadAll(resp.Body); resp.StatusCode != 200 || string(b) != "Error: no config\n" {
		t.Errorf("%d %q", resp.StatusCode, b)
	}
	// Who follows a run that goes on waits for its shards, not for the end of a step's log.
	r.st.PutRun(context.Background(), store.Run{ID: "1", Suite: "e2e", Kind: store.KindSuite, State: store.StatePreparing})
	if resp := do(t, "GET", r.tcp.URL+"/api/runs/1/log?follow=1", "", ""); resp.StatusCode != 404 {
		t.Errorf("following one that prepares: %d", resp.StatusCode)
	}
}

func TestCallerIsALabel(t *testing.T) {
	for in, want := range map[string]string{"": "cli", "  ": "cli", "ana (codex)": "ana (codex)", "a\nb\tc": "a b c"} {
		if got := caller(SubmitRequest{By: in}); got != want {
			t.Errorf("caller(%q) = %q, want %q", in, got, want)
		}
	}
	if got := caller(SubmitRequest{By: "a\x1b[31mb"}); strings.Contains(got, "\x1b") {
		t.Errorf("a terminal escape got through: %q", got)
	}
	if got := caller(SubmitRequest{By: strings.Repeat("x", 500)}); len(got) > 70 {
		t.Errorf("a long one keeps %d characters", len(got))
	}
	if b, _ := json.Marshal(SubmitRequest{}); strings.Contains(string(b), "by") {
		t.Error("an empty by is sent")
	}
}
