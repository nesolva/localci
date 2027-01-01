package web

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nesolva/localci/internal/compare"
	"github.com/nesolva/localci/internal/store"
	"github.com/nesolva/localci/internal/trends"
)

// historyView is the Runs page: every stored run, narrowed by whose it is, its branch, its state or any text of it.
type historyView struct {
	Page
	Q            store.RunQuery
	Facets       store.Facets
	States       []string
	Rows         []recentRow
	Total        int
	From, To     int
	Newer, Older string // links, "" at an end
	Narrowed     bool
}

const historyPage = 50

func (s *server) history(w http.ResponseWriter, r *http.Request) {
	ctx, q := r.Context(), r.URL.Query()
	page, _ := strconv.Atoi(q.Get("page"))
	page = min(max(page, 1), store.Retention)
	v := historyView{Page: Page{Title: "Runs", Nav: "runs", Live: true}, States: []string{"active", store.StatePassed, store.StateFailed, store.StateCancelled, store.StateReused},
		Q: store.RunQuery{Suite: q.Get("suite"), State: q.Get("state"), By: q.Get("by"), Branch: q.Get("branch"), Text: q.Get("q"),
			Limit: historyPage, Offset: (page - 1) * historyPage}}
	v.Seq = s.seq(ctx)
	v.Narrowed = v.Q.Suite+v.Q.State+v.Q.By+v.Q.Branch+v.Q.Text != ""
	var err error
	if v.Facets, err = s.st.RunFacets(ctx); err != nil {
		s.fail(w, r, err)
		return
	}
	runs, total, err := s.st.FindRuns(ctx, v.Q)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if v.Rows, err = s.rows(ctx, runs); err != nil {
		s.fail(w, r, err)
		return
	}
	v.Total, v.From, v.To = total, v.Q.Offset+1, v.Q.Offset+len(runs)
	at := func(n int) string {
		link := url.Values{}
		for k, val := range map[string]string{"suite": v.Q.Suite, "state": v.Q.State, "by": v.Q.By, "branch": v.Q.Branch, "q": v.Q.Text} {
			if val != "" {
				link.Set(k, val)
			}
		}
		link.Set("page", strconv.Itoa(n))
		return "/runs?" + link.Encode()
	}
	if page > 1 {
		v.Newer = at(page - 1)
	}
	if v.To < total && len(runs) > 0 {
		v.Older = at(page + 1)
	}
	s.render(w, http.StatusOK, "history", v)
}

// compareView is what changed from one run to a later one.
type compareView struct {
	Page
	Problem  string
	From, To recentRow
	Lists    []changeList
	Same     int
}

type changeList struct {
	Name  string
	Bad   bool
	Run   string // where a row links to
	Tests []changeRow
}

type changeRow struct {
	ID, Title, File string
	Was, Is         string // times, for a test that got slower or faster
	Slow            bool
}

