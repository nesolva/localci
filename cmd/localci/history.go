package main

import (
	"flag"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/nesolva/localci/internal/compare"
	"github.com/nesolva/localci/internal/server"
)

func init() {
	register("compare", "what changed between two runs: broke, fixed, slower, faster", true,
		agent("compare", "[<older>] <id> [--all]\n\nWith one id, against the run before it that ran the same tests.", func(fs *flag.FlagSet) {
			fs.Bool("all", false, "every test, not the first 10 of each kind")
		}, cmdCompare))
	register("trends", "each suite week by week: its usual time, its flaky runs, and since which commit it is slower", true,
		agent("trends", "[--suite s] [--weeks 8]", func(fs *flag.FlagSet) {
			fs.String("suite", "", "only this suite")
			fs.Int("weeks", 8, "how far back to look, this week included")
		}, cmdTrends))
}

func cmdCompare(e *env, ids []string) int {
	if len(ids) != 1 && len(ids) != 2 {
		fmt.Fprintln(e.err, "usage: localci compare [<older>] <id> [--all]")
		return exitUsage
	}
	q := url.Values{"to": {ids[len(ids)-1]}}
	if len(ids) == 2 {
		q.Set("from", ids[0])
	}
	var c server.Comparison
	if err := e.c.get("/api/compare?"+q.Encode(), &c); err != nil {
		return e.fail(err)
	}
	if e.json {
		e.emit("comparison", c)
		return exitOK
	}
	fmt.Fprintln(e.out, "was", finishedLine(c.From, false))
	fmt.Fprintln(e.out, "now", finishedLine(c.To, false))
	changed := 0
	list := func(name string, tests []compare.Test, times bool) {
		changed += len(tests)
		if len(tests) == 0 {
			return
		}
		fmt.Fprintf(e.out, "%d %s\n", len(tests), name)
		for _, t := range capped(e, tests) {
			line := "  " + printable(t.File) + " " + trim(t.Title, 100)
			if times {
				line += fmt.Sprintf(" · %s, was %s", fmtDur(time.Duration(t.IsMS)*time.Millisecond), fmtDur(time.Duration(t.WasMS)*time.Millisecond))
			}
			fmt.Fprintln(e.out, line)
		}
		if n := len(tests) - len(capped(e, tests)); n > 0 {
			fmt.Fprintf(e.out, "  %d more: localci compare %s %s --all\n", n, c.From.ID, c.To.ID)
		}
	}
	list("broke", c.Broke, false)
	list("fixed", c.Fixed, false)
	list("still failing", c.Failing, false)
	list("slower", c.Slower, true)
	list("faster", c.Faster, true)
	list("only in #"+c.To.ID, c.Added, false)
	list("only in #"+c.From.ID, c.Gone, false)
	if changed == 0 {
		fmt.Fprintln(e.out, "nothing changed")
	}
	return exitOK
}

func cmdTrends(e *env, _ []string) int {
	q := url.Values{"weeks": {e.fs.Lookup("weeks").Value.String()}}
	if s := e.fs.Lookup("suite").Value.String(); s != "" {
		q.Set("suite", s)
	}
	var t server.Trends
	if err := e.c.get("/api/trends?"+q.Encode(), &t); err != nil {
		return e.fail(err)
	}
	for _, s := range t.Suites {
		if e.json {
			e.emit("trend", s)
			continue
		}
		fmt.Fprintln(e.out, printable(s.Name))
		none := true
		for _, w := range s.Weeks {
			if w.Runs == 0 {
				continue
			}
			none = false
			line := fmt.Sprintf("  week of %s · %s · %d passed", time.UnixMilli(w.Start).Format("2 Jan"), plural(w.Runs, "run", "runs"), w.Passed)
			line += usualText(w.UsualMS)
			if w.Flaky > 0 {
				line += " · " + strconv.Itoa(int(100*w.FlakyShare()+.5)) + "% with a flaky test"
			}
			fmt.Fprintln(e.out, line)
		}
		if none {
			fmt.Fprintln(e.out, "  no run of the whole suite in these weeks")
		}
		if d := s.Slowdown; d != nil {
			parts := []string{fmt.Sprintf("  slower since #%s (%s): %s → %s", d.Run, time.UnixMilli(d.When).Format("2 Jan"),
				fmtDur(time.Duration(d.WasMS)*time.Millisecond), fmtDur(time.Duration(d.IsMS)*time.Millisecond))}
			for _, c := range d.Commits {
				parts = append(parts, fmt.Sprintf("%s %s..%s", printable(c.Repo), short(c.From), short(c.To)))
			}
			fmt.Fprintln(e.out, strings.Join(append(parts, "localci compare "+d.Before+" "+d.Run), " · "))
		}
	}
	if len(t.Suites) == 0 && !e.json {
		fmt.Fprintln(e.out, "no suite has run yet")
	}
	return exitOK
}
