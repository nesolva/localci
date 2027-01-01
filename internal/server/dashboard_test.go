package server

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nesolva/localci/internal/event"
	"github.com/nesolva/localci/internal/sched"
	"github.com/nesolva/localci/internal/store"
	"github.com/nesolva/localci/internal/suite"
)

func pageKeyOf(t *testing.T, url string) string {
	t.Helper()
	page, _ := io.ReadAll(do(t, "GET", url+"/", "", "").Body)
	_, key, _ := strings.Cut(string(page), `data-key="`)
	key, _, _ = strings.Cut(key, `"`)
	return key
}

// The buttons of a run have the protection of the update button, and stay the only writes of the TCP port. A repeat is
// of the same tests, by whoever sits at the dashboard.
func TestOnlyTheDashboardCanStopAndRepeatARun(t *testing.T) {
	gate := filepath.Join(t.TempDir(), "gate")
	suites, err := suite.ParseYAML([]byte(`suites:
  e2e:
    repos: [acme/web]
    test: {run: "while [ ! -f '` + gate + `' ]; do sleep 0.05; done"}
`))
	if err != nil {
		t.Fatal(err)
	}
	repo := gitRepo(t, "https://github.com/acme/web.git")
	var runner *suite.Runner
	r := newRigWith(t, func(d *Deps) {
		if runner, err = suite.New(suite.Deps{Store: d.Store, Log: event.NewLog(d.Store, d.Bus), Sched: sched.New(2, 0), DataDir: d.DataDir,
			Suites: suites, RepoURL: func(string) string { return repo }}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(runner.Close)
		d.Suites = runner
	})
	id, err := runner.Submit(suite.Request{Suite: "e2e", Trigger: "manual", RequestedBy: "ana", Tests: suite.Filter{Grep: "cart"}})
	if err != nil {
		t.Fatal(err)
	}
	key := pageKeyOf(t, r.tcp.URL)
	for _, c := range []struct {
		name, path, origin, key string
		want                    int
	}{
		{"another site", "/runs/" + id + "/cancel", "https://evil.example", key, 403},
		{"no key", "/runs/" + id + "/cancel", r.tcp.URL, "", 403},
		{"the API's own cancel", "/api/runs/" + id + "/cancel", r.tcp.URL, key, 403},
		{"the API's own retry", "/api/runs/" + id + "/retry", r.tcp.URL, key, 403},
		{"starting a run", "/api/runs", r.tcp.URL, key, 403},
		{"retry from another site", "/runs/" + id + "/retry", "https://evil.example", key, 403},
		{"retry of what failed from another site", "/runs/" + id + "/retry-failed", "https://evil.example", key, 403},
	} {
		if code, body := press(t, r.tcp.URL+c.path, c.origin, c.key); code != c.want {
			t.Errorf("%s: %d %s, want %d", c.name, code, body, c.want)
		}
	}
	if run, _ := r.st.Run(t.Context(), id); store.Terminal(run.State) {
		t.Fatalf("run %s ended: %s", id, run.State)
	}
	if code, body := press(t, r.tcp.URL+"/runs/"+id+"/cancel", r.tcp.URL, key); code/100 != 2 {
		t.Fatalf("cancel: %d %s", code, body)
	}
	if run, err := runner.Wait(t.Context(), id); err != nil || run.State != store.StateCancelled {
		t.Fatalf("run = %+v, %v", run, err)
	}
	code, body := press(t, r.tcp.URL+"/runs/"+id+"/retry", r.tcp.URL, key)
	var res SubmitResult
	if json.Unmarshal([]byte(body), &res); code/100 != 2 || len(res.Runs) != 1 {
		t.Fatalf("retry: %d %s", code, body)
	}
	again, _ := r.st.Run(t.Context(), res.Runs[0].ID)
	if first, _ := r.st.Run(t.Context(), id); again.Filter != first.Filter || again.Filter == "" || again.RequestedBy != "dashboard" {
		t.Errorf("repeated %q by %q, want %q by the dashboard", again.Filter, again.RequestedBy, first.Filter)
	}
	os.WriteFile(gate, nil, 0o644)
	runner.Wait(t.Context(), again.ID)

	// Only what failed: a run of a checkout with failed tests, and no other.
	for _, run := range []store.Run{
		{ID: "90", Heads: json.RawMessage(`[{"repo":"acme/web","branch":"main"}]`)},
		{ID: "91", Heads: json.RawMessage(`[{"repo":"acme/web","pr":7}]`)},
		{ID: "92"},
	} {
		run.Suite, run.Kind, run.State = "e2e", store.KindSuite, store.StateFailed
		if err := r.st.PutRun(t.Context(), run); err != nil {
			t.Fatal(err)
		}
		if run.ID != "92" {
			if err := r.st.PutTest(t.Context(), store.Test{Run: run.ID, Shard: 1, ID: "x", Title: "x", Status: "failed"}); err != nil {
				t.Fatal(err)
			}
		}
	}
	for id, want := range map[string]int{"91": 409, "92": 400} {
		if code, body := press(t, r.tcp.URL+"/runs/"+id+"/retry-failed", r.tcp.URL, key); code != want {
			t.Errorf("retry-failed of %s: %d %s, want %d", id, code, body, want)
		}
	}
	code, body = press(t, r.tcp.URL+"/runs/90/retry-failed", r.tcp.URL, key)
	res = SubmitResult{}
	if json.Unmarshal([]byte(body), &res); code/100 != 2 || len(res.Runs) != 1 {
		t.Fatalf("retry-failed: %d %s", code, body)
	}
	if got, _ := r.st.Run(t.Context(), res.Runs[0].ID); got.Filter != "--failed 90" || got.RequestedBy != "dashboard" {
		t.Errorf("repeated %q by %q, want --failed 90 by the dashboard", got.Filter, got.RequestedBy)
	}
	runner.Wait(t.Context(), res.Runs[0].ID)
}

func TestRunsAreFoundByWhoBranchAndState(t *testing.T) {
	srv, st := newServer(t)
	for _, r := range []store.Run{
		{ID: "1", Suite: "e2e", State: store.StatePassed, RequestedBy: "ana", Heads: []byte(`[{"repo":"acme/web","branch":"fix-cart"}]`)},
		{ID: "2", Suite: "e2e", State: store.StateFailed, RequestedBy: "bo", Heads: []byte(`[{"repo":"acme/web","branch":"main"}]`)},
		{ID: "3", Suite: "e2e", State: store.StateRunning, RequestedBy: "ana"},
	} {
		r.Kind = store.KindSuite
		if err := st.PutRun(t.Context(), r); err != nil {
			t.Fatal(err)
		}
	}
	for q, want := range map[string]string{"by=ana": "3 1", "branch=cart": "1", "state=failed": "2", "state=active": "3", "by=ana&state=passed": "1", "q=%232": "2"} {
		var l RunList
		getJSON(t, srv.URL+"/api/runs?"+q, &l)
		var ids []string
		for _, r := range l.Runs {
			ids = append(ids, r.ID)
		}
		if got := strings.Join(ids, " "); got != want {
			t.Errorf("%s: %q, want %q", q, got, want)
		}
	}
	if resp := do(t, "GET", srv.URL+"/api/runs?state=green", "", ""); resp.StatusCode != 400 {
		t.Errorf("a state that does not exist: %d", resp.StatusCode)
	}
}

func TestCompareAndTrendsOverTheAPI(t *testing.T) {
	srv, st := newServer(t)
	at := time.Now().UnixMilli() - 60_000
	for id, status := range map[string]string{"1": "passed", "2": "failed"} {
		state := store.StatePassed
		if status == "failed" {
			state = store.StateFailed
		}
		if err := st.PutRun(t.Context(), store.Run{ID: id, Suite: "e2e", Kind: store.KindSuite, State: state, Created: at + int64(id[0]), Started: at, Finished: at + 5000}); err != nil {
			t.Fatal(err)
		}
		if err := st.PutTest(t.Context(), store.Test{Run: id, Shard: 1, ID: "a", Title: "pays", File: "pay.spec.ts", Status: status}); err != nil {
			t.Fatal(err)
		}
	}
	var c Comparison
	getJSON(t, srv.URL+"/api/compare?to=2", &c)
	if c.From.ID != "1" || c.To.ID != "2" || len(c.Broke) != 1 || c.Broke[0].Title != "pays" {
		t.Errorf("comparison = %+v", c)
	}
	var tr Trends
	getJSON(t, srv.URL+"/api/trends?weeks=2", &tr)
	if len(tr.Suites) != 1 || len(tr.Suites[0].Weeks) != 2 || tr.Suites[0].Weeks[1].Runs+tr.Suites[0].Weeks[0].Runs != 2 {
		t.Errorf("trends = %+v", tr)
	}
	for path, want := range map[string]int{"/api/compare?to=1": 409, "/api/compare?to=9": 404, "/api/compare?from=9&to=1": 404,
		"/api/trends?weeks=0": 400, "/api/trends?weeks=x": 400, "/api/trends?suite=nope": 404} {
		if resp := do(t, "GET", srv.URL+path, "", ""); resp.StatusCode != want {
			t.Errorf("%s: %d, want %d", path, resp.StatusCode, want)
		}
	}
}

// The dashboard and the API give the same reasons, and a restart to come explains itself.
func TestWhyARunWaitsForTheOnesOfItsSuiteAndForAnUpdate(t *testing.T) {
	runs := []Run{{ID: "1", Suite: "e2e", Kind: "suite", State: "running"}, {ID: "2", Suite: "e2e", Kind: "suite", State: "queued"},
		{ID: "3", Suite: "e2e", Kind: "suite", State: "queued"}, {ID: "4", Suite: "api", Kind: "suite", State: "queued"}}
	explainWaits(runs, sched.Stats{}, false)
	if runs[0].Waiting != nil || runs[1].Waiting == nil || runs[1].Waiting.Detail != "#1 goes first" || runs[2].Waiting.Detail != "#2 goes first" || runs[3].Waiting != nil {
		t.Errorf("waits = %+v %+v %+v %+v", runs[0].Waiting, runs[1].Waiting, runs[2].Waiting, runs[3].Waiting)
	}
	for i := range runs {
		runs[i].Waiting = nil
	}
	explainWaits(runs, sched.Stats{}, true)
	if runs[0].Waiting != nil || runs[3].Waiting == nil || runs[3].Waiting.Why != "update" {
		t.Errorf("held: %+v", runs[3].Waiting)
	}
}
