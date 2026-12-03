package main

import (
	"testing"

	"github.com/nesolva/localci/internal/capacity"
)

// What a worker takes at once follows the machine's memory less the reserve, not what happened to be free when it
// started, so a worker started while the machine was busy is not small for ever.
func TestWorkerCapacityIgnoresWhatIsFreeAtStart(t *testing.T) {
	const gib = uint64(1) << 30
	free := capacity.Machine{CPUs: 16, TotalMemory: 16 * gib, FreeMemory: 14 * gib}
	busy := free
	busy.FreeMemory = gib / 2
	reserve := capacity.Reserve(free.TotalMemory)
	a, b := workerCapacity(0, free, reserve), workerCapacity(0, busy, reserve)
	if a != b || a < 2 {
		t.Fatalf("a free start gives %d slots and a busy start %d; want the same, more than one", a, b)
	}
}

func TestWorkerCapacityUnknownMemoryGivesOne(t *testing.T) {
	m := capacity.Machine{CPUs: 16, FreeMemory: 8 << 30} // total not readable
	if got := workerCapacity(0, m, 0); got != 1 {
		t.Fatalf("unknown memory gives %d slots, want 1", got)
	}
}

func TestWorkerCapacityFlagWins(t *testing.T) {
	if got := workerCapacity(5, capacity.Machine{CPUs: 2}, 0); got != 5 {
		t.Fatalf("--capacity 5 gives %d", got)
	}
}
