package web

import (
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/nesolva/localci/internal/store"
	"github.com/nesolva/localci/internal/update"
)

// The overview answers the questions of someone who waits: which run, whose, of what, what it does now, how long still.
func TestOverviewSaysWhoseRunWhatItTestsWhatRunsNowAndHowLong(t *testing.T) {
	f := newFixture(t)
	now := time.Now().UnixMilli()
	heads := []byte(`[{"repo":"acme/web","branch":"fix-cart","sha":"a1b2c3d4e5f6","dir":"/work/web","dirty":true}]`)
	must(t, f.st.PutRun(ctx, store.Run{ID: "1", Suite: "web", Kind: store.KindSuite, State: store.StatePassed, Created: 1, Started: now - 60_000, Finished: now - 40_000}))
	must(t, f.st.PutRun(ctx, store.Run{ID: "2", Suite: "web", Kind: store.KindSuite, State: store.StateRunning, Heads: heads,
		Trigger: "manual", RequestedBy: "ana (claude-code)", Created: now - 9000, Started: now - 8000}))
	must(t, f.st.PlanTests(ctx, []store.Test{{Run: "2", Shard: 1, ID: "a", Title: "pays"}, {Run: "2", Shard: 1, ID: "b", Title: "refunds"}, {Run: "2", Shard: 2, ID: "c", Title: "logs in"}}))
	must(t, f.st.PutTest(ctx, store.Test{Run: "2", Shard: 1, ID: "a", Title: "pays <now>", File: "pay.spec.ts", Status: store.TestRunning, Started: now - 7000}))
	must(t, f.st.PutTest(ctx, store.Test{Run: "2", Shard: 2, ID: "c", Title: "logs in", Status: "passed", MS: 4000, Started: now - 7500}))
	for id, ms := range map[string]int64{"a": 2000, "b": 6000, "c": 4000} {
		must(t, f.st.RecordDuration(ctx, id, ms))
	}
	must(t, f.st.PutRun(ctx, store.Run{ID: "3", Suite: "web", Kind: store.KindSuite, State: store.StateQueued, Heads: heads,
		Trigger: "manual", RequestedBy: "bo", Filter: `--grep "cart"`, Created: now - 1000}))
	srv := serve(t, f)
	_, page, _ := get(t, srv, "/")
	mustContain(t, page, "#2", "manual · ana (claude-code)", "web fix-cart@a1b2c3d &#43; changes", "1 of 3 tests", "0/2", "1/1",
		"pays &lt;now&gt;", "/ 2.0 s", "~6 s left", "usually 20 s", "warn-text", // the running test is well past its usual time
		"#3", "manual · bo", `<code class="filter">--grep &#34;cart&#34;</code>`, "starts in", "~6 s</time>",
		"<title>1/3 web · localci</title>")

	_, page, _ = get(t, srv, "/runs/2")
	mustContain(t, page, "#2", "ana (claude-code)", "1 of 3 tests", "pays &lt;now&gt;", "~6 s left", "usually 20 s")
	if strings.Contains(page, "Slowest tests") {
		t.Error("ranks the tests of a run that is not over")
	}
}

// A red run says what kind of red: only a failed test is a failed test.
func TestRecentRunsSayHowTheyEnded(t *testing.T) {
	f := newFixture(t)
	now := time.Now().UnixMilli()
	put := func(r store.Run) {
		r.Suite, r.Kind, r.Created, r.Finished = "web", store.KindSuite, now-90_000, now
		must(t, f.st.PutRun(ctx, r))
	}
	put(store.Run{ID: "1", State: store.StateFailed, Infra: "the app never answered", Started: now - 30_000})
	put(store.Run{ID: "2", State: store.StateFailed, Outcome: store.OutcomeTimeout, Started: now - 30_000})
	put(store.Run{ID: "3", State: store.StateFailed, Outcome: store.OutcomeNoTests})
	put(store.Run{ID: "4", State: store.StatePassed, Started: now - 60_000})
	for _, id := range []string{"5", "6", "7"} {
		put(store.Run{ID: id, State: store.StatePassed, Started: now - 20_000})
	}
	put(store.Run{ID: "9", State: store.StatePassed, Affected: true, Started: now - 80_000}) // has no usual time, nor says so for the rest
	put(store.Run{ID: "8", State: store.StatePassed})                                        // nothing ran, so there is no time to compare
	_, page, _ := get(t, serve(t, f), "/")
	mustContain(t, page, ">infrastructure<", "the app never answered", ">timed out<", ">no test matched<")
	if strings.Contains(page, "0 failed") {
		t.Error("a run with no failed test says 0 failed")
	}
	if n := strings.Count(page, "usually 20 s"); n != 1 {
		t.Errorf("%d runs stand out as slow, want only the one of 60 s", n)
	}
}

