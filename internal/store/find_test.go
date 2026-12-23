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
