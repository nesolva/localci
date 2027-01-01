package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/nesolva/localci/internal/checks"
	"github.com/nesolva/localci/internal/config"
	"github.com/nesolva/localci/internal/forge"
	"github.com/nesolva/localci/internal/report"
	"github.com/nesolva/localci/internal/store"
	"github.com/nesolva/localci/internal/suite"
)

const requestedBy = "cli"

// caller is who a submit says it comes from, as one short printable line.
func caller(req SubmitRequest) string {
	by := strings.Join(strings.Fields(report.Printable(req.By)), " ")
	if by == "" {
		return requestedBy
	}
	return report.Clip(by, 60)
}

func (s *Server) submit(w http.ResponseWriter, r *http.Request) {
	var req SubmitRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, "the body is JSON like {\"suite\":\"e2e\"}: %v", err)
		return
	}
	var res SubmitResult
	var err error
	if req.Checks {
		res, err = s.submitChecks(r.Context(), req)
	} else {
		res, err = s.submitSuite(r.Context(), req)
	}
	s.accepted(w, r.Context(), res, err)
}

// accepted answers a submit or retry: the error as its status, or 202 with the result and the event cursor.
func (s *Server) accepted(w http.ResponseWriter, ctx context.Context, res SubmitResult, err error) {
	if err != nil {
		var he *httpError
		if errors.As(err, &he) {
			fail(w, he.status, "%s", he.msg)
		} else {
			fail(w, http.StatusInternalServerError, "%v", err)
		}
		return
	}
	res.Cursor = s.lastSeq(ctx)
	writeJSON(w, http.StatusAccepted, res)
}

type httpError struct {
	status int
	msg    string
}

func (e *httpError) Error() string { return e.msg }

func bad(format string, args ...any) error {
	return &httpError{http.StatusBadRequest, fmt.Sprintf(format, args...)}
}

func conflict(format string, args ...any) error {
	return &httpError{http.StatusConflict, fmt.Sprintf(format, args...)}
}

func (s *Server) submitSuite(ctx context.Context, req SubmitRequest) (SubmitResult, error) {
	if s.d.Suites == nil {
		return SubmitResult{}, conflict("no suites are configured: add them under `suites:` in the config file")
	}
	name := req.Suite
	if name == "" && req.Failed != "" { // that run says which suite it is of
		of, err := s.d.Store.Run(ctx, req.Failed)
		if err != nil {
			return SubmitResult{}, bad("no run %s to take failed tests from", req.Failed)
		}
		if of.Kind != store.KindSuite {
			return SubmitResult{}, bad("run %s is a check, not a run of a suite", of.ID)
		}
		name = of.Suite
	}
	if name == "" {
		names := s.d.Suites.Names()
		switch len(names) {
		case 0:
			return SubmitResult{}, conflict("no suites are configured: add them under `suites:` in the config file")
		case 1:
			name = names[0]
		default:
			return SubmitResult{}, bad("which suite? use --suite with one of: %s", strings.Join(names, ", "))
		}
	}
	sd, ok := s.d.Suites.Suite(name)
	if !ok {
		return SubmitResult{}, bad("unknown suite %q (configured: %s)", name, strings.Join(s.d.Suites.Names(), ", "))
	}
	if !suite.ValidMode(req.Mode) {
		return SubmitResult{}, bad("mode %q is not known (use fast or slow)", req.Mode)
	}
	if req.MaxShards < 0 {
		return SubmitResult{}, bad("max_shards: use a number of at least 0 (0 is no limit)")
	}
	sr := suite.Request{Suite: name, Trigger: "manual", RequestedBy: caller(req), Mode: req.Mode, MaxShards: req.MaxShards,
		Tests: suite.Filter{Grep: req.Grep, Files: req.Files, FailedOf: req.Failed}}
	sr.First = req.First
	if req.Watch {
		if req.Dir == "" {
			return SubmitResult{}, bad("watch needs the checkout to follow: run it inside the repository")
		}
		sr.Trigger, sr.First = suite.WatchTrigger, true
	}
	if req.Affected {
		sr.Affected = &suite.AffectedRequest{Base: req.Base, Explain: req.Explain}
	}
	if req.Failed != "" {
		if err := s.checkFailedOf(ctx, req.Failed, name); err != nil {
			return SubmitResult{}, err
		}
	}
	if req.Dir != "" {
		heads, err := suiteHeads(ctx, sd, req.Dir, s.configuredRepos())
		if err != nil {
			return SubmitResult{}, bad("%v", err)
		}
		sr.Heads = heads
	}
	id, err := s.d.Suites.Submit(sr)
	if err != nil {
		return SubmitResult{}, bad("%v", err)
	}
	run, err := s.d.Store.Run(ctx, id)
	if err != nil {
		return SubmitResult{}, err
	}
	return SubmitResult{Runs: []Run{s.summarize(ctx, run)}}, nil
}

