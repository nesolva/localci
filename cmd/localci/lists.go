package main

import (
	"flag"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/nesolva/localci/internal/server"
)

func init() {
	register("runs", "recent runs, newest first", true,
		agent("runs", "[--all] [--by who] [--branch b] [--state s] [--suite s] [--since seq|30m] [--flaky]", func(fs *flag.FlagSet) {
			fs.Bool("all", false, "every run, not the first 10")
			fs.Bool("flaky", false, "instead of runs: the tests that failed and then passed, with how many runs in the last 30 days")
			fs.String("by", "", "only runs asked for by somebody whose name has this text")
			fs.String("branch", "", "only runs of a branch whose name has this text")
			fs.String("state", "", "only runs that are active, passed, failed, cancelled or reused")
			fs.String("suite", "", "only runs of this suite or check")
			fs.String("since", "", "only runs touched since this event number or this long ago (30m); ends with `cursor <seq>`")
		}, cmdRuns))
	register("queue", "what is running or waiting", true,
		agent("queue", "[--all]", func(fs *flag.FlagSet) {
			fs.Bool("all", false, "every run, not the first 10")
		}, cmdQueue))
	register("status", "one screen: what is running, what is waiting, how the last runs ended", true,
		agent("status", "", nil, cmdStatus))
	register("workers", "the machines that run shards and how busy they are; `workers token` lets another machine join, `workers revoke <name>` removes it", true,
		agent("workers", "[list | token [--host h] | revoke <name>]", func(fs *flag.FlagSet) {
			fs.String("host", "", "token: the address the worker machine reaches this one at (shown in the join command)")
		}, cmdWorkers))
	register("eta", "how long a run still needs", true,
		agent("eta", "<id…>", nil, cmdETA))
}

func flagOn(e *env, name string) bool { return e.fs.Lookup(name).Value.String() == "true" }

// capped is the first listLines of items, or all of them with --all.
func capped[T any](e *env, items []T) []T {
	if !flagOn(e, "all") && len(items) > listLines {
		return items[:listLines]
	}
	return items
}

// emitOrPrint writes each item as an NDJSON object of type typ with --json, and as its line otherwise.
func emitOrPrint[T any](e *env, typ string, items []T, line func(T) string) {
	for _, it := range items {
		if e.json {
			e.emit(typ, it)
		} else {
			fmt.Fprintln(e.out, line(it))
		}
	}
}

func cmdRuns(e *env, _ []string) int {
	if flagOn(e, "flaky") {
		return cmdFlaky(e)
	}
	since := e.fs.Lookup("since").Value.String()
	limit := listLines + 1
	if flagOn(e, "all") {
		limit = 500
	}
	q := url.Values{"limit": {strconv.Itoa(limit)}}
	if since != "" {
		q.Set("since", since)
	}
	for _, name := range []string{"by", "branch", "state", "suite"} {
		if v := e.fs.Lookup(name).Value.String(); v != "" {
			q.Set(name, v)
		}
	}
	var l server.RunList
	if err := e.c.get("/api/runs?"+q.Encode(), &l); err != nil {
		return e.fail(err)
	}
	shown := capped(e, l.Runs)
	emitOrPrint(e, "run", shown, listLine)
	if len(shown) == 0 && !e.json {
		fmt.Fprintln(e.out, "no runs")
	}
	if n := l.Total - len(shown); n > 0 && !e.json {
		fmt.Fprintf(e.out, "%d more: localci runs --all\n", n)
	}
	if since != "" {
		e.cursorLine(l.Cursor)
	}
	return exitOK
}

// listLine is a run in a list: suites and checks are named so rows can be told apart.
func listLine(r server.Run) string {
	if r.State == "queued" || r.State == "preparing" || r.State == "running" {
		return runLine(r)
	}
	return finishedLine(r, true)
}

func cmdQueue(e *env, _ []string) int {
	var q server.Queue
	if err := e.c.get("/api/queue", &q); err != nil {
		return e.fail(err)
	}
	shown := capped(e, q.Runs)
	emitOrPrint(e, "run", shown, runLine)
	if !e.json {
		if len(q.Runs) == 0 {
			fmt.Fprintln(e.out, "queue empty")
		}
		if n := len(q.Runs) - len(shown); n > 0 {
			fmt.Fprintf(e.out, "%d more: localci queue --all\n", n)
		}
	}
	e.holders(capped(e, q.Others), len(q.Others))
	return exitOK
}

// holders lists what other localci on this machine hold or wait for; total counts those not shown too.
func (e *env) holders(shown []server.Holder, total int) {
	emitOrPrint(e, "holder", shown, holderLine)
	if n := total - len(shown); n > 0 && !e.json {
		fmt.Fprintf(e.out, "%d more on this machine: localci queue --all\n", n)
	}
}

