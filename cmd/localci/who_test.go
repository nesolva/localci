package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/nesolva/localci/internal/server"
	release "github.com/nesolva/localci/internal/update"
)

func TestRequester(t *testing.T) {
	for _, c := range []struct {
		env  map[string]string
		user string
		want string
	}{
		{nil, "ana", "ana"},
		{map[string]string{"CLAUDECODE": "1"}, "ana", "ana (claude-code)"},
		{map[string]string{"CURSOR_AGENT": "1"}, "ana", "ana (cursor)"},
		{map[string]string{"AI_AGENT": "my-bot"}, "ana", "ana (my-bot)"},
		{map[string]string{"AI_AGENT": "my-bot", "GEMINI_CLI": "1"}, "", "gemini-cli"},
		{map[string]string{"LOCALCI_BY": "bo's agent", "CLAUDECODE": "1"}, "ana", "bo's agent"},
		{nil, "", ""},
	} {
		if got := requester(func(k string) string { return c.env[k] }, c.user); got != c.want {
			t.Errorf("%v %q: %q, want %q", c.env, c.user, got, c.want)
		}
	}
}

// run says who asks, and --by wins over what the environment says.
func TestRunSendsWhoAsks(t *testing.T) {
	var got server.SubmitRequest
	url := onSocket(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(&got)
		json.NewEncoder(w).Encode(server.SubmitResult{Runs: []server.Run{queuedRun()}})
	}))
	t.Setenv("LOCALCI_BY", "from the environment")
	for _, c := range []struct {
		args []string
		want string
	}{{[]string{"run", "--suite", "e2e"}, "from the environment"}, {[]string{"run", "--suite", "e2e", "--by", "ana"}, "ana"}} {
		if _, errb, code := cli(t, url, c.args...); code != 0 || got.By != c.want {
			t.Errorf("%v: by %q, exit %d %s", c.args, got.By, code, errb)
		}
	}
}

func TestLinesSayWhoWhatAndWhen(t *testing.T) {
	r := queuedRun()
	r.RequestedBy, r.Filter, r.Heads[0].Branch = "ana (codex)", `--grep "pay"`, "fix"
	r.StartsInMS, r.UsualMS = 2*60_000, 4*60_000
	running := failedRun()
	running.State, running.Finished = "running", 0
	url := fake(t, map[string]any{
		"GET /api/queue":   server.Queue{Runs: []server.Run{r}},
		"GET /api/runs/42": server.RunDetail{Run: r},
		"GET /api/runs/43": server.RunDetail{Run: running, Now: []server.RunningTest{
			{Shard: 2, Test: "t", Title: "pays", File: "pay.spec.ts", UsualMS: 9000}, {Label: "serial", Test: "u", Title: "global", File: "g.spec.ts"}}},
		"GET /api/runs/43/failures":  server.FailureList{Run: running},
		"POST /api/runs/42/cancel":   server.Run{ID: "42", Suite: "e2e", State: "cancelled", Reason: "cancelled by request"},
		"POST /api/runs/43/cancel":   running,
		"POST /api/runs/nope/cancel": server.Error{Error: "no run nope"},
	})
	for _, c := range []struct {
		args []string
		code int
		want []string
	}{
		{[]string{"queue"}, 0, []string{"fix@a1b2c3", "by ana (codex)", `--grep "pay"`, "(starts in ~2m)"}},
		{[]string{"eta", "42"}, 0, []string{"~6m left (starts in ~2m)", "usually 4m"}},
		{[]string{"show", "43"}, 0, []string{"now: shard 2 · pays · pay.spec.ts · usually 9", "now: serial · global · g.spec.ts\n"}},
		{[]string{"cancel", "42"}, 0, []string{"#42 cancelled"}},
		{[]string{"cancel", "43"}, 0, []string{"stopping"}},
		{[]string{"cancel", "nope"}, 2, []string{"no run nope"}},
		{[]string{"cancel", "nope", "43"}, 2, []string{"no run nope", "stopping"}},
		{[]string{"cancel"}, 2, []string{"usage"}},
	} {
		out, errb, code := cli(t, url, c.args...)
		if code != c.code {
			t.Errorf("%v: exit %d, want %d: %s", c.args, code, c.code, errb)
		}
		for _, w := range c.want {
			if !strings.Contains(out+errb, w) {
				t.Errorf("%v: no %q in %q", c.args, w, out+errb)
			}
		}
	}
}

// With a server up, `update` asks it, and does not hold the terminal while runs finish.
func TestUpdateGoesThroughTheServer(t *testing.T) {
	for _, c := range []struct {
		name   string
		answer any
		after  release.Status
		code   int
		want   string
	}{
		{"waits for runs", release.Status{Current: "0.2.2", Latest: "0.3.0", Phase: release.Installing},
			release.Status{Current: "0.2.2", Latest: "0.3.0", Phase: release.Waiting, Runs: 1}, 0, "restarts when 1 run ends"},
		{"restarted", release.Status{Current: "0.2.2", Latest: "0.3.0", Phase: release.Restarting},
			release.Status{Current: "0.3.0"}, 0, "localci 0.3.0 is running"},
		{"failed", release.Status{Current: "0.2.2", Latest: "0.3.0", Phase: release.Installing},
			release.Status{Current: "0.2.2", Latest: "0.3.0", Phase: release.Failed, Error: "disk full"}, 3, "disk full"},
	} {
		url := fake(t, map[string]any{"POST /api/update": c.answer, "GET /api/update": c.after})
		if out, errb, code := cli(t, url, "update"); code != c.code || !strings.Contains(out+errb, c.want) {
			t.Errorf("%s: exit %d, %q %q", c.name, code, out, errb)
		}
	}
	url := onSocket(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		json.NewEncoder(w).Encode(server.Error{Error: release.ErrNone.Error()})
	}))
	if out, _, code := cli(t, url, "update"); code != 0 || !strings.Contains(out, "is the latest version") {
		t.Errorf("nothing newer: exit %d, %q", code, out)
	}
}
