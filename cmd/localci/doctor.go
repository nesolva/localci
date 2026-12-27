package main

import (
	"context"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"

	"github.com/nesolva/localci/internal/config"
	"github.com/nesolva/localci/internal/doctor"
	"github.com/nesolva/localci/internal/suite"
)

func init() {
	register("doctor", "check this machine and report what it can run", false, cmdDoctor)
}

func cmdDoctor(args []string, stdout, stderr io.Writer) int {
	eff, _, code := load("doctor", args, stderr, nil)
	if eff == nil {
		return code
	}
	doctorCapacity(stdout, eff)
	doctorPrepare(stdout, eff)

	in := doctor.Input{
		Port:    eff.Server.Port,
		DataDir: config.DataDir(),
		Repos:   len(eff.Repos),
	}
	for _, r := range eff.Repos {
		if r.Path != "" {
			in.Paths = append(in.Paths, doctor.RepoPath{Name: r.Name, Path: r.Path})
		}
	}
	results := doctor.Run(context.Background(), in, doctor.SystemDeps())
	tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	for _, r := range results {
		fmt.Fprintf(tw, "%s\t%s\t%s\n", strings.ToUpper(string(r.Status)), r.Name, r.Detail)
		if r.Fix != "" {
			fmt.Fprintf(tw, "\t\t-> %s\n", r.Fix)
		}
	}
	tw.Flush()
	if doctor.Failed(results) {
		return 1
	}
	return 0
}

// doctorCapacity is what doctor says about the capacity settings, before it checks the machine.
func doctorCapacity(w io.Writer, eff *config.Effective) {
	c := eff.Capacity
	fmt.Fprintf(w, "capacity  %d check slots, %d job slots (%d CPUs, %s, Docker %s)\n",
		c.CheckSlots, c.JobSlots, c.CPUs, memoryLabel(c.Memory, c.Reserve, c.MemoryUnknown), dockerLabel(c.DockerMemory))
	fmt.Fprintf(w, "gate      %s\n", gateLabel(c.Gate))
	if p := eff.ReserveTooLarge; p != nil {
		fmt.Fprintf(w, "reserve   %v\n", p)
	}
	fmt.Fprintln(w)
}

// doctorPrepare says, for each prepare step that has a cache_key and nothing to keep, that it runs on every run: the
// checkout removes what the step builds, so the key can never let it be skipped. A config that does not parse as
// suites is for the server to report, not for this line.
func doctorPrepare(w io.Writer, eff *config.Effective) {
	suites, err := suite.FromConfig(eff.Suites)
	if err != nil {
		return
	}
	said := false
	for _, s := range suites {
		for i, p := range s.Prepare {
			if p.NeverSkipped() {
				said = true
				fmt.Fprintf(w, "prepare step %d (%s): cache_key without keep, so it runs every time: the checkout removes what it builds. Add keep: [paths].\n", i+1, p.Repo)
			}
		}
	}
	if said {
		fmt.Fprintln(w)
	}
}

// gateLabel says what capacity.gate does.
func gateLabel(gate string) string {
	switch gate {
	case "warn":
		return "warn: the log says what would have waited, nothing waits"
	case "off":
		return "off: the machine is not read"
	}
	return "on: work waits while the machine is busy"
}

func dockerLabel(mem uint64) string {
	if mem == 0 {
		return "not running"
	}
	return config.FormatSize(mem)
}

// memoryLabel says what localci may use and what it keeps back. Unknown memory
// is said as such: it is not "no limit", and the slot numbers above are 1.
func memoryLabel(mem, reserve uint64, unknown bool) string {
	switch {
	case unknown:
		return "memory unknown"
	case mem == 0:
		return config.FormatSize(0) + " memory" // set to 0 by hand: no limit, as it always printed
	}
	return fmt.Sprintf("%s memory, %s kept free", config.FormatSize(mem), config.FormatSize(reserve))
}
