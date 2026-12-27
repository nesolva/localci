// Package shard splits a suite into shards that finish together, gives each
// shard its own database cloned from a template, and finds tests that only
// fail when they run next to others.
package shard

import (
	"cmp"
	"slices"
	"time"

	"github.com/nesolva/localci/internal/capacity"
)

// TestID identifies a test across runs (hash of project, file and title path).
type TestID string

// defaultDuration stands in for every test when nothing is known about any.
const defaultDuration = 10 * time.Second

// Layout is the split of one suite run.
type Layout struct {
	Shards   [][]TestID    // one list per shard, in execution order; never empty
	Serial   []TestID      // tests that run alone after the parallel part
	Makespan time.Duration // estimated time of the slowest shard
	Alone    time.Duration // estimated time of the serial group
}

// Plan places tests on n shards, longest first onto the least loaded shard
// (LPT), so the shards end at about the same time. Tests in serial are kept
// out of the shards. A test without a known duration counts as the median of
// the known ones (10 s when none is known). The result depends only on the
// input values, never on map order.
func Plan(tests []TestID, medians map[TestID]time.Duration, n int, serial map[TestID]bool) Layout {
	fill := median(tests, medians)
	dur := func(id TestID) time.Duration {
		if d, ok := medians[id]; ok && d > 0 {
			return d
		}
		return fill
	}

	var parallel, alone []TestID
	for _, id := range tests {
		if serial[id] {
			alone = append(alone, id)
		} else {
			parallel = append(parallel, id)
		}
	}
	byLongest := func(a, b TestID) int {
		if c := cmp.Compare(dur(b), dur(a)); c != 0 {
			return c
		}
		return compareIDs(a, b)
	}
	slices.SortFunc(parallel, byLongest)
	slices.SortFunc(alone, byLongest)

	n = max(min(n, len(parallel)), 1)
	load := make([]time.Duration, n)
	shards := make([][]TestID, n)
	for _, id := range parallel {
		i := 0
		for j := range load {
			if load[j] < load[i] {
				i = j
			}
		}
		shards[i] = append(shards[i], id)
		load[i] += dur(id)
	}
	if len(parallel) == 0 {
		shards = nil
	}

	p := Layout{Shards: shards, Serial: alone}
	for _, l := range load {
		p.Makespan = max(p.Makespan, l)
	}
	for _, id := range alone {
		p.Alone += dur(id)
	}
	return p
}

func compareIDs(a, b TestID) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// median of the known durations of tests; the default when there are none.
func median(tests []TestID, medians map[TestID]time.Duration) time.Duration {
	var known []time.Duration
	for _, id := range tests {
		if d := medians[id]; d > 0 {
			known = append(known, d)
		}
	}
	if len(known) == 0 {
		return defaultDuration
	}
	slices.Sort(known)
	mid := len(known) / 2
	if len(known)%2 == 1 {
		return known[mid]
	}
	return (known[mid-1] + known[mid]) / 2
}

// Cost is what one shard needs: its CPUs, memory and Docker memory, stack included.
type Cost struct {
	CPUs      int    // whole CPUs; used when MilliCPUs is 0
	MilliCPUs int    // thousandths of a CPU, so a shard that peaked at 1.11 CPUs counts as 1.11
	Memory    uint64 // bytes
	// Docker is the Docker VM memory one shard asks for. 0 means Memory: a shard's stack lives in the VM.
	Docker uint64
	// NoDocker says a shard asks for no Docker memory at all (a suite without a stack, or `docker_memory: 0`):
	// the VM then never limits the count.
	NoDocker bool
	// Split says how much of CPUs and Memory is the stack, when the two were measured apart.
	Split Split
}

// DefaultCost is used until a shard's real cost has been measured.
var DefaultCost = Cost{CPUs: 1, Memory: 3 << 29} // 1 CPU, 1.5 GiB

// Milli is the CPU cost in thousandths of a CPU, the default when nothing is set.
func (c Cost) Milli() int {
	switch {
	case c.MilliCPUs > 0:
		return c.MilliCPUs
	case c.CPUs > 0:
		return c.CPUs * 1000
	}
	return DefaultCost.CPUs * 1000
}

// DockerMemory is the Docker VM memory one shard asks for, 0 when it asks for none.
func (c Cost) DockerMemory() uint64 {
	switch {
	case c.NoDocker:
		return 0
	case c.Docker > 0:
		return c.Docker
	}
	return c.memory()
}

func (c Cost) memory() uint64 {
	if c.Memory == 0 {
		return DefaultCost.Memory
	}
	return c.Memory
}

// What bounded an automatic shard count (`limited_by` of the run.planned event).
const (
	LimitCPU    = "cpu"
	LimitMemory = "memory"
	LimitDocker = "docker"
	LimitTests  = "tests"
)

