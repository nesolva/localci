package server

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"

	"github.com/nesolva/localci/internal/store"
	"github.com/nesolva/localci/internal/suite"
	"github.com/nesolva/localci/internal/update"
)

// pageKeyHeader carries the key of the dashboard's pages.
const pageKeyHeader = "X-Localci-Key"

// updatePath installs a newer release. It says nothing but "go": what gets installed is always the maintainer's latest
// signed release (see package update).
const updatePath = "/update"

// dashboardRoutes are the buttons of the dashboard: the only writes the TCP port takes. None of them carries a choice of
// what to run; they stop a run, repeat one that ran here already, or install the latest release.
func (s *Server) dashboardRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/update", s.updateStatus)
	mux.HandleFunc("POST /api/update", s.updateStart)
	mux.HandleFunc("POST "+updatePath, s.fromPage(s.updateStart))
	mux.HandleFunc("POST /runs/{id}/cancel", s.fromPage(s.cancel))
	mux.HandleFunc("POST /runs/{id}/retry", s.fromPage(func(w http.ResponseWriter, r *http.Request) { s.retryFor(w, r, "dashboard") }))
	mux.HandleFunc("POST /runs/{id}/retry-failed", s.fromPage(s.retryFailed))
}

// isDashboardWrite reports whether path is one of the routes fromPage protects.
func isDashboardWrite(path string) bool {
	if path == updatePath {
		return true
	}
	parts := strings.Split(strings.TrimPrefix(path, "/runs/"), "/")
	return strings.HasPrefix(path, "/runs/") && len(parts) == 2 && parts[0] != "" && slices.Contains([]string{"cancel", "retry", "retry-failed"}, parts[1])
}

// retryFailed runs again only the tests that failed in the run of the request's path, as `localci run --failed` does. It
// refuses a pull request's run: the status there is of the whole suite, which a few tests cannot answer for.
func (s *Server) retryFailed(w http.ResponseWriter, r *http.Request) {
	run, ok := s.find(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	switch {
	case !store.Terminal(run.State):
		fail(w, http.StatusConflict, "run %s is still %s", run.ID, run.State)
		return
	case run.Trigger == suite.ExploreTrigger || run.OfPullRequest():
		fail(w, http.StatusConflict, "only a run of a checkout can repeat just what failed: run %s again whole", run.ID)
		return
	case s.d.Suites == nil:
		fail(w, http.StatusConflict, "no suites are configured")
		return
	}
	if err := s.checkFailedOf(ctx, run.ID, run.Suite); err != nil {
		s.accepted(w, ctx, SubmitResult{}, err)
		return
	}
	var heads []suite.Head
	json.Unmarshal(run.Heads, &heads)
	id, err := s.d.Suites.Submit(suite.Request{Suite: run.Suite, Heads: heads, Trigger: "retry", RequestedBy: "dashboard",
		Tests: suite.Filter{FailedOf: run.ID}})
	if err != nil {
		s.accepted(w, ctx, SubmitResult{}, bad("%v", err))
		return
	}
	next, err := s.d.Store.Run(ctx, id)
	s.accepted(w, ctx, SubmitResult{Runs: []Run{s.summarize(ctx, next)}}, err)
}

// fromPage lets a request through only when a page this server rendered sent it. The key is on the page, which another
// origin cannot read, and a custom header and a foreign Origin are what a page of another origin cannot hide.
func (s *Server) fromPage(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Origin") != "http://"+r.Host || !tokenMatches(s.pageKey, r.Header.Get(pageKeyHeader)) {
			fail(w, http.StatusForbidden, "only this server's own dashboard can do this: reload the page and try again")
			return
		}
		next(w, r)
	}
}

func (s *Server) updateStart(w http.ResponseWriter, r *http.Request) {
	if err := s.d.Update.Apply(r.Context()); err != nil {
		fail(w, http.StatusConflict, "%v", err)
		return
	}
	writeJSON(w, http.StatusAccepted, s.d.Update.Status())
}

func (s *Server) updateStatus(w http.ResponseWriter, r *http.Request) {
	st := s.d.Update.Status()
	if s.d.Update == nil {
		st = update.Status{Current: s.d.Version}
	}
	writeJSON(w, http.StatusOK, st)
}
