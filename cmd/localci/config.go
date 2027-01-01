package main

import (
	"flag"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/nesolva/localci/internal/explore"
)

func init() {
	register("config", "show the effective configuration and where each value comes from", false, cmdConfig)
}

func cmdConfig(args []string, stdout, stderr io.Writer) int {
	var asJSON *bool
	eff, _, code := load("config", args, stderr, func(fs *flag.FlagSet) {
		asJSON = fs.Bool("json", false, "print JSON: every value with its source")
	})
	if eff == nil {
		return code
	}
	if *asJSON {
		b, err := eff.JSON()
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		fmt.Fprintln(stdout, string(b))
		return 0
	}
	if eff.FileFound {
		fmt.Fprintf(stdout, "# config file: %s\n", eff.File)
	} else {
		fmt.Fprintf(stdout, "# config file: %s (not found, using defaults)\n", eff.File)
	}
	var rows [][3]string
	for _, l := range eff.Lines() {
		if l.Key == "suites" && len(eff.Config.Suites) > 0 {
			l.Value = strings.Join(slices.Sorted(maps.Keys(eff.Config.Suites)), ", ") + " (--json shows them whole)"
		}
		rows = append(rows, [3]string{l.Key, l.Value, string(l.Source)})
		if l.Key == "explore" {
			rows = append(rows, exploreRows(eff.Config.Explore)...)
		}
	}
	// A value longer than this does not widen the column: one long line must not pad all the others.
	const wide = 48
	var kw, vw int
	for _, r := range rows {
		kw = max(kw, utf8.RuneCountInString(r[0]))
		if n := utf8.RuneCountInString(r[1]); n <= wide {
			vw = max(vw, n)
		}
	}
	for _, r := range rows {
		fmt.Fprintf(stdout, "%-*s  %-*s  (%s)\n", kw, r[0], vw, r[1], r[2])
	}
	if err := eff.Validate(); err != nil {
		fmt.Fprintln(stderr, "note:", err)
	}
	return 0
}

// exploreRows shows what the explore section resolves to once its defaults apply: the agent command is the one
// thing a reader of `explore` cannot see in the file when they left it out.
func exploreRows(section map[string]any) [][3]string {
	c, err := explore.Parse(section)
	if err != nil || c == nil {
		return nil
	}
	agent, _ := section["agent"].(map[string]any)
	source := func(key string) string {
		if _, ok := agent[key]; ok {
			return "file"
		}
		return "default"
	}
	env := "(none)"
	if len(c.Agent.Env) > 0 {
		env = strings.Join(c.Agent.Env, ", ")
	}
	return [][3]string{
		{"explore.agent.command", c.Agent.Command, source("command")},
		{"explore.agent.minutes", strconv.Itoa(c.Agent.Minutes), source("minutes")},
		{"explore.agent.env", env, source("env")},
	}
}