func TestFinishedRunListsItsSlowestTests(t *testing.T) {
	f := newFixture(t)
	run, _ := seedStory(t, f)
	_, page, _ := get(t, serve(t, f), "/runs/"+run)
	list := between(page, "Slowest tests", "</ul>")
	if a, b := strings.Index(list, "places"), strings.Index(list, "Home loads"); a < 0 || b < a {
		t.Errorf("slowest first: %d, %d in %q", a, b, list)
	}
}

// The browser keeps a static file for good, under an address that changes with its content.
func TestStaticFilesAreCachedByContent(t *testing.T) {
	f := newFixture(t)
	srv := serve(t, f)
	_, page, _ := get(t, srv, "/")
	for _, name := range []string{"app.css", "app.js"} {
		url := regexp.MustCompile(`/static/` + regexp.QuoteMeta(name) + `\?v=[0-9a-f]{12}`).FindString(page)
		if url == "" {
			t.Fatalf("the page does not link %s by content", name)
		}
		if code, _, h := get(t, srv, url); code != 200 || !strings.Contains(h.Get("Cache-Control"), "immutable") {
			t.Errorf("%s: %d %q", url, code, h.Get("Cache-Control"))
		}
		for _, other := range []string{"/static/" + name, "/static/" + name + "?v=000000000000"} {
			if code, _, h := get(t, srv, other); code != 200 || h.Get("Cache-Control") != "no-cache" {
				t.Errorf("%s: %d %q", other, code, h.Get("Cache-Control"))
			}
		}
	}
}

func TestUpdateBanner(t *testing.T) {
	f := newFixture(t)
	var st update.Status
	srv := serve(t, f, WithActions("k3y"), WithUpdate("0.2.2", func() update.Status { return st }))
	button, later := "data-update-go", "data-update-later"
	for _, c := range []struct {
		name        string
		st          update.Status
		want, avoid []string
	}{
		{"nothing newer", update.Status{Current: "0.2.2"}, []string{`data-version="0.2.2"`}, []string{button, later, "is available"}},
		{"available", update.Status{Current: "0.2.2", Latest: "0.3.0", Phase: update.Available, Notes: "https://github.com/x"},
			[]string{"localci 0.3.0 is available", "Update and restart", "What's new", `data-key="k3y"`, button, later}, nil},
		{"by hand", update.Status{Latest: "0.3.0", Phase: update.Available, Command: "curl x | sh"}, []string{"curl x | sh", "data-copy", later}, []string{button}},
		{"installing", update.Status{Latest: "0.3.0", Phase: update.Installing}, []string{"Installing localci 0.3.0"}, []string{button, later}},
		{"waiting", update.Status{Latest: "0.3.0", Phase: update.Waiting, Runs: 2}, []string{"is installed", "the 2 runs that are going end"}, []string{button, later}},
		{"failed", update.Status{Latest: "0.3.0", Phase: update.Failed, Error: "no <space> left"}, []string{"no &lt;space&gt; left", "Try again", button}, nil},
	} {
		st = c.st
		code, page, _ := get(t, srv, "/")
		if code != http.StatusOK {
			t.Fatalf("%s: %d", c.name, code)
		}
		for _, w := range c.want {
			if !strings.Contains(page, w) {
				t.Errorf("%s: the page lacks %q", c.name, w)
			}
		}
		for _, w := range c.avoid {
			if strings.Contains(page, w) {
				t.Errorf("%s: the page has %q", c.name, w)
			}
		}
	}
}

