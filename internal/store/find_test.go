package store

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
)

func TestFindRuns(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	for i, r := range []Run{
		{ID: "1", Suite: "web", State: StatePassed, RequestedBy: "Ana (codex)", Heads: []byte(`[{"repo":"acme/shop","branch":"fix-cart","sha":"c0ffee99"}]`)},
		{ID: "2", Suite: "web", State: StateFailed, RequestedBy: "bo", Filter: "--grep pay", Heads: []byte(`[{"repo":"acme/shop","branch":"main"},{"repo":"acme/api","branch":"fix-api"}]`)},
		{ID: "3", Suite: "api", State: StateRunning, RequestedBy: "ana", Heads: []byte(`not json`)},
		{ID: "4", Suite: "api", State: StateQueued, RequestedBy: "100% me"},
		{ID: "12", Suite: "api", State: StatePassed, RequestedBy: "bo", Heads: []byte(`[{"repo":"acme/shop","branch":"HEAD"}]`)},
	} {
		r.Kind, r.Created = KindSuite, int64(i+1)
		if err := s.PutRun(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		name  string
		q     RunQuery
		want  []string
		total int
	}{
		{"all", RunQuery{}, []string{"12", "4", "3", "2", "1"}, 5},
		{"a page", RunQuery{Limit: 2, Offset: 1}, []string{"4", "3"}, 5},
		{"who, in any case", RunQuery{By: "ana"}, []string{"3", "1"}, 2},
		{"a wildcard is only a character", RunQuery{By: "%"}, []string{"4"}, 1},
		{"branch of the second repository", RunQuery{Branch: "fix-api"}, []string{"2"}, 1},
		{"part of a branch", RunQuery{Branch: "fix"}, []string{"2", "1"}, 2},
		{"active", RunQuery{State: "active"}, []string{"4", "3"}, 2},
		{"both", RunQuery{State: StatePassed, Suite: "api"}, []string{"12"}, 1},
		{"text: a commit", RunQuery{Text: "C0FFEE"}, []string{"1"}, 1},
		{"text: a filter", RunQuery{Text: "pay"}, []string{"2"}, 1},
		{"text: a run by its number", RunQuery{Text: "#1"}, []string{"1"}, 1},
		{"text: a number may be anything", RunQuery{Text: "1"}, []string{"4", "1"}, 2}, // and the 100%
		{"since keeps the active ones", RunQuery{Since: 5}, []string{"12", "4", "3"}, 3},
		{"nothing", RunQuery{Text: "'; DROP"}, nil, 0},
	} {
		runs, total, err := s.FindRuns(ctx, c.q)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		var ids []string
		for _, r := range runs {
			ids = append(ids, r.ID)
		}
		if !slices.Equal(ids, c.want) || total != c.total {
			t.Errorf("%s: %v of %d, want %v of %d", c.name, ids, total, c.want, c.total)
		}
	}
	f, err := s.RunFacets(ctx)
	if err != nil || !slices.Equal(f.Suites, []string{"api", "web"}) || !slices.Equal(f.Branches, []string{"fix-api", "fix-cart", "main"}) || len(f.By) != 4 {
		t.Errorf("facets = %+v, %v", f, err)
	}
}

// A run its timeout cut short did not run the same tests: it is nothing to compare with.
func TestRunBeforeSkipsARunThatWasCutShort(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	ctx := t.Context()
	for i, r := range []Run{{ID: "1", State: StatePassed}, {ID: "2", State: StateFailed, Outcome: OutcomeTimeout}, {ID: "3", State: StatePassed}} {
		r.Suite, r.Kind, r.Created = "web", KindSuite, int64(i+1)
		if err := s.PutRun(ctx, r); err != nil {
			t.Fatal(err)
		}
		if err := s.PutTest(ctx, Test{Run: r.ID, Shard: 1, ID: "a", Status: "passed"}); err != nil {
			t.Fatal(err)
		}
	}
	last, _ := s.Run(ctx, "3")
	if r, ok, err := s.RunBefore(ctx, last); err != nil || !ok || r.ID != "1" {
		t.Errorf("before 3 = %q, %v, %v; want 1", r.ID, ok, err)
	}
}

// A run and what it was asked for are saved together or not at all, and so are its end and the tests it leaves out.
func TestARunIsNeverHalfSaved(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "state.db"))
	ctx := t.Context()
	if err := s.PutRun(ctx, Run{ID: "1", State: StateRunning}); err != nil {
		t.Fatal(err)
	}
	if err := s.PlanTests(ctx, []Test{{Run: "1", Shard: 1, ID: "a"}}); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{`CREATE TRIGGER t1 BEFORE INSERT ON requests BEGIN SELECT RAISE(ABORT, 'full'); END`,
		`CREATE TRIGGER t2 BEFORE DELETE ON tests BEGIN SELECT RAISE(ABORT, 'full'); END`} {
		if _, err := s.w.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.PutAsked(ctx, Run{ID: "2", State: StateQueued}, []byte(`{}`)); err == nil {
		t.Error("no error")
	}
	if _, err := s.Run(ctx, "2"); err != ErrNotFound {
		t.Errorf("run 2 is there without its request: %v", err)
	}
	if err := s.SetRunState(ctx, "1", StatePassed, ""); err == nil {
		t.Error("no error")
	}
	if r, _ := s.Run(ctx, "1"); r.State != StateRunning {
		t.Errorf("run 1 is %s", r.State)
	}
}
