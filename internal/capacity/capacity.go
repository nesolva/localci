// Package capacity works out what this machine can run: logical CPUs, free
// memory, the Docker VM's memory, and the number of parallel slots that follow.
package capacity

import (
	"context"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/nesolva/localci/internal/machine"
)

// DockerMemPerCheck is what a check that starts containers is assumed to need of the Docker VM; it also sizes the
// slots.
const DockerMemPerCheck = 2 << 30

const (
	gib = uint64(1) << 30

	// memPerCheck is the memory one check is assumed to need until its real cost
	// is measured.
	memPerCheck = gib * 3 / 2
	maxSlots    = 32

	// The memory kept for the rest of the machine is a sixth of its RAM, never
	// under MinReserve or over maxReserve, and never more than half of the RAM.
	MinReserve = gib
	maxReserve = 2 * gib
)

// Machine is a snapshot of what the host offers.
type Machine struct {
	CPUs         int    // logical CPUs
	TotalMemory  uint64 // bytes of RAM the machine has (0 when it cannot be read)
	FreeMemory   uint64 // bytes available without swapping, measured once at detection
	Docker       bool   // the Docker daemon answers
	DockerMemory uint64 // bytes the Docker daemon can use (0 when Docker is not running)
	Mise         bool   // mise is on PATH
}

// Detect inspects the host. Missing information degrades to "unknown" (zero)
// rather than failing: a machine we cannot measure still gets a safe minimum.
func Detect(ctx context.Context) Machine {
	m := Machine{CPUs: runtime.NumCPU()}
	// The probe reads the kernel's own counters: no child process.
	s, _ := machine.New(machine.SystemClock).Read(ctx) // a partial sample is fine: a missing figure stays 0
	m.TotalMemory, _ = s.MemTotal.Get()
	m.FreeMemory, _ = freeMemory(ctx)
	m.DockerMemory, m.Docker = dockerMemory(ctx)
	_, err := exec.LookPath("mise")
	m.Mise = err == nil
	return m
}

// Reserve is the memory `capacity.reserve: auto` keeps for the rest of the
// machine, and the gate for the Docker VM: a sixth of total, between 1 and
// 2 GiB, and half of total at most, so that a small machine can still run
// something. Zero when total is unknown.
func Reserve(total uint64) uint64 {
	return min(max(total/6, MinReserve), maxReserve, total/2)
}

// UsableMemory is the memory `capacity.memory: auto` offers: the machine's RAM
// minus the reserve. Zero means it could not be worked out (unknown total, or a
// reserve as large as the whole machine): the caller must treat that as
// unknown, not as "unlimited".
func UsableMemory(total, reserve uint64) uint64 {
	if total <= reserve {
		return 0
	}
	return total - reserve
}

// Slots returns how many checks and jobs may run at once. A budget of zero
// means "no limit from that budget" (a memory of 0 set by hand is "no memory
// limit"); the result is always at least one. Memory that could not be worked
// out is not zero: see SlotsFor.
func Slots(cpus int, memory, dockerMemory uint64) (check, job int) {
	check = maxSlots
	if cpus > 0 {
		check = min(check, cpus)
	}
	if memory > 0 {
		check = min(check, int(memory/memPerCheck))
	}
	if dockerMemory > 0 {
		check = min(check, int(dockerMemory/DockerMemPerCheck))
	}
	check = max(check, 1)
	return check, JobSlots(check)
}

// SlotsFor is Slots for a budget that may be unknown: when memoryUnknown is
// set (`auto` memory that could not be worked out) it gives one check slot and
// one job slot, whatever the other budgets say. Unknown is not "unlimited".
func SlotsFor(cpus int, memory, dockerMemory uint64, memoryUnknown bool) (check, job int) {
	if memoryUnknown {
		return 1, 1
	}
	return Slots(cpus, memory, dockerMemory)
}

func dockerMemory(ctx context.Context) (uint64, bool) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "docker", "info", "--format", "{{.MemTotal}}").Output()
	if err != nil {
		return 0, false
	}
	n, err := strconv.ParseUint(strings.TrimSpace(string(out)), 10, 64)
	if err != nil {
		return 0, true
	}
	return n, true
}

// JobSlots is how many pull request runs may be in progress for a given
// number of check slots: half of them, at least one.
func JobSlots(checkSlots int) int { return max(checkSlots/2, 1) }