// Names come from tests and flows: the hand-written bars escape them like the templates do.
func TestBarsEscapeWhatTheyDraw(t *testing.T) {
	got := string(bars(`r"1`, []testBar{{ID: `a/"b`, Left: 1, Width: 2, Class: "pass", Tip: `x"><script>`, Steps: []stepSeg{{Class: "k-step", Tip: `<b>'`, Flows: `"f`}}}}))
	want := `<a class="test pass" style="left:1.000%;width:2.000%" data-tip="x&#34;&gt;&lt;script&gt;" href="/runs/r%221/tests/a%2F%22b" aria-label="x&#34;&gt;&lt;script&gt;">` +
		`<i class="step k-step" style="left:0.000%;width:0.000%" data-tip="&lt;b&gt;&#39;" data-flows="&#34;f"></i></a>`
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

// The Runs page keeps its filters from page to page, and says what is chosen.
func TestRunsPageFindsAndPages(t *testing.T) {
	f := newFixture(t)
	for i := range 60 {
		by := "ana & co"
		if i%2 == 1 {
			by = "bo"
		}
		must(t, f.st.PutRun(ctx, store.Run{ID: fmt.Sprint(i + 1), Suite: "web", Kind: store.KindSuite, State: store.StatePassed, RequestedBy: by,
			Created: int64(i + 1), Started: 1, Finished: 2, Heads: []byte(`[{"repo":"acme/web","branch":"<b>main"}]`)}))
	}
	srv := serve(t, f)
	_, page, _ := get(t, srv, "/runs")
	mustContain(t, page, "1–50 of 60", `href="/runs?page=2"`, "<option>bo</option>", "&lt;b&gt;main")
	if strings.Contains(page, "<b>main") {
		t.Error("a branch name is markup")
	}
	_, page, _ = get(t, srv, "/runs?page=2&by=ana+%26+co")
	mustContain(t, page, "No run matches.") // 30 of them fit on the first page
	_, page, _ = get(t, srv, "/runs?by=ana+%26+co")
	mustContain(t, page, "1–30 of 30", "<option selected>ana &amp; co</option>", ">Clear<")
	_, page, _ = get(t, srv, "/runs?page=2")
	mustContain(t, page, "51–60 of 60", `href="/runs?page=1"`)
}

func TestComparePage(t *testing.T) {
	f := newFixture(t)
	for i, status := range []string{"passed", "failed"} {
		id := fmt.Sprint(i + 1)
		must(t, f.st.PutRun(ctx, store.Run{ID: id, Suite: "web", Kind: store.KindSuite, State: status, Created: int64(i + 1), Started: 1, Finished: 2}))
		must(t, f.st.PutTest(ctx, store.Test{Run: id, Shard: 1, ID: "a", Title: "pays", File: "pay.spec.ts", Status: status}))
	}
	must(t, f.st.PutRun(ctx, store.Run{ID: "3", Suite: "api", Kind: store.KindSuite, State: store.StatePassed, Created: 3}))
	srv := serve(t, f)
	_, page, _ := get(t, srv, "/runs/2")
	mustContain(t, page, `href="/compare?from=1&amp;to=2"`)
	_, page, _ = get(t, srv, "/compare?to=2")
	mustContain(t, page, "1 broke", `href="/runs/2/tests/a"`)
	_, page, _ = get(t, srv, "/compare?to=1")
	mustContain(t, page, "Nothing to compare")
	_, page, _ = get(t, srv, "/compare?from=1&to=3")
	mustContain(t, page, "compare two runs of the same suite")
	if code, _, _ := get(t, srv, "/compare?to=9"); code != 404 {
		t.Errorf("a run that does not exist: %d", code)
	}
}

func TestTrendsPage(t *testing.T) {
	f := newFixture(t)
	srv := serve(t, f)
	_, page, _ := get(t, srv, "/trends")
	mustContain(t, page, "Trends show up once a whole suite has run")
	now := time.Now()
	for i := range 8 {
		ms, sha, at := int64(60_000), "aaaaaaaaaa", now.Add(time.Duration(i-9)*time.Hour).UnixMilli()
		if i >= 4 {
			ms, sha = 90_000, "bbbbbbbbbb"
		}
		must(t, f.st.PutRun(ctx, store.Run{ID: fmt.Sprint(i + 1), Suite: "web", Kind: store.KindSuite, State: store.StatePassed, Created: at,
			Started: at, Finished: at + ms, Heads: []byte(`[{"repo":"acme/web","sha":"` + sha + `"}]`)}))
	}
	_, page, _ = get(t, srv, "/trends")
	mustContain(t, page, "Slower since", `href="/compare?from=4&amp;to=5"`, "acme/web aaaaaaa..bbbbbbb", "runs passed", "Show as a table", "No run had a flaky test.")
	if strings.Contains(page, "No run passed in these weeks.") {
		t.Error("a suite that passes is said not to")
	}
}

// A page has the buttons only where they do something: a server that takes them, and a run they fit.
func TestTheButtonsOfARun(t *testing.T) {
	f := newFixture(t)
	must(t, f.st.PutRun(ctx, store.Run{ID: "1", Suite: "web", Kind: store.KindSuite, State: store.StateFailed, Created: 1, Finished: 2}))
	must(t, f.st.PutRun(ctx, store.Run{ID: "2", Suite: "web", Kind: store.KindSuite, State: store.StateFailed, Trigger: "explore", Created: 2, Finished: 3}))
	must(t, f.st.PutRun(ctx, store.Run{ID: "3", Suite: "web", Kind: store.KindSuite, State: store.StateQueued, Created: 3}))
	waits := func(active []store.Run) map[string]string { return map[string]string{active[0].ID: "load 9 is over 6"} }
	with, without := serve(t, f, WithActions("k3y"), WithWaits(waits)), serve(t, f)
	for path, want := range map[string]string{"/": "/runs/3/cancel", "/runs/3": "/runs/3/cancel", "/runs/1": "/runs/1/retry", "/runs/2": ""} {
		_, page, _ := get(t, with, path)
		if want != "" {
			mustContain(t, page, `data-post="`+want+`"`, `data-key="k3y"`)
		} else if strings.Contains(page, "data-post") {
			t.Errorf("%s has a button", path)
		}
		if _, page, _ = get(t, without, path); strings.Contains(page, "data-post") {
			t.Errorf("%s has a button nobody answers", path)
		}
	}
	for _, path := range []string{"/", "/runs/3"} {
		_, page, _ := get(t, with, path)
		mustContain(t, page, "waiting: load 9 is over 6")
	}
}

// What failed can run again alone when the run was of a checkout; the status of a pull request is of the whole suite.
func TestOnlyACheckoutsRunOffersJustWhatFailed(t *testing.T) {
	f := newFixture(t)
	for id, heads := range map[string]string{"1": `[{"repo":"acme/web","dir":"/src/web"}]`, "2": `[{"repo":"acme/web","pr":7}]`, "3": `[{"repo":"acme/web"}]`} {
		must(t, f.st.PutRun(ctx, store.Run{ID: id, Suite: "web", Kind: store.KindSuite, State: store.StateFailed, Heads: []byte(heads), Created: 1, Finished: 2}))
		if id != "3" {
			must(t, f.st.PutTest(ctx, store.Test{Run: id, Shard: 1, ID: "a", Title: "a", Status: "failed"}))
		}
	}
	srv := serve(t, f, WithActions("k3y"))
	for id, want := range map[string]bool{"1": true, "2": false, "3": false} {
		_, page, _ := get(t, srv, "/runs/"+id)
		if got := strings.Contains(page, `data-post="/runs/`+id+`/retry-failed"`); got != want {
			t.Errorf("run %s offers only what failed: %v, want %v", id, got, want)
		}
	}
}

// The verdict of triage reads as sentences, with the command that applies its patch, and the failing line is in the
// checkout and not in the copy the test ran in.
func TestAFailedTestSaysWhyInWords(t *testing.T) {
	f := newFixture(t)
	must(t, f.st.PutRun(ctx, store.Run{ID: "8", Suite: "web", Kind: store.KindSuite, State: store.StateFailed, Created: 1, Finished: 2,
		Heads: []byte(`[{"repo":"acme/web","dir":"/src/web"}]`)}))
	must(t, f.st.PutTest(ctx, store.Test{Run: "8", Shard: 1, ID: "a", Title: "a", Status: "failed", Class: "test-bug",
		Failure:  []byte(`{"location":"/data/workspaces/web/acme__web/tests/pay.spec.ts:9"}`),
		Evidence: []byte(`{"lines":["no button is named Pay"],"note":"ran 2 times","patch":{"file":"tests/pay.spec.ts","from":"Pay","to":"Place order"}}`)}))
	_, page, _ := get(t, serve(t, f), "/runs/8/tests/a")
	mustContain(t, page, "<li>no button is named Pay</li>", "<li>ran 2 times</li>", "localci triage 8 --apply", "/src/web/tests/pay.spec.ts:9")
	if strings.Contains(page, `&#34;lines&#34;`) {
		t.Error("the evidence is shown as JSON")
	}
}

// Where the number of lanes moves, the overview has a line for each lane that is open and none for a planned shard that
// never opened or a lane that left; the tests nobody has taken count only in the whole.
func TestOverviewShowsTheLanesThatAreOpen(t *testing.T) {
	f := newFixture(t)
	now := time.Now().UnixMilli()
	must(t, f.st.PutRun(ctx, store.Run{ID: "1", Suite: "web", Kind: store.KindSuite, State: store.StateRunning, Created: now - 9000, Started: now - 8000}))
	for kind, data := range map[string]string{
		"run.planned":   `{"tests":6,"shards":4,"pooled":4,"mode":"slow","max":16}`,
		"lanes.changed": `{"lanes":1,"max":16,"why":"load 19.0 is over 18.0"}`,
	} {
		_, err := f.st.AppendEvent(ctx, store.Event{Run: "1", Kind: kind, Data: []byte(data)})
		must(t, err)
	}
	var planned []store.Test
	for i, id := range []string{"a", "b", "c", "d", "e", "g"} {
		planned = append(planned, store.Test{Run: "1", Shard: i%4 + 1, ID: id, Title: "case " + id})
	}
	must(t, f.st.PlanTests(ctx, planned))
	must(t, f.st.PutShard(ctx, store.Shard{Run: "1", N: 2, State: store.StatePassed}))
	must(t, f.st.PutShard(ctx, store.Shard{Run: "1", N: 5, State: store.StateRunning}))
	must(t, f.st.PutTest(ctx, store.Test{Run: "1", Shard: 2, ID: "a", Title: "case a", Status: "passed", MS: 1000, Started: now - 7000}))
	must(t, f.st.PutTest(ctx, store.Test{Run: "1", Shard: 5, ID: "b", Title: "case b", Status: "failed", MS: 1000, Started: now - 5000}))
	must(t, f.st.PutTest(ctx, store.Test{Run: "1", Shard: 5, ID: "c", Title: "case c", Status: store.TestRunning, Started: now - 1000}))
	srv := serve(t, f)
	_, page, _ := get(t, srv, "/")
	mustContain(t, page, "2 of 6 tests", "slow mode", "1 of 16 lanes · load 19.0 is over 18.0", "Shard 5", "1 done", "case c")
	for _, no := range []string{"Shard 1<", "Shard 2<", "Shard 3<", "Shard 4<", "waiting for its first test"} {
		if strings.Contains(page, no) {
			t.Errorf("the overview shows %q", no)
		}
	}
	_, page, _ = get(t, srv, "/runs/1")
	mustContain(t, page, "2 of 6 tests", "1 of 16 lanes · load 19.0 is over 18.0", "case c")
}