// checkFailedOf refuses `failed` unless run id has failed tests of this suite. Anything else would select no test, or
// the tests of another suite.
func (s *Server) checkFailedOf(ctx context.Context, id, name string) error {
	of, err := s.d.Store.Run(ctx, id)
	if err != nil {
		return bad("no run %s to take failed tests from", id)
	}
	switch {
	case of.Kind != store.KindSuite:
		return bad("run %s is a check, not a run of suite %s", id, name)
	case of.Suite != name:
		return bad("run %s is of suite %s, not %s", id, of.Suite, name)
	}
	failed, err := s.d.Store.Failures(ctx, id)
	if err != nil {
		return err
	}
	if len(failed) == 0 {
		return bad("run %s has no failed tests", id)
	}
	return nil
}

// suiteHeads is the working tree of dir as the head of its repository in the suite. A directory that is not one of
// the suite's repositories is an error: running the default branch instead would test something else than what the
// caller has in front of them, without saying so.
func suiteHeads(ctx context.Context, sd *suite.Suite, dir string, repos []config.Repo) ([]suite.Head, error) {
	co, err := checkoutOf(ctx, dir, repos)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(sd.Repos, co.repo) {
		return nil, fmt.Errorf("%s is %s, which suite %q does not test (its repos: %s): run from one of them",
			co.top, co.repo, sd.Name, strings.Join(sd.Repos, ", "))
	}
	h := suite.Head{Dir: co.top, Dirty: co.dirty}
	h.Repo, h.Branch, h.SHA = co.repo, co.branch, co.sha
	return []suite.Head{h}, nil
}

func (s *Server) submitChecks(ctx context.Context, req SubmitRequest) (SubmitResult, error) {
	if s.d.Checks == nil {
		return SubmitResult{}, conflict("checks are not available on this server")
	}
	if req.Dir == "" {
		return SubmitResult{}, bad("--checks needs the checkout to test: run it inside the repository")
	}
	co, err := checkoutOf(ctx, req.Dir, s.configuredRepos())
	if err != nil {
		return SubmitResult{}, bad("%v", err)
	}
	snap, err := s.d.Checks.Snapshot(ctx, co.repo, co.top)
	if err != nil {
		return SubmitResult{}, err
	}
	// The checked out branch is github.head_ref. A detached HEAD has none: git
	// prints "HEAD" for it.
	headBranch := co.branch
	if headBranch == "HEAD" {
		headBranch = ""
	}
	sub, err := s.d.Checks.Submit(ctx, checks.Request{Repo: co.repo, Snapshot: snap.SHA, HeadBranch: headBranch,
		Trigger: "manual", RequestedBy: caller(req), Force: req.Force})
	if err != nil {
		return SubmitResult{}, err
	}
	res := SubmitResult{Runs: []Run{}}
	for _, st := range sub.Runs {
		run, err := s.d.Store.Run(ctx, st.RunID)
		if err != nil {
			return res, err
		}
		res.Runs = append(res.Runs, s.summarize(ctx, run))
	}
	for _, sk := range sub.Skipped {
		res.Skipped = append(res.Skipped, Skipped{Workflow: sk.Workflow, Job: sk.Job, Reason: sk.Reason})
	}
	return res, nil
}

func (s *Server) retry(w http.ResponseWriter, r *http.Request) { s.retryFor(w, r, requestedBy) }