func (s *server) compare(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	v := compareView{Page: Page{Title: "Compare", Nav: "runs"}}
	v.Seq = s.seq(ctx)
	to, err := s.st.Run(ctx, r.URL.Query().Get("to"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	from, ok := store.Run{}, true
	if id := r.URL.Query().Get("from"); id != "" {
		from, err = s.st.Run(ctx, id)
	} else {
		from, ok, err = compare.Previous(ctx, s.st, to)
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	v.Title = fmt.Sprintf("#%s against #%s", shortID(to.ID), shortID(from.ID))
	if !ok {
		v.Title, v.Problem = "Compare", "There is no earlier run like #"+to.ID+" to compare it with."
		s.render(w, http.StatusOK, "compare", v)
		return
	}
	res, err := compare.Runs(ctx, s.st, from, to)
	var diff compare.ErrDifferent
	if errors.As(err, &diff) {
		v.Problem = err.Error()
		s.render(w, http.StatusOK, "compare", v)
		return
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	rows, err := s.rows(ctx, []store.Run{from, to})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	v.From, v.To, v.Same = rows[0], rows[1], res.Same
	list := func(name string, bad bool, run string, tests []compare.Test, times bool) {
		if len(tests) == 0 {
			return
		}
		l := changeList{Name: name, Bad: bad, Run: run}
		for _, t := range tests {
			row := changeRow{ID: t.ID, Title: t.Title, File: t.File}
			if times {
				row.Was, row.Is, row.Slow = fmtMS(t.WasMS), fmtMS(t.IsMS), t.IsMS > t.WasMS
			}
			l.Tests = append(l.Tests, row)
		}
		v.Lists = append(v.Lists, l)
	}
	list("broke", true, to.ID, res.Broke, false)
	list("fixed", false, to.ID, res.Fixed, false)
	list("still fail", true, to.ID, res.Failing, false)
	list("slower", false, to.ID, res.Slower, true)
	list("faster", false, to.ID, res.Faster, true)
	list("only in #"+shortID(to.ID), false, to.ID, res.Added, false)
	list("only in #"+shortID(from.ID), false, from.ID, res.Gone, false)
	s.render(w, http.StatusOK, "compare", v)
}

// trendWeeks is how many weeks the Trends page shows: two months fit side by side on a phone.
const trendWeeks = 8

type trendsView struct {
	Page
	Suites []suiteTrend
}

type suiteTrend struct {
	trends.Suite
	Runs        int
	Time, Flaky chart
	Rows        []weekRow
	Slow        *slowdownView
}

// chart is one series of columns, a column per week.
type chart struct {
	Title     string
	Top, Half string // the scale's labels
	Cols      []column
	Empty     string // what to say in place of a plot with no column
}

type column struct {
	Label  string // "7 Dec"
	Height float64
	Tip    string
	None   bool
}

type weekRow struct{ Week, Runs, Passed, Usual, Flaky string }

type slowdownView struct {
	trends.Slowdown
	Was, Is string
	When    string
	Commits []string
}

func (s *server) trends(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	v := trendsView{Page: Page{Title: "Trends", Nav: "trends", Live: true}}
	v.Seq = s.seq(ctx)
	names, err := s.st.SuiteNames(ctx)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	for _, name := range names {
		t, err := trends.Of(ctx, s.st, name, trendWeeks, s.now())
		if err != nil {
			s.fail(w, r, err)
			return
		}
		if st := trendOf(t); st.Runs > 0 {
			v.Suites = append(v.Suites, st)
		}
	}
	s.render(w, http.StatusOK, "trends", v)
}

func trendOf(t trends.Suite) suiteTrend {
	out := suiteTrend{Suite: t}
	var longest int64
	for _, w := range t.Weeks {
		out.Runs += w.Runs
		longest = max(longest, w.UsualMS)
	}
	top := niceTop(longest)
	round := func(ms int64) string { return strings.Replace(fmtSpan(ms), " m 00 s", " min", 1) }
	out.Time = chart{Title: "Usual time of a run that passes", Top: round(top), Half: round(top / 2)}
	out.Flaky = chart{Title: "Runs with a flaky test", Top: "100%", Half: "50%"}
	for _, w := range t.Weeks {
		label := time.UnixMilli(w.Start).Format("2 Jan")
		usual, share := "–", "–"
		if w.UsualMS > 0 {
			usual = fmtMS(w.UsualMS)
		}
		if w.Runs > 0 {
			share = fmt.Sprintf("%.0f%%", 100*w.FlakyShare())
		}
		out.Time.Cols = append(out.Time.Cols, column{Label: label, Height: float64(w.UsualMS) * 100 / float64(top), None: w.UsualMS == 0,
			Tip: fmt.Sprintf("Week of %s — %s, %s passed", label, usual, count(w.Passed, "run"))})
		out.Flaky.Cols = append(out.Flaky.Cols, column{Label: label, Height: 100 * w.FlakyShare(), None: w.Flaky == 0,
			Tip: fmt.Sprintf("Week of %s — %s, %d of %s", label, share, w.Flaky, count(w.Runs, "run"))})
		out.Rows = append(out.Rows, weekRow{label, strconv.Itoa(w.Runs), strconv.Itoa(w.Passed), usual, share})
	}
	some := func(c column) bool { return !c.None }
	if !slices.ContainsFunc(out.Time.Cols, some) {
		out.Time.Empty = "No run passed in these weeks."
	}
	if !slices.ContainsFunc(out.Flaky.Cols, some) {
		out.Flaky.Empty = "No run had a flaky test."
	}
	if d := t.Slowdown; d != nil {
		sv := slowdownView{Slowdown: *d, Was: fmtSpan(d.WasMS), Is: fmtSpan(d.IsMS), When: time.UnixMilli(d.When).Format("2 Jan, 15:04")}
		for _, c := range d.Commits {
			sv.Commits = append(sv.Commits, fmt.Sprintf("%s %s..%s", c.Repo, shortSHA(c.From), shortSHA(c.To)))
		}
		out.Slow = &sv
	}
	return out
}

func count(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	return fmt.Sprintf("%d %ss", n, what)
}

func shortSHA(sha string) string { return sha[:min(7, len(sha))] }

// niceTop is the first round time (ms) at or above v whose half is round too.
func niceTop(v int64) int64 {
	for _, s := range []int64{2, 4, 10, 20, 30, 60, 120, 240, 600, 1200, 1800, 3600} {
		if v <= s*1000 {
			return s * 1000
		}
	}
	return int64(math.Ceil(float64(v)/7_200_000)) * 7_200_000
}
