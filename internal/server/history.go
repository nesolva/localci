package server

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/nesolva/localci/internal/compare"
	"github.com/nesolva/localci/internal/store"
	"github.com/nesolva/localci/internal/trends"
)

// defaultWeeks is how far back the trends look when nobody says.
const defaultWeeks = 8

func (s *Server) historyRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/compare", s.compare)
	mux.HandleFunc("GET /api/trends", s.trends)
}

// compare answers what changed from run ?from= to run ?to=; without from, since the run before it that ran the same.
func (s *Server) compare(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	run := func(id string) (store.Run, bool) {
		run, err := s.d.Store.Run(ctx, id)
		if errors.Is(err, store.ErrNotFound) {
			fail(w, http.StatusNotFound, "no run %s", id)
		} else if err != nil {
			fail(w, http.StatusInternalServerError, "%v", err)
		}
		return run, err == nil
	}
	to, ok := run(r.URL.Query().Get("to"))
	if !ok {
		return
	}
	var from store.Run
	if id := r.URL.Query().Get("from"); id != "" {
		if from, ok = run(id); !ok {
			return
		}
	} else {
		var err error
		if from, ok, err = compare.Previous(ctx, s.d.Store, to); err != nil {
			fail(w, http.StatusInternalServerError, "%v", err)
			return
		} else if !ok {
			fail(w, http.StatusConflict, "there is no earlier run like %s to compare it with: name one, `localci compare <older> %s`", to.ID, to.ID)
			return
		}
	}
	res, err := compare.Runs(ctx, s.d.Store, from, to)
	var diff compare.ErrDifferent
	if errors.As(err, &diff) {
		fail(w, http.StatusConflict, "%v", err)
		return
	}
	if err != nil {
		fail(w, http.StatusInternalServerError, "%v", err)
		return
	}
	writeJSON(w, http.StatusOK, Comparison{From: s.summarize(ctx, from), To: s.summarize(ctx, to), Broke: res.Broke, Fixed: res.Fixed,
		Failing: res.Failing, Slower: res.Slower, Faster: res.Faster, Added: res.Added, Gone: res.Gone, Same: res.Same})
}

func (s *Server) trends(w http.ResponseWriter, r *http.Request) {
	weeks := defaultWeeks
	if v := r.URL.Query().Get("weeks"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > trends.MaxWeeks {
			fail(w, http.StatusBadRequest, "weeks is a number from 1 to %d, got %q", trends.MaxWeeks, v)
			return
		}
		weeks = n
	}
	names, err := s.d.Store.SuiteNames(r.Context())
	if err != nil {
		fail(w, http.StatusInternalServerError, "%v", err)
		return
	}
	out := Trends{Weeks: weeks, Suites: []trends.Suite{}}
	want := r.URL.Query().Get("suite")
	for _, name := range names {
		if want != "" && name != want {
			continue
		}
		t, err := trends.Of(r.Context(), s.d.Store, name, weeks, time.Now())
		if err != nil {
			fail(w, http.StatusInternalServerError, "%v", err)
			return
		}
		out.Suites = append(out.Suites, t)
	}
	if want != "" && len(out.Suites) == 0 {
		fail(w, http.StatusNotFound, "no runs of suite %q", want)
		return
	}
	writeJSON(w, http.StatusOK, out)
}