// Load is what a run asks for: CPU in thousandths, and the host's and the Docker VM's memory in bytes.
type Load struct {
	MilliCPUs      int
	Memory, Docker uint64
}

// Demand is what the shards of a run ask for at one isolation level. The automatic count and the admission both take
// their figures from it, so a run sized to fit asks for what it was sized with.
type Demand struct {
	Once Load // paid once by the run, however many shards it has
	Each Load // what every shard adds
}

// DemandOf is the demand of shards that cost per at level. With tenant they share one stack, paid once with its
// Docker memory, and each shard adds its lane: the two are per.Split, or StackShare of the memory (and all of the
// CPU on every shard) while they were never measured apart. With shared-db each has a stack of its own and they ask
// the Docker VM once, for they share the database. Otherwise ("" or isolated) every shard pays for all of it.
func DemandOf(level string, per Cost) Demand {
	cpu, mem, docker := per.Milli(), per.memory(), per.DockerMemory()
	switch level {
	case LevelTenant:
		stack, lane := Load{Memory: uint64(float64(mem) * StackShare)}, cpu
		if s := per.Split; s.StackMemory > 0 && s.StackMemory <= mem {
			stack, lane = Load{MilliCPUs: s.StackMilli, Memory: s.StackMemory}, max(s.LaneMilli, LaneFloorMilli)
		}
		each := Load{MilliCPUs: lane, Memory: mem - stack.Memory}
		stack.Docker = docker
		return Demand{Once: stack, Each: each}
	case LevelSharedDB:
		return Demand{Once: Load{Docker: docker}, Each: Load{MilliCPUs: cpu, Memory: mem}}
	}
	return Demand{Each: Load{cpu, mem, docker}}
}

// Of is what n shards ask for; none ask for nothing.
func (d Demand) Of(n int) Load {
	if n <= 0 {
		return Load{}
	}
	return Load{
		MilliCPUs: d.Once.MilliCPUs + n*d.Each.MilliCPUs,
		Memory:    d.Once.Memory + uint64(n)*d.Each.Memory,
		Docker:    d.Once.Docker + uint64(n)*d.Each.Docker,
	}
}

// Ask is what a run asks of the machine when it sizes its shards.
type Ask struct {
	Per   Cost // one shard
	Tests int  // the parallel tests: never more shards than these
	// Level is the isolation level the shards will run at ("" is isolated); it says what they ask for (see
	// DemandOf). Where they share a database the Docker VM's memory does not limit the count, except that the one
	// stack of tenant must fit in it.
	Level string
	// MemoryUnknown says the machine's memory could not be worked out and the scheduler admits one at a time:
	// unknown is not unlimited. A memory of 0 without it is a limit the user set to none.
	MemoryUnknown bool
}

// Fit is an automatic shard count and what bounded it.
type Fit struct {
	Shards    int
	LimitedBy string // LimitCPU, LimitMemory, LimitDocker or LimitTests
}

// PlanMachine is where automatic shard counts come from: as many shards as live (the CPUs, the memory the
// scheduler hands out now and the Docker VM's memory, each 0 when unlimited or unknown) can feed, never more than
// the tests and never fewer than one. An automatic count never exceeds what the scheduler would admit; a
// `shards: N` fixed in the suite is not sized here and is never changed.
func PlanMachine(live capacity.Machine, ask Ask) Fit {
	per := ask.Per
	if ask.MemoryUnknown {
		return Fit{1, LimitMemory}
	}
	d := DemandOf(ask.Level, per)
	if ask.Level == LevelTenant {
		if live.DockerMemory > 0 && live.DockerMemory < d.Once.Docker {
			return Fit{1, LimitDocker} // not even one stack fits the VM
		}
		if live.FreeMemory > 0 {
			if live.FreeMemory <= d.Once.Memory {
				return Fit{1, LimitMemory}
			}
			live.FreeMemory -= d.Once.Memory
		}
	}
	mem, docker := d.Each.Memory, d.Each.Docker

	n, by := max(ask.Tests, 1), LimitTests
	bound := func(limit int, name string) {
		if limit < n {
			n, by = limit, name
		}
	}
	if live.CPUs > 0 {
		bound(max(live.CPUs*1000-d.Once.MilliCPUs, 0)/d.Each.MilliCPUs, LimitCPU)
	}
	if live.FreeMemory > 0 && mem > 0 {
		bound(int(live.FreeMemory/mem), LimitMemory)
	}
	if live.DockerMemory > 0 && docker > 0 {
		bound(int(live.DockerMemory/docker), LimitDocker)
	}
	return Fit{max(n, 1), by}
}
