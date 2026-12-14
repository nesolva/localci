package main

import (
	"flag"
	"fmt"
	"slices"
	"time"

	"github.com/nesolva/localci/internal/server"
	"github.com/nesolva/localci/internal/store"
)

// pollEvery is how often wait asks the server; tests shorten it.
var pollEvery = time.Second

func init() {
	register("wait", "wait for runs to finish and say how they ended", true,
		agent("wait", "<id…> [--timeout 30m]", func(fs *flag.FlagSet) {
			fs.Duration("timeout", defaultWait, "give up after this long (exit 4)")
		}, func(e *env, ids []string) int {
			if len(ids) == 0 {
				fmt.Fprintln(e.err, "usage: localci wait <id…>")
				return exitUsage
			}
			d, _ := time.ParseDuration(e.fs.Lookup("timeout").Value.String())
			return waitFor(e, ids, d)
		}))
}

// waitFor blocks until every run is finished, printing each one's line as it ends, and returns the exit code of
// the worst outcome. While a run waits to start, stderr says why: stdout is what scripts read.
func waitFor(e *env, ids []string, timeout time.Duration) int {
	deadline := time.Now().Add(timeout)
	pending := append([]string(nil), ids...)
	var codes []int
	said := map[string]string{} // the kind of reason last said for each run
	for len(pending) > 0 {
		var still []string
		var held []string // the runs of still that are not running, so may be waiting
		for _, id := range pending {
			var r server.RunDetail
			if err := e.c.get("/api/runs/"+id, &r); err != nil {
				return e.fail(err)
			}
			if !store.Terminal(r.State) {
				still = append(still, id)
				if r.State != store.StateRunning {
					held = append(held, id)
				}
				continue
			}
			if e.json {
				e.emit("run", r.Run)
			} else {
				fmt.Fprintln(e.out, runLine(r.Run))
			}
			codes = append(codes, exitOf(r.Run))
		}
		pending = still
		if len(pending) == 0 {
			break
		}
		if time.Now().After(deadline) {
			for _, id := range pending {
				if e.json {
					e.emit("timeout", struct {
						Run string `json:"run"`
					}{id})
				} else {
					fmt.Fprintf(e.out, "#%s still not finished after %s · localci wait %s\n", id, fmtDur(timeout), id)
				}
			}
			return exitTimeout
		}
		if len(held) > 0 {
			sayWhy(e, held, said, time.Until(deadline))
		}
		time.Sleep(pollEvery)
	}
	return worst(codes...)
}

// sayWhy prints what each run waits for, once for every kind of reason: a new figure is not news. It only informs,
// so a queue that cannot be read says nothing, and it never takes longer than what is left of the wait.
func sayWhy(e *env, ids []string, said map[string]string, left time.Duration) {
	hc := *e.c.hc
	hc.Timeout = max(min(hc.Timeout, left), time.Millisecond) // zero would mean no limit
	c := *e.c
	c.hc = &hc
	var q server.Queue
	if c.get("/api/queue", &q) != nil {
		return
	}
	for _, r := range q.Runs {
		text := waitingText(r)
		if text == "" || !slices.Contains(ids, r.ID) || said[r.ID] == r.Waiting.Why {
			continue
		}
		said[r.ID] = r.Waiting.Why
		fmt.Fprintf(e.err, "#%s %s\n", r.ID, text)
	}
}
