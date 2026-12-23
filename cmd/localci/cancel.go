package main

import (
	"fmt"
	"net/url"

	"github.com/nesolva/localci/internal/server"
	"github.com/nesolva/localci/internal/store"
)

func init() {
	register("cancel", "stop runs that are waiting or running", true, agent("cancel", "<id…>", nil, cmdCancel))
}

func cmdCancel(e *env, ids []string) int {
	if len(ids) == 0 {
		fmt.Fprintln(e.err, "usage: localci cancel <id…>")
		return exitUsage
	}
	for _, id := range ids {
		var r server.Run
		if err := e.c.post("/api/runs/"+url.PathEscape(id)+"/cancel", struct{}{}, &r); err != nil {
			return e.fail(err)
		}
		switch {
		case e.json:
			e.emit("run", r)
		case store.Terminal(r.State):
			fmt.Fprintln(e.out, finishedLine(r, true))
		default: // a running one tears its stack down first
			fmt.Fprintf(e.out, "#%s stopping %s · localci wait %s\n", r.ID, r.Suite, r.ID)
		}
	}
	return exitOK
}
