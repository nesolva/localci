package trends

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/nesolva/localci/internal/store"
)

func newStore(t *testing.T) *store.Store {
	st, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

// A Wednesday.
var now = time.Date(2026, 3, 11, 12, 0, 0, 0, time.Local)

func put(t *testing.T, st *store.Store, at time.Time, secs int64, sha string, mutate func(*store.Run)) string {
	t.Helper()
	id := fmt.Sprint(at.Unix())
	r := store.Run{ID: id, Suite: "web", Kind: store.KindSuite, State: store.StatePassed, Created: at.UnixMilli(), Started: at.UnixMilli(),
		Finished: at.UnixMilli() + secs*1000, Heads: []byte(`[{"repo":"acme/web","branch":"main","sha":"` + sha + `"}]`)}
	if mutate != nil {
		mutate(&r)
	}
	if err := st.PutRun(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestWeeks(t *testing.T) {
	st := newStore(t)
	day := func(n int) time.Time { return now.AddDate(0, 0, n) }
	put(t, st, day(-9), 10, "a", nil) // Monday of last week
	put(t, st, day(-8), 30, "a", nil)
	red := put(t, st, day(-7), 500, "a", func(r *store.Run) { r.State = store.StateFailed })
	put(t, st, day(-1), 40, "a", nil)
	for i, m := range []func(*store.Run){func(r *store.Run) { r.Filter = "--grep x" }, func(r *store.Run) { r.Affected = true },
		func(r *store.Run) { r.Infra = "no space" }, func(r *store.Run) { r.Fork = true }, func(r *store.Run) { r.State = store.StateCancelled }} {
		put(t, st, day(-1).Add(time.Duration(i+1)*time.Second), 1, "a", m) // none of these says how long the suite takes
	}
	if err := st.PutTest(context.Background(), store.Test{Run: red, Shard: 1, ID: "x", Status: "passed", Retry: 1, Class: "flaky"}); err != nil {
		t.Fatal(err)
	}
	got, err := Of(context.Background(), st, "web", 3, now)
	if err != nil {
		t.Fatal(err)
	}
	want := []Week{{}, {Runs: 3, Passed: 2, UsualMS: 20_000, Flaky: 1}, {Runs: 1, Passed: 1, UsualMS: 40_000}}
	if len(got.Weeks) != 3 || got.Slowdown != nil {
		t.Fatalf("got %+v", got)
	}
	for i, w := range got.Weeks {
		if d := time.UnixMilli(w.Start); d.Weekday() != time.Monday || d.Hour() != 0 {
			t.Errorf("week %d starts %v", i, d)
		}
		w.Start = 0
		if w != want[i] {
			t.Errorf("week %d = %+v, want %+v", i, w, want[i])
		}
	}
}

func TestSinceWhichCommitItIsSlower(t *testing.T) {
	for _, c := range []struct {
		name string
		secs []int64
		at   int // index of the first slow run, -1 for none
	}{
		{"a step up", []int64{60, 62, 58, 61, 90, 93, 89}, 4},
		{"one slow run", []int64{60, 62, 58, 200, 61, 60, 59}, -1},
		{"steady", []int64{60, 62, 58, 61, 63, 60, 59}, -1},
		{"got faster", []int64{90, 93, 89, 60, 62, 58, 61}, -1},
		{"too few to say", []int64{60, 61, 90, 91}, -1},
	} {
		st := newStore(t)
		var ids []string
		for i, s := range c.secs {
			sha := "old"
			if c.at >= 0 && i >= c.at {
				sha = "new"
			}
			ids = append(ids, put(t, st, now.AddDate(0, 0, i-len(c.secs)), s, sha, nil))
		}
		got, err := Of(context.Background(), st, "web", 8, now)
		if err != nil {
			t.Fatal(err)
		}
		d := got.Slowdown
		if c.at < 0 {
			if d != nil {
				t.Errorf("%s: %+v, want none", c.name, d)
			}
			continue
		}
		if d == nil || d.Run != ids[c.at] || d.Before != ids[c.at-1] || len(d.Commits) != 1 || d.Commits[0] != (Change{"acme/web", "main", "old", "new"}) {
			t.Errorf("%s: %+v, want it at %s", c.name, d, ids[c.at])
		}
	}
}
