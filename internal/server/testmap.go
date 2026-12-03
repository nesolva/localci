package server

import (
	"cmp"
	"maps"
	"net/http"
	"path"
	"slices"
	"strings"

	"github.com/nesolva/localci/internal/affected"
	"github.com/nesolva/localci/internal/store"
	"github.com/nesolva/localci/internal/suite"
)

// TestMap answers GET /api/map: what the stored per-test coverage of a suite says about some files or some tests.
type TestMap struct {
	Suite string `json:"suite"`
	// Configured is false when the suite has no coverage backend and the store holds no coverage for it. Nothing else
	// is then answered.
	Configured bool `json:"configured"`
	// Backends says the suite has coverage backends, which are not collected for tests run on workers.
	Backends bool `json:"backends"`
	// Total counts the tests the store has seen for the suite; Unmeasured are those of them with no coverage.
	Total      int       `json:"total"`
	Unmeasured []string  `json:"unmeasured"`
	Learnt     MapLearnt `json:"learnt"`
	// Files answers `file` parameters, Tests answers `test` parameters; the other one is empty.
	Files []MapFile `json:"files"`
	Tests []MapTest `json:"tests"`
	// MeasuredAt is when each measured test of Tests was last measured (Unix milliseconds).
	MeasuredAt map[string]int64 `json:"measured_at"`
}

// MapLearnt is the newest coverage entry of the suite: when it was measured and at which commit. Zero when none.
type MapLearnt struct {
	Newest int64  `json:"newest"`
	Commit string `json:"commit"`
}

// MapFile is one asked path and the tests known to reach it.
type MapFile struct {
	Path  string   `json:"path"`
	Tests []MapRef `json:"tests"`
}

// MapRef names a test.
type MapRef struct {
	ID    string `json:"id"`
	File  string `json:"file"`
	Title string `json:"title"`
}

// MapTest is one asked test and the files it reached when last measured.
type MapTest struct {
	ID       string   `json:"id"`
	File     string   `json:"file"`
	Title    string   `json:"title"`
	Measured bool     `json:"measured"`
	Files    []string `json:"files"`
}

// testMap answers GET /api/map?suite=<s>&file=<path>… or &test=<id>…. It only reads the store.
func (s *Server) testMap(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	files, ids := q["file"], q["test"]
	if (len(files) == 0) == (len(ids) == 0) {
		fail(w, http.StatusBadRequest, "ask for files or for tests: exactly one of file and test")
		return
	}
	asked, bad := repoPaths(files)
	if bad != "" {
		fail(w, http.StatusBadRequest, "%q is not a path relative to the repository", bad)
		return
	}
	sd, ok := s.mapSuite(w, q.Get("suite"))
	if !ok {
		return
	}
	cfg, err := affected.ParseConfig(sd)
	if err != nil {
		fail(w, http.StatusInternalServerError, "%v", err)
		return
	}
	entries, err := s.d.Store.CoverageMap(r.Context(), sd.Name)
	if err != nil {
		fail(w, http.StatusInternalServerError, "%v", err)
		return
	}
	out := TestMap{Suite: sd.Name, Configured: len(cfg.Backends) > 0 || len(entries) > 0, Backends: len(cfg.Backends) > 0,
		Unmeasured: []string{}, Files: []MapFile{}, Tests: []MapTest{}, MeasuredAt: map[string]int64{}}
	if !out.Configured {
		writeJSON(w, http.StatusOK, out)
		return
	}
	seen, err := s.d.Store.SuiteTests(r.Context(), sd.Name)
	if err != nil {
		fail(w, http.StatusInternalServerError, "%v", err)
		return
	}
	// A coverage entry outlives the runs that named its test: such a test has an id and nothing else.
	for id := range entries {
		if _, ok := seen[id]; !ok {
			seen[id] = store.TestTitle{}
		}
	}
	all := slices.Sorted(maps.Keys(seen))
	out.Total = len(all)
	for _, id := range all {
		if _, ok := entries[id]; !ok {
			out.Unmeasured = append(out.Unmeasured, id)
		}
	}
	out.Learnt = learnt(entries, sd.Test.Repo)

	for _, p := range asked {
		f := MapFile{Path: p, Tests: []MapRef{}}
		for _, id := range all {
			if reaches(entries[id].Files, p, sd.Repos) {
				f.Tests = append(f.Tests, MapRef{ID: id, File: seen[id].File, Title: seen[id].Title})
			}
		}
		slices.SortStableFunc(f.Tests, func(a, b MapRef) int {
			return cmp.Or(strings.Compare(a.File, b.File), strings.Compare(a.Title, b.Title))
		})
		out.Files = append(out.Files, f)
	}
	for _, id := range ids {
		t, ok := seen[id]
		if !ok {
			fail(w, http.StatusNotFound, "unknown test %s", id)
			return
		}
		e, measured := entries[id]
		m := MapTest{ID: id, File: t.File, Title: t.Title, Measured: measured, Files: []string{}}
		for _, f := range e.Files {
			// With one repository its name says nothing: the path alone is what `file` takes.
			if len(sd.Repos) == 1 {
				f = strings.TrimPrefix(f, sd.Repos[0]+":")
			}
			m.Files = append(m.Files, f)
		}
		slices.Sort(m.Files)
		if measured {
			out.MeasuredAt[id] = e.TS
		}
		out.Tests = append(out.Tests, m)
	}
	writeJSON(w, http.StatusOK, out)
}

