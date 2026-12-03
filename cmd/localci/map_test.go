package main

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nesolva/localci/internal/event"
	"github.com/nesolva/localci/internal/sched"
	"github.com/nesolva/localci/internal/server"
	"github.com/nesolva/localci/internal/store"
	"github.com/nesolva/localci/internal/suite"
)

// mapServer is a server with one suite, e2e, whose yaml mapping has the extra keys given.
func mapServer(t *testing.T, extra string) (string, *store.Store) {
	t.Helper()
	suites, err := suite.ParseYAML([]byte("suites:\n  e2e:\n    repos: [acme/web]\n    test: {run: \"true\", list: \"true\"}\n" + extra))
	if err != nil {
		t.Fatal(err)
	}
	return realServer(t, func(d *server.Deps) {
		r, err := suite.New(suite.Deps{Store: d.Store, Log: event.NewLog(d.Store, d.Bus), Sched: sched.New(1, 0),
			DataDir: t.TempDir(), Suites: suites, RepoURL: func(string) string { return "" }})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(r.Close)
		d.Suites = r
	})
}

// seedTests stores one run of three tests: t1 reaches the cart, t2 does not, t3 was never measured.
func seedTests(t *testing.T, st *store.Store) {
	t.Helper()
	if err := st.PutRun(t.Context(), store.Run{ID: "1", Suite: "e2e", Kind: store.KindSuite, State: store.StatePassed}); err != nil {
		t.Fatal(err)
	}
	for _, c := range [][3]string{
		{"t1", "tests/cart.spec.ts", "checkout › pays with saved card"},
		{"t2", "tests/auth.spec.ts", "login › signs in"},
		{"t3", "tests/refund.spec.ts", "refund › returns the full amount"},
	} {
		if err := st.PutTest(t.Context(), store.Test{Run: "1", ID: c[0], File: c[1], Title: c[2], Status: "passed"}); err != nil {
			t.Fatal(err)
		}
	}
}

func seedCoverage(t *testing.T, st *store.Store) {
	t.Helper()
	at := func(day int) int64 { return time.Date(2026, 3, day, 10, 30, 0, 0, time.UTC).UnixMilli() }
	if err := st.PutCoverage(t.Context(), "e2e", []store.CoverageEntry{
		{Test: "t1", Files: []string{"acme/web:src/cart.ts", "acme/web:src/pay.ts"}, Commits: map[string]string{"acme/web": "a1b2c3d4e5f6"}, TS: at(2)},
		{Test: "t2", Files: []string{"acme/web:src/login.ts"}, Commits: map[string]string{"acme/web": "0f0f0f0f0f0f"}, TS: at(1)},
	}, nil); err != nil {
		t.Fatal(err)
	}
}

func TestMapGoldens(t *testing.T) {
	url, st := mapServer(t, "")
	seedTests(t, st)
	seedCoverage(t, st)
	for _, c := range []struct {
		golden string
		args   []string
	}{
		{"map_file.txt", []string{"map", "--file", "src/cart.ts", "src/unused.ts"}},
		{"map_file.json", []string{"map", "--file", "src/cart.ts", "--file", "src/unused.ts", "--json"}},
		{"map_test.txt", []string{"map", "--test", "t1", "t3"}},
		{"map_test.json", []string{"map", "--test", "t1", "--test", "t3", "--json"}},
	} {
		t.Run(c.golden, func(t *testing.T) {
			out, code := realCLI(t, url, c.args...)
			if code != exitOK {
				t.Fatalf("exit %d: %s", code, out)
			}
			golden(t, c.golden, out)
		})
	}
}

// Without a backend and without anything from the runner there is no map, and saying "no test reaches it" would be
// read as a fact. A backend that has not measured anything yet is configured: its tests are unmeasured.
func TestMapSaysWhenNoCoverageIsConfigured(t *testing.T) {
	url, st := mapServer(t, "")
	seedTests(t, st)
	for _, args := range [][]string{{"map", "--file", "src/cart.ts"}, {"map", "--test", "t1"}} {
		if out, code := realCLI(t, url, args...); code != exitOK || out != "no coverage is configured for suite e2e\n" {
			t.Errorf("%v: exit %d: %q", args, code, out)
		}
	}

	url, st = mapServer(t, "    stack: [{name: api, repo: acme/web, run: \"true\", ready: {log: up}}]\n    coverage: [{stack: api, dump: \"true\", format: files}]\n")
	seedTests(t, st)
	out, code := realCLI(t, url, "map", "--file", "src/cart.ts")
	want := "no test known to reach src/cart.ts\n3 of 3 tests have no coverage yet: they could reach it\nno coverage learnt yet\n" +
		"tests run on workers are not measured: this suite's coverage backends are collected on this machine only\n"
	if code != exitOK || out != want {
		t.Errorf("a backend with nothing measured yet: exit %d: %q", code, out)
	}
}

func TestMapUsageErrors(t *testing.T) {
	url, st := mapServer(t, "")
	seedTests(t, st)
	seedCoverage(t, st)
	nowhere := filepath.Join(t.TempDir(), "none.sock")
	for _, c := range []struct {
		name, socket, says string
		args               []string
		code               int
	}{
		{"unknown test", url, "unknown test t9", []string{"--test", "t1", "t9"}, exitUsage},
		{"neither flag", nowhere, "exactly one of the two", nil, exitUsage},
		{"both flags", nowhere, "exactly one of the two", []string{"--file", "a", "--test", "t1"}, exitUsage},
		{"empty value", nowhere, "--file needs a value", []string{"--file", ""}, exitUsage},
		{"unknown suite", url, `unknown suite "web"`, []string{"--suite", "web", "--file", "a"}, exitUsage},
		{"daemon down", nowhere, "localci is not running (nothing answers on " + nowhere + ")", []string{"--file", "a"}, exitInfra},
	} {
		out, errs, code := cli(t, c.socket, append([]string{"map"}, c.args...)...)
		if code != c.code || !strings.Contains(errs, c.says) || out != "" {
			t.Errorf("%s: exit %d, stdout %q, stderr %q", c.name, code, out, errs)
		}
	}
}
