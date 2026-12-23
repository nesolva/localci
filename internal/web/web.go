// Package web is the dashboard: server-rendered pages over the store, kept live by the event log's SSE stream.
// Pages never poll: a small script listens to /live and re-renders the open page's live region when an event that
// concerns it arrives.
package web

import (
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/nesolva/localci/internal/capacity"
	"github.com/nesolva/localci/internal/config"
	"github.com/nesolva/localci/internal/event"
	"github.com/nesolva/localci/internal/store"
	"github.com/nesolva/localci/internal/update"
)

//go:embed templates/*.html
var tmplFS embed.FS

//go:embed static
var staticFS embed.FS

type server struct {
	st      *store.Store
	bus     *event.Bus
	pages   map[string]*template.Template
	config  func() (*config.Effective, error)
	machine capacity.Machine
	now     func() time.Time
	version string
	key     string
	update  func() update.Status
	waits   func([]store.Run) map[string]string
}

// Option customises the dashboard.
type Option func(*server)

// WithConfig lets the Settings page show the effective configuration and where each value came from.
func WithConfig(load func() (*config.Effective, error)) Option {
	return func(s *server) { s.config = load }
}

// WithMachine tells the Settings page what the host offers, to show capacity next to current use.
func WithMachine(m capacity.Machine) Option { return func(s *server) { s.machine = m } }

// WithUpdate shows which version runs and offers a newer one.
func WithUpdate(version string, status func() update.Status) Option {
	return func(s *server) { s.version, s.update = version, status }
}

// WithActions gives runs their buttons: stop one, repeat one. key is what a button sends back; only a page this server
// rendered holds it.
func WithActions(key string) Option { return func(s *server) { s.key = key } }

// WithWaits says what each active run waits for, by id. It is given all of them, in the order they get their turn.
func WithWaits(waits func(active []store.Run) map[string]string) Option {
	return func(s *server) { s.waits = waits }
}

func (s *server) updateStatus() update.Status {
	if s.update == nil {
		return update.Status{}
	}
	return s.update()
}

// Handler serves the dashboard. Mount it at the root of a listener.
func Handler(st *store.Store, bus *event.Bus, opts ...Option) http.Handler {
	s := &server{st: st, bus: bus, now: time.Now, pages: map[string]*template.Template{}}
	for _, o := range opts {
		o(s)
	}
	static, _ := fs.Sub(staticFS, "static")
	assets := assetURLs(static)
	own := template.FuncMap{
		"asset":   func(name string) string { return assets[name] },
		"version": func() string { return s.version },
		"update":  s.updateStatus,
		"pagekey": func() string { return s.key },
	}
	for _, name := range []string{"overview", "run", "dag", "test", "log", "settings", "findings", "history", "compare", "trends", "notfound"} {
		s.pages[name] = template.Must(template.New(name).Funcs(funcs).Funcs(own).ParseFS(tmplFS, "templates/layout.html", "templates/parts.html", "templates/timeline.html", "templates/"+name+".html"))
	}
	mux := http.NewServeMux()
	mux.Handle("GET /static/", cached(assets, http.StripPrefix("/static/", http.FileServerFS(static))))
	mux.Handle("GET /live", event.SSE(st, bus))
	mux.HandleFunc("GET /{$}", s.overview)
	mux.HandleFunc("GET /runs", s.history)
	mux.HandleFunc("GET /compare", s.compare)
	mux.HandleFunc("GET /trends", s.trends)
	mux.HandleFunc("GET /runs/{id}", s.run)
	mux.HandleFunc("GET /runs/{id}/dag", s.runDAG)
	mux.HandleFunc("GET /runs/{id}/tests/{test}", s.test)
	mux.HandleFunc("GET /runs/{id}/tests/{test}/screenshot", s.screenshot)
	mux.HandleFunc("GET /runs/{id}/log", s.log)
	mux.HandleFunc("GET /findings", s.findings)
	mux.HandleFunc("GET /findings/{id}/screenshot", s.findingScreenshot)
	mux.HandleFunc("GET /settings", s.settings)
	mux.HandleFunc("/", s.notFound)
	return secure(mux)
}

// assetURLs is where the pages find each static file: its address changes with its content, so a browser may keep it for
// ever and still gets the new one after an update.
func assetURLs(static fs.FS) map[string]string {
	out := map[string]string{}
	names, _ := fs.Glob(static, "*")
	for _, name := range names {
		b, _ := fs.ReadFile(static, name)
		out[name] = fmt.Sprintf("/static/%s?v=%x", name, sha256.Sum256(b))[:len("/static/?v=")+len(name)+12]
	}
	return out
}

func cached(assets map[string]string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RequestURI() == assets[strings.TrimPrefix(r.URL.Path, "/static/")] {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			w.Header().Set("Cache-Control", "no-cache")
		}
		next.ServeHTTP(w, r)
	})
}

// secure sets the headers every page carries: everything comes from this origin, nothing is sniffed or framed.
func secure(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}

func (s *server) render(w http.ResponseWriter, status int, name string, data any) {
	var buf bytes.Buffer
	if err := s.pages[name].ExecuteTemplate(&buf, "layout", data); err != nil {
		log.Printf("web: render %s: %v", name, err)
		http.Error(w, "could not render this page", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

func (s *server) fail(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, store.ErrNotFound) {
		s.notFound(w, r)
		return
	}
	log.Printf("web: %s: %v", r.URL.Path, err)
	http.Error(w, "the store could not be read", http.StatusInternalServerError)
}

func (s *server) notFound(w http.ResponseWriter, r *http.Request) {
	s.render(w, http.StatusNotFound, "notfound", Page{Title: "Not found", Seq: s.seq(r.Context())})
}

// seq is the cursor a page starts following from: what the page shows is at least this fresh.
func (s *server) seq(ctx context.Context) int64 {
	n, _ := s.st.LastSeq(ctx)
	return n
}

// Page is what the layout needs from every page.
type Page struct {
	Title string
	Nav   string // overview | runs | trends | findings | settings
	Run   string // set when the page follows one run; otherwise it follows everything
	Seq   int64
	Live  bool
}

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func lower(s string) string { return strings.ToLower(s) }