// retryFor repeats the run of the request's path for by.
func (s *Server) retryFor(w http.ResponseWriter, r *http.Request, by string) {
	run, ok := s.find(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	if !store.Terminal(run.State) {
		fail(w, http.StatusConflict, "run %s is still %s", run.ID, run.State)
		return
	}
	if run.Trigger == suite.ExploreTrigger {
		fail(w, http.StatusConflict, "run %s was an exploratory run: start another with `localci explore`", run.ID)
		return
	}
	var res SubmitResult
	var err error
	if run.Kind == store.KindCheck {
		res, err = s.retryCheck(ctx, run, by)
	} else {
		res, err = s.retrySuite(ctx, run, by)
	}
	s.accepted(w, ctx, res, err)
}

// reportSuite reports a suite run that has pull request heads under its own context, affected or not.
func reportSuite(report func(run, name string, heads []forge.Head, since int64), id string, req suite.Request, since int64) {
	if !slices.ContainsFunc(req.Heads, func(h suite.Head) bool { return h.PR > 0 }) {
		return
	}
	var hs []forge.Head
	for _, h := range req.Heads {
		hs = append(hs, h.Head)
	}
	report(id, suite.StatusName(req.Suite, req.Affected != nil), hs, since)
}

// retrySuite asks for the same as run did: the same heads, the same tests.
func (s *Server) retrySuite(ctx context.Context, run store.Run, by string) (SubmitResult, error) {
	if s.d.Suites == nil {
		return SubmitResult{}, conflict("no suites are configured")
	}
	var heads []suite.Head
	json.Unmarshal(run.Heads, &heads)
	sr := suite.Request{Suite: run.Suite, Heads: heads, Trigger: "retry", RequestedBy: by, Fork: run.Fork}
	if asked, ok := s.d.Suites.Asked(ctx, run); ok {
		sr.Tests, sr.Affected = asked.Tests, asked.Affected
	}
	if sr.Tests.FailedOf != "" {
		if err := s.checkFailedOf(ctx, sr.Tests.FailedOf, run.Suite); err != nil {
			return SubmitResult{}, err
		}
	}
	if run.Affected && sr.Affected == nil {
		// The retry asks for the same diff.
		sr.Affected = &suite.AffectedRequest{Base: s.affectedBase(ctx, run.ID)}
	}
	// Read the cursor before Submit starts the job: a run that ends fast must not slip between the two.
	since := s.lastSeq(ctx)
	id, err := s.d.Suites.Submit(sr)
	if err != nil {
		return SubmitResult{}, bad("%v", err)
	}
	// A queued run the retry supersedes leaves its status to the run that supersedes it, so a retry that stayed silent
	// would leave `localci/<suite>` pending for ever.
	if s.d.Report != nil {
		reportSuite(s.d.Report, id, sr, since)
	}
	next, err := s.d.Store.Run(ctx, id)
	if err != nil {
		return SubmitResult{}, err
	}
	return SubmitResult{Runs: []Run{s.summarize(ctx, next)}}, nil
}

// affectedBase is the branch the diff of an affected run started from, as its plan recorded it ("" = default).
func (s *Server) affectedBase(ctx context.Context, run string) string {
	ev, ok, _ := s.d.Store.FirstEvent(ctx, run, "run.affected")
	if !ok {
		return ""
	}
	var d struct{ Base string }
	json.Unmarshal(ev.Data, &d)
	return d.Base
}

func (s *Server) retryCheck(ctx context.Context, run store.Run, by string) (SubmitResult, error) {
	if s.d.Checks == nil {
		return SubmitResult{}, conflict("checks are not available on this server")
	}
	// The check's own record keeps the head branch (not part of Head, so it never reaches the API), so the retry
	// plans the same github.head_ref as the first run.
	var heads []struct {
		Head
		HeadBranch string `json:"headBranch"`
	}
	json.Unmarshal(run.Heads, &heads)
	if len(heads) != 1 || heads[0].PR == 0 {
		return SubmitResult{}, bad("a check of a working tree cannot be retried: run `localci run --checks` again")
	}
	h, headBranch := heads[0].Head, heads[0].HeadBranch
	// Only the check being retried starts, and only its status is posted. Submit still plans and names every
	// check of the pull request first, so a name that carries a matrix suffix is found.
	want := forge.Context(run.Suite)
	sub, err := s.d.Checks.Submit(ctx, checks.Request{Repo: h.Repo, PR: h.PR, Base: h.Branch, Head: h.SHA,
		HeadBranch: headBranch, Trigger: "manual", RequestedBy: by, Force: true, Only: want})
	var pe *checks.PullRefError
	if errors.As(err, &pe) {
		if pe.MergeRef() {
			return SubmitResult{}, conflict("GitHub has not rebuilt the merge ref of the pull request yet: retry in a moment")
		}
		return SubmitResult{}, conflict("the pull request moved to %s: retry from there", shortSHA(pe.Got))
	}
	if err != nil {
		return SubmitResult{}, err
	}
	if len(sub.Runs) == 0 {
		why := "the workflow changed"
		if headBranch == "" {
			// A row stored without it: h.Branch is the base, so there is nothing to plan github.head_ref with.
			why = "the head branch was not recorded for this run (a job that depends on github.head_ref is left out) " +
				"or the workflow changed: retry from a new push"
		}
		return SubmitResult{}, conflict("%s is not among the checks of %s#%d at %s any more: %s", want, h.Repo, h.PR, shortSHA(h.SHA), why)
	}
	res := SubmitResult{Runs: []Run{}}
	for _, st := range sub.Runs {
		next, err := s.d.Store.Run(ctx, st.RunID)
		if err != nil {
			return res, err
		}
		res.Runs = append(res.Runs, s.summarize(ctx, next))
	}
	return res, nil
}

func shortSHA(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// checkout is what the server needs to know about a directory it was asked to test.
type checkout struct {
	top, repo, branch, sha string
	dirty                  bool
}

// remoteRepo takes owner/name from the end of a remote URL, whatever its host: an SSH alias such as
// git@github-work:acme/web.git has none that says "github".
var remoteRepo = regexp.MustCompile(`[:/]([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+?)(?:\.git)?/?$`)

// configuredRepos is the repositories of the current configuration (those that map a name to a local checkout
// matter here); none when there is no configuration.
func (s *Server) configuredRepos() []config.Repo {
	if s.d.Config == nil {
		return nil
	}
	eff, err := s.d.Config()
	if err != nil || eff == nil {
		return nil
	}
	return eff.Repos
}

// checkoutOf names the repository a directory belongs to: the configured repository whose `path` is the
// directory's top level, else the one `origin` names.
func checkoutOf(ctx context.Context, dir string, repos []config.Repo) (checkout, error) {
	git := func(args ...string) (string, error) {
		out, err := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...).Output()
		return strings.TrimSpace(string(out)), err
	}
	var c checkout
	var err error
	if c.top, err = git("rev-parse", "--show-toplevel"); err != nil {
		return c, fmt.Errorf("%s is not inside a git repository", dir)
	}
	// config, not `remote get-url`: the latter applies url.<base>.insteadOf, which can hide the repository's name.
	if c.repo = mappedRepo(c.top, repos); c.repo == "" {
		url, err := git("config", "--get", "remote.origin.url")
		if err != nil || url == "" {
			return c, fmt.Errorf("%s has no `origin` remote, so its GitHub repository is unknown "+
				"(map it with `path` on its entry under `repos:` in the config file)", c.top)
		}
		m := remoteRepo.FindStringSubmatch(url)
		if m == nil {
			return c, fmt.Errorf("`origin` of %s (%s) is not an owner/name repository address", c.top, url)
		}
		c.repo = m[1]
	}
	c.sha, _ = git("rev-parse", "HEAD")
	c.branch, _ = git("rev-parse", "--abbrev-ref", "HEAD")
	st, _ := git("status", "--porcelain", "--untracked-files=no")
	c.dirty = st != ""
	return c, nil
}

// mappedRepo is the configured repository whose `path` is top, or "". Both sides are symlink-resolved: git prints
// the real path, the config holds the resolved one.
func mappedRepo(top string, repos []config.Repo) string {
	if real, err := filepath.EvalSymlinks(top); err == nil {
		top = real
	}
	for _, r := range repos {
		if r.Path != "" && r.Path == top {
			return r.Name
		}
	}
	return ""
}
