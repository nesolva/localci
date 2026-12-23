package server

import (
	"net/http"

	"github.com/nesolva/localci/internal/update"
)

// updateHeader carries the dashboard's update key.
const updateHeader = "X-Localci-Update"

func (s *Server) updateRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/update", s.updateStatus)
	mux.HandleFunc("POST /api/update", s.updateStart)
	mux.HandleFunc("POST "+updatePath, s.updateFromDashboard)
}

// updatePath is the one write the dashboard's port takes. It says nothing but "go": what gets installed is always the
// maintainer's latest signed release (see package update).
const updatePath = "/update"

// updateFromDashboard is the button. The key is on the page, which another origin cannot read, and a custom header
// and a foreign Origin are what a page of another origin cannot hide: so no web page can press it.
func (s *Server) updateFromDashboard(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Origin") != "http://"+r.Host || !tokenMatches(s.updateKey, r.Header.Get(updateHeader)) {
		fail(w, http.StatusForbidden, "only this server's own dashboard can start an update: reload the page and try again")
		return
	}
	s.updateStart(w, r)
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