// holderLine is a holder on one line. Its label and why its entry cannot be read are another process's text, so both
// are cleaned before they reach the terminal.
func holderLine(h server.Holder) string {
	if h.State == "unknown" {
		return "other localci: " + trim(h.Problem, 200)
	}
	parts := []string{"other localci"}
	switch h.State {
	case "waiting":
		parts = append(parts, waitingText(server.Run{Waiting: h.Waiting}))
	case "unreadable":
		parts = append(parts, "unreadable entry, counts as the whole machine", trim(h.Problem, 200))
	default:
		var held []string
		if h.MilliCPUs > 0 {
			cpus := strconv.FormatFloat(float64(h.MilliCPUs)/1000, 'f', -1, 64)
			if h.MilliCPUs == 1000 {
				held = append(held, cpus+" CPU")
			} else {
				held = append(held, cpus+" CPUs")
			}
		}
		if h.Memory > 0 {
			held = append(held, sizeText(h.Memory))
		}
		if h.Docker > 0 {
			held = append(held, sizeText(h.Docker)+" Docker")
		}
		if len(held) == 0 {
			parts = append(parts, "running")
		} else {
			parts = append(parts, "holds "+strings.Join(held, ", "))
		}
		if h.Alone {
			parts = append(parts, "runs alone")
		}
	}
	if label := trim(h.Label, 60); label != "" {
		parts = append(parts, label)
	}
	return strings.Join(parts, " · ")
}

func sizeText(n uint64) string {
	if n < 1<<30 {
		return fmt.Sprintf("%d MiB", n>>20)
	}
	return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
}

func cmdStatus(e *env, _ []string) int {
	var q server.Queue
	var recent server.RunList
	var w server.Workers
	if err := e.c.get("/api/queue", &q); err != nil {
		return e.fail(err)
	}
	if err := e.c.get("/api/runs?limit=12", &recent); err != nil {
		return e.fail(err)
	}
	if err := e.c.get("/api/workers", &w); err != nil {
		return e.fail(err)
	}
	running, queued := 0, 0
	for _, r := range q.Runs {
		if r.State == "queued" {
			queued++
		} else {
			running++
		}
	}
	var done []server.Run
	for _, r := range recent.Runs {
		if r.State != "queued" && r.State != "preparing" && r.State != "running" {
			done = append(done, r)
		}
	}
	if e.json {
		e.emit("status", struct {
			Running int             `json:"running"`
			Queued  int             `json:"queued"`
			Workers []server.Worker `json:"workers"`
			Gate    *server.Gate    `json:"gate,omitempty"`
		}{running, queued, w.Workers, q.Gate})
		for _, r := range q.Runs {
			e.emit("run", r)
		}
		for _, r := range done[:min(len(done), 3)] {
			e.emit("run", r)
		}
		e.holders(q.Others, len(q.Others))
		return exitOK
	}
	head := fmt.Sprintf("localci up · %d running · %d queued", running, queued)
	if len(w.Workers) > 0 {
		head += fmt.Sprintf(" · %d/%d cpus busy", w.Workers[0].UsedCPUs, w.Workers[0].CPUs)
	}
	fmt.Fprintln(e.out, head)
	active := q.Runs[:min(len(q.Runs), 6)]
	for _, r := range active {
		fmt.Fprintln(e.out, runLine(r))
	}
	if n := len(q.Runs) - len(active); n > 0 {
		fmt.Fprintf(e.out, "%d more: localci queue --all\n", n)
	}
	room := listLines - 1 - len(active)
	if len(q.Runs) > len(active) {
		room--
	}
	others := q.Others
	if len(others) > room {
		others = others[:room-1] // the last line says how many are left out; the runs above leave room for two at least
	}
	e.holders(others, len(q.Others))
	room -= len(others)
	if len(q.Others) > len(others) {
		room--
	}
	for _, r := range done[:min(len(done), max(min(room, 3), 0))] {
		fmt.Fprintln(e.out, listLine(r))
	}
	return exitOK
}

func usualText(ms int64) string {
	if ms <= 0 {
		return ""
	}
	return " · usually " + fmtDur(time.Duration(ms)*time.Millisecond)
}

func cmdETA(e *env, ids []string) int {
	if len(ids) == 0 {
		fmt.Fprintln(e.err, "usage: localci eta <id…>")
		return exitUsage
	}
	for _, id := range ids {
		var r server.RunDetail
		if err := e.c.get("/api/runs/"+url.PathEscape(id), &r); err != nil {
			return e.fail(err)
		}
		if e.json {
			e.emit("eta", struct {
				Run   string `json:"run"`
				State string `json:"state"`
				ETAMS int64  `json:"eta_ms"`
				// StartsInMS is the part of it spent waiting; UsualMS what a run like this takes.
				StartsInMS int64 `json:"starts_in_ms,omitempty"`
				UsualMS    int64 `json:"usual_ms,omitempty"`
			}{r.ID, r.State, r.ETAMS, r.StartsInMS, r.UsualMS})
			continue
		}
		switch {
		case r.State == "queued" || r.State == "preparing" || r.State == "running":
			if r.ETAMS > 0 {
				fmt.Fprintf(e.out, "#%s %s · %s left%s%s\n", r.ID, r.State, fmtETA(r.ETAMS), startsText(r.Run), usualText(r.UsualMS))
			} else {
				fmt.Fprintf(e.out, "#%s %s · no estimate yet%s\n", r.ID, r.State, startsText(r.Run))
			}
		default:
			fmt.Fprintln(e.out, finishedLine(r.Run, false))
		}
	}
	return exitOK
}