// mapSuite picks the suite as a new run does: the named one, else the only one configured. It answers the request
// itself when there is none to pick.
func (s *Server) mapSuite(w http.ResponseWriter, name string) (*suite.Suite, bool) {
	var names []string
	if s.d.Suites != nil {
		names = s.d.Suites.Names()
	}
	if len(names) == 0 {
		fail(w, http.StatusConflict, "no suites are configured: add them under `suites:` in the config file")
		return nil, false
	}
	if name == "" {
		if len(names) > 1 {
			fail(w, http.StatusBadRequest, "which suite? use --suite with one of: %s", strings.Join(names, ", "))
			return nil, false
		}
		name = names[0]
	}
	sd, ok := s.d.Suites.Suite(name)
	if !ok {
		fail(w, http.StatusBadRequest, "unknown suite %q (configured: %s)", name, strings.Join(names, ", "))
	}
	return sd, ok
}

// repoPaths cleans the asked paths and drops repeats. A path that cannot name a file of a repository is returned as
// bad: answering "no test reaches it" would read as a fact about the code.
func repoPaths(files []string) (clean []string, bad string) {
	for _, f := range files {
		p := path.Clean(f)
		if f == "" || p == "." || path.IsAbs(p) || p == ".." || strings.HasPrefix(p, "../") {
			return nil, f
		}
		if !slices.Contains(clean, p) {
			clean = append(clean, p)
		}
	}
	return clean, ""
}

// reaches says whether a stored set ("owner/name:path") holds p, given with or without its repository. Only one of
// the suite's repositories is cut off the front: a path may hold ":" itself.
func reaches(files []string, p string, repos []string) bool {
	return slices.ContainsFunc(files, func(f string) bool {
		if f == p {
			return true
		}
		for _, r := range repos {
			if rel, ok := strings.CutPrefix(f, r+":"); ok && rel == p {
				return true
			}
		}
		return false
	})
}

// learnt is the newest entry (the first test id among equals). Of its commits, the test repository's is given, else
// that of the first repository by name.
func learnt(entries map[string]store.CoverageEntry, testRepo string) MapLearnt {
	var newest store.CoverageEntry
	for _, id := range slices.Sorted(maps.Keys(entries)) {
		if e := entries[id]; e.TS > newest.TS {
			newest = e
		}
	}
	commit := newest.Commits[testRepo]
	if repos := slices.Sorted(maps.Keys(newest.Commits)); commit == "" && len(repos) > 0 {
		commit = newest.Commits[repos[0]]
	}
	return MapLearnt{Newest: newest.TS, Commit: commit}
}
