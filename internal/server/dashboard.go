package server

import (
	"net/http"
	"strings"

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
}

// isDashboardWrite reports whether path is one of the routes fromPage protects.
func isDashboardWrite(path string) bool {
	if path == updatePath {
		return true
	}
	parts := strings.Split(strings.TrimPrefix(path, "/runs/"), "/")
	return strings.HasPrefix(path, "/runs/") && len(parts) == 2 && parts[0] != "" && (parts[1] == "cancel" || parts[1] == "retry")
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
