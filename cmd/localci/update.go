package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	release "github.com/nesolva/localci/internal/update"
)

func init() {
	register("update", "install the latest release and restart the server once the runs that are going end; --check only looks", false,
		agent("update", "[--check]", func(fs *flag.FlagSet) {
			fs.Bool("check", false, "say whether there is a newer release, change nothing")
		}, cmdUpdate))
}

func cmdUpdate(e *env, _ []string) int {
	if flagOn(e, "check") {
		return updateCheck(e.out, e.err)
	}
	var st release.Status
	err := e.c.post("/api/update", struct{}{}, &st)
	var ae *apiError
	switch {
	case err == nil:
		return followUpdate(e, st)
	case errors.As(err, &ae) && ae.status != 0 && ae.status != 404: // the server answered: it knows better
		if ae.msg == release.ErrNone.Error() {
			fmt.Fprintf(e.out, "localci %s is the latest version\n", versionString())
			return exitOK
		}
		return e.fail(err)
	}
	// No server, or one from before updates: replace the file this command runs from.
	exe, err := os.Executable()
	if err != nil {
		return e.fail(err)
	}
	v, err := release.Install(context.Background(), versionString(), exe)
	if errors.Is(err, release.ErrNone) {
		fmt.Fprintf(e.out, "localci %s is the latest version\n", versionString())
		return exitOK
	}
	if err != nil {
		return e.fail(err)
	}
	fmt.Fprintf(e.out, "installed localci %s", v)
	if ae != nil && ae.status == 404 {
		fmt.Fprint(e.out, " · restart `localci serve` to use it")
	}
	fmt.Fprintln(e.out)
	return exitOK
}

func updateCheck(out, errw io.Writer) int {
	v := versionString()
	r, err := release.Latest(context.Background())
	switch {
	case err != nil:
		return die(errw, "localci:", exitInfra, err)
	case release.Newer(r.Version, v):
		fmt.Fprintf(out, "localci %s is available (this is %s) · localci update · %s\n", r.Version, v, r.Notes)
	case release.Released(v):
		fmt.Fprintf(out, "localci %s is the latest version\n", v)
	default:
		fmt.Fprintf(out, "this is %s, not a release; the latest is %s\n", v, r.Version)
	}
	return exitOK
}

// followUpdate reports on the server's update until it has restarted, failed, or only waits for runs to end.
func followUpdate(e *env, st release.Status) int {
	target, said := st.Latest, ""
	for deadline := time.Now().Add(16 * time.Minute); time.Now().Before(deadline); time.Sleep(300 * time.Millisecond) {
		switch {
		case st.Current == target:
			fmt.Fprintf(e.out, "localci %s is running\n", target)
			return exitOK
		case st.Phase == release.Failed:
			fmt.Fprintln(e.err, "localci: update:", st.Error)
			return exitInfra
		case st.Phase == release.Waiting:
			fmt.Fprintf(e.out, "installed localci %s · the server restarts when %s\n", target, plural(st.Runs, "run ends", "runs end"))
			return exitOK
		case st.Phase == release.Installing && said != st.Phase:
			said = st.Phase
			fmt.Fprintf(e.out, "installing localci %s\n", target)
		}
		var now release.Status
		if e.c.get("/api/update", &now) == nil { // no answer: it is restarting
			st = now
		}
	}
	fmt.Fprintln(e.err, "localci: the server did not come back; see its log, or start it with `localci serve`")
	return exitInfra
}
