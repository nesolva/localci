package server

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/nesolva/localci/internal/event"
	"github.com/nesolva/localci/internal/sched"
	"github.com/nesolva/localci/internal/store"
	"github.com/nesolva/localci/internal/suite"
)

// A suite of two repositories, so that a bare path can name a file in both. The handler must also leave the store
// alone and take titles from the latest run it may trust.
func TestMapAnswersFromTheStoreAndWritesNothing(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "state.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	suites, err := suite.ParseYAML([]byte("suites:\n  e2e:\n    repos: [acme/api, acme/web]\n    test: {repo: acme/web, run: \"true\", list: \"true\"}\n"))
	if err != nil {
		t.Fatal(err)
	}
	bus := event.NewBus()
	runner, err := suite.New(suite.Deps{Store: st, Log: event.NewLog(st, bus), Sched: sched.New(1, 0), DataDir: t.TempDir(),
		Suites: suites, RepoURL: func(string) string { return "" }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(runner.Close)

	for _, r := range []struct {
		id, title string
		created   int64
		fork      bool
	}{{"2", "renamed", 2000, false}, {"1", "first name", 1000, false}, {"3", "from a fork", 3000, true}} {
		if err := st.PutRun(ctx, store.Run{ID: r.id, Suite: "e2e", Kind: store.KindSuite, State: store.StatePassed, Created: r.created, Fork: r.fork}); err != nil {
			t.Fatal(err)
		}
		if err := st.PutTest(ctx, store.Test{Run: r.id, ID: "t1", File: "a.spec.ts", Title: r.title, Status: "passed"}); err != nil {
			t.Fatal(err)
		}
	}
	// "gone" has coverage and no stored run that named it.
	if err := st.PutCoverage(ctx, "e2e", []store.CoverageEntry{
		{Test: "t1", Files: []string{"acme/web:src/x.go"}, Commits: map[string]string{"acme/api": "aaa", "acme/web": "www"}, TS: 20},
		{Test: "gone", Files: []string{"acme/api:src/x.go"}, Commits: map[string]string{"acme/api": "old"}, TS: 10},
		// No repository prefix, and a ":" inside the path.
		{Test: "colon", Files: []string{"src/a:b.ts"}, Commits: map[string]string{"acme/api": "old"}, TS: 5},
	}, nil); err != nil {
		t.Fatal(err)
	}

	// data_version moves when any other connection commits anything.
	watch, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { watch.Close() })
	watch.SetMaxOpenConns(1)
	version := func() (v int) {
		if err := watch.QueryRow("PRAGMA data_version").Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	before := version()

	h := New(Deps{Store: st, Bus: bus, Suites: runner}).SocketHandler()
	get := func(query string) (TestMap, int) {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/map?"+query, nil))
		var m TestMap
		json.Unmarshal(w.Body.Bytes(), &m)
		return m, w.Code
	}

	m, code := get("file=./src/x.go&file=acme/api:src/x.go")
	want := []MapFile{
		{Path: "src/x.go", Tests: []MapRef{{ID: "gone"}, {ID: "t1", File: "a.spec.ts", Title: "renamed"}}},
		{Path: "acme/api:src/x.go", Tests: []MapRef{{ID: "gone"}}},
	}
	if code != http.StatusOK || !reflect.DeepEqual(m.Files, want) {
		t.Errorf("files: %d %+v", code, m.Files)
	}
	if m.Learnt != (MapLearnt{Newest: 20, Commit: "www"}) {
		t.Errorf("learnt = %+v, want the newest entry at the test repository's commit", m.Learnt)
	}
	// Only a suite repository is cut off the front of a stored entry, not whatever precedes the first ":".
	if m, _ := get("file=b.ts&file=src/a:b.ts"); len(m.Files) != 2 || len(m.Files[0].Tests) != 0 ||
		!reflect.DeepEqual(m.Files[1].Tests, []MapRef{{ID: "colon"}}) {
		t.Errorf("a path with a colon: %+v", m.Files)
	}
	if m, _ := get("test=t1"); len(m.Tests) != 1 || !reflect.DeepEqual(m.Tests[0].Files, []string{"acme/web:src/x.go"}) {
		t.Errorf("with two repositories a file keeps its repository: %+v", m.Tests)
	}
	// A path no repository file can have must not read as "no test reaches it".
	for _, q := range []string{"file=/src/x.go", "file=../x.go", "file=a&test=t1", ""} {
		if _, code := get(q); code != http.StatusBadRequest {
			t.Errorf("?%s answered %d, want 400", q, code)
		}
	}
	if _, code := get("test=nope"); code != http.StatusNotFound {
		t.Errorf("unknown test answered %d, want 404", code)
	}

	if after := version(); after != before {
		t.Error("answering the map wrote to the store")
	}
}
