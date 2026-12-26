package compare

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/nesolva/localci/internal/store"
)

func TestWhatChangedBetweenTwoRuns(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	run := func(id, suite, filter, state string, created int64) store.Run {
		r := store.Run{ID: id, Suite: suite, Kind: store.KindSuite, State: state, Filter: filter, Created: created, Started: created, Finished: created + 1}
		if err := st.PutRun(ctx, r); err != nil {
			t.Fatal(err)
		}
		return r
	}
	test := func(run, id, status string, ms int64) {
		if err := st.PutTest(ctx, store.Test{Run: run, Shard: 1, ID: id, Title: id, File: "a.spec.ts", Status: status, MS: ms}); err != nil {
			t.Fatal(err)
		}
	}
	old := run("1", "web", "", store.StateFailed, 10)
	partial := run("2", "web", "--grep x", store.StatePassed, 20)
	broken := run("3", "web", "", store.StateFailed, 30) // no test ran
	last := run("4", "web", "", store.StateFailed, 40)
	other := run("5", "api", "", store.StatePassed, 50)
	for id, s := range map[string][2]string{"breaks": {"passed", "failed"}, "heals": {"timedOut", "passed"}, "hangs": {"passed", "timedOut"}, "stays red": {"failed", "failed"},
		"new": {"", "passed"}, "gone": {"passed", ""}, "same": {"passed", "passed"}} {
		if s[0] != "" {
			test("1", id, s[0], 900)
		}
		if s[1] != "" {
			test("4", id, s[1], 1000)
		}
	}
	for id, ms := range map[string][2]int64{"slower": {2000, 5000}, "slowest": {2000, 9000}, "faster": {9000, 2000}, "small": {100, 900}, "noise": {10_000, 12_000}} {
		test("1", id, "passed", ms[0])
		test("4", id, "passed", ms[1])
	}
	test("2", "same", "passed", 1)

	prev, ok, err := Previous(ctx, st, last)
	if err != nil || !ok || prev.ID != "1" {
		t.Fatalf("previous = %+v, %v, %v; want 1: 3 ran nothing and 2 ran another part", prev, ok, err)
	}
	for _, r := range []store.Run{old, partial, other} {
		if p, ok, _ := Previous(ctx, st, r); ok {
			t.Errorf("run %s has %s before it, want none", r.ID, p.ID)
		}
	}
	res, err := Runs(ctx, st, old, last)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		got  []Test
		want []string
	}{{"broke", res.Broke, []string{"breaks", "hangs"}}, {"fixed", res.Fixed, []string{"heals"}}, {"failing", res.Failing, []string{"stays red"}},
		{"slower", res.Slower, []string{"slowest", "slower"}}, {"faster", res.Faster, []string{"faster"}},
		{"added", res.Added, []string{"new"}}, {"gone", res.Gone, []string{"gone"}}} {
		var ids []string
		for _, x := range c.got {
			ids = append(ids, x.ID)
		}
		if len(ids) != len(c.want) || len(ids) > 0 && ids[0] != c.want[0] {
			t.Errorf("%s = %v, want %v", c.name, ids, c.want)
		}
	}
	if res.Same != 3 {
		t.Errorf("same = %d, want 3", res.Same)
	}
	var diff ErrDifferent
	if _, err := Runs(ctx, st, old, other); !errors.As(err, &diff) {
		t.Errorf("two suites compare: %v", err)
	}
	_ = broken
}
