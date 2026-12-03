package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/nesolva/localci/internal/server"
)

func init() {
	register("map", "which tests reach a file, and what a test reaches, from the stored coverage (runs nothing)", true,
		agent("map", "[--suite s] (--file <path>... | --test <id>...)\n\nPaths are relative to the repository. It reads the per-test coverage past runs stored; it runs nothing.", func(fs *flag.FlagSet) {
			fs.String("suite", "", "suite to look at (default: the only one configured)")
			fs.Var(&values{}, "file", "a file: which tests reach it (repeat it, or list more after it)")
			fs.Var(&values{}, "test", "a test id: what it reached when last measured (repeat it, or list more after it)")
		}, cmdMap))
}

// values collects a flag given more than once.
type values []string

func (v *values) String() string     { return strings.Join(*v, " ") }
func (v *values) Set(s string) error { *v = append(*v, s); return nil }

func cmdMap(e *env, args []string) int {
	files := *e.fs.Lookup("file").Value.(*values)
	tests := *e.fs.Lookup("test").Value.(*values)
	if (len(files) == 0) == (len(tests) == 0) {
		fmt.Fprintln(e.err, "localci: give --file <path> or --test <id>: exactly one of the two")
		return exitUsage
	}
	// `--file a b` is `--file a --file b`.
	q, key, asked := url.Values{}, "file", files
	if len(tests) > 0 {
		key, asked = "test", tests
	}
	asked = append(slices.Clone(asked), args...)
	if slices.Contains(asked, "") {
		fmt.Fprintf(e.err, "localci: --%s needs a value\n", key)
		return exitUsage
	}
	q[key] = asked
	if s := e.fs.Lookup("suite").Value.String(); s != "" {
		q.Set("suite", s)
	}
	var m server.TestMap
	if err := e.c.get("/api/map?"+q.Encode(), &m); err != nil {
		return e.fail(err)
	}
	switch {
	case e.json:
		printMapJSON(e, key, m)
	case !m.Configured:
		fmt.Fprintf(e.out, "no coverage is configured for suite %s\n", m.Suite)
	case key == "file":
		printMapFiles(e, m)
	default:
		printMapTests(e, m)
	}
	return exitOK
}

// printMapJSON prints one object: what was asked and nothing of what only the text needs.
func printMapJSON(e *env, key string, m server.TestMap) {
	var v any = struct {
		Suite      string           `json:"suite"`
		Configured bool             `json:"configured"`
		Tests      []server.MapTest `json:"tests"`
	}{m.Suite, m.Configured, m.Tests}
	if key == "file" {
		v = struct {
			Suite      string           `json:"suite"`
			Configured bool             `json:"configured"`
			Learnt     server.MapLearnt `json:"learnt"`
			Unmeasured []string         `json:"unmeasured"`
			Files      []server.MapFile `json:"files"`
		}{m.Suite, m.Configured, m.Learnt, m.Unmeasured, m.Files}
	}
	b, _ := json.Marshal(v)
	fmt.Fprintln(e.out, string(b))
}

// printMapFiles prints every test of every file, however many: a cut list would read as the whole of them.
func printMapFiles(e *env, m server.TestMap) {
	for _, f := range m.Files {
		if len(f.Tests) == 0 {
			fmt.Fprintf(e.out, "no test known to reach %s\n", printable(f.Path))
			continue
		}
		fmt.Fprintln(e.out, printable(f.Path))
		for i, t := range f.Tests {
			if i == 0 || t.File != f.Tests[i-1].File {
				fmt.Fprintf(e.out, "  %s\n", testFile(t.File))
			}
			fmt.Fprintf(e.out, "    %s  %s\n", printable(t.ID), printable(t.Title))
		}
	}
	if n := len(m.Unmeasured); n > 0 {
		what := "it"
		if len(m.Files) > 1 {
			what = "any of these files"
		}
		fmt.Fprintf(e.out, "%d of %d tests have no coverage yet: they could reach %s\n", n, m.Total, what)
	}
	if m.Learnt.Newest == 0 {
		fmt.Fprintln(e.out, "no coverage learnt yet")
	} else {
		at := ""
		if m.Learnt.Commit != "" {
			at = " at commit " + short(printable(m.Learnt.Commit))
		}
		fmt.Fprintf(e.out, "coverage last learnt %s%s\n", mapTime(m.Learnt.Newest), at)
	}
	if m.Backends {
		fmt.Fprintln(e.out, "tests run on workers are not measured: this suite's coverage backends are collected on this machine only")
	} else {
		fmt.Fprintln(e.out, "coverage the runner reports with relative paths is counted for tests run on workers too")
	}
}

func printMapTests(e *env, m server.TestMap) {
	for _, t := range m.Tests {
		fmt.Fprintf(e.out, "%s  %s  %s\n", printable(t.ID), testFile(t.File), printable(t.Title))
		switch {
		case !t.Measured:
			fmt.Fprintln(e.out, "  no coverage yet: never measured, or dropped")
		case len(t.Files) == 0:
			fmt.Fprintf(e.out, "  reached no file when last measured, %s\n", mapTime(m.MeasuredAt[t.ID]))
		default:
			fmt.Fprintf(e.out, "  reached when last measured, %s:\n", mapTime(m.MeasuredAt[t.ID]))
			for _, f := range t.Files {
				fmt.Fprintf(e.out, "    %s\n", printable(f))
			}
		}
	}
}

// testFile is empty for a test known only from its coverage: the runs that named it are gone.
func testFile(f string) string {
	if f == "" {
		return "(file not recorded)"
	}
	return printable(f)
}

func mapTime(ms int64) string { return time.UnixMilli(ms).UTC().Format("2006-01-02 15:04 UTC") }
