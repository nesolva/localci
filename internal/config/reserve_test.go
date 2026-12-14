package config

import (
	"strings"
	"testing"

	"github.com/nesolva/localci/internal/capacity"
)

var box24 = capacity.Machine{CPUs: 8, TotalMemory: 24 * gib}

// With the gate on, a reserve that leaves nothing of the machine would stop every run without a word: it is an error
// that says where it was set.
func TestReserveTooLargeIsAnErrorWithTheGateOn(t *testing.T) {
	msg := " is not less than the machine's memory (24 GiB)"
	file := writeFile(t, "capacity:\n  gate: on\n  reserve: 64GiB\n")
	equal := writeFile(t, "capacity:\n  reserve: 24GiB\n")
	empty := writeFile(t, "")
	gateOn := map[string]string{"capacity.gate": "on"}
	for name, c := range map[string]struct {
		o    Options
		want string
	}{
		"file":                    {Options{Path: file}, file + ":3: capacity.reserve: 64 GiB" + msg},
		"equal, gate from a flag": {Options{Path: equal, Flags: gateOn}, equal + ":2: capacity.reserve: 24 GiB" + msg},
		"env": {Options{Path: empty, Flags: gateOn, Env: func(k string) string {
			if k == "LOCALCI_CAPACITY_RESERVE" {
				return "30GiB"
			}
			return ""
		}}, "env LOCALCI_CAPACITY_RESERVE: capacity.reserve: 30 GiB" + msg},
	} {
		t.Run(name, func(t *testing.T) {
			c.o.Machine = box24
			if c.o.Env == nil {
				c.o.Env = func(string) string { return "" }
			}
			if _, err := Load(c.o); err == nil || !strings.HasPrefix(err.Error(), c.want) {
				t.Errorf("got %v, want %q", err, c.want)
			}
		})
	}
}

// Without the gate the same file loads as it always did, and the problem is there to be said.
func TestReserveTooLargeIsOnlySaidWithoutTheGate(t *testing.T) {
	for _, gate := range []string{"warn", "off"} {
		e := load(t, Options{Path: writeFile(t, "capacity:\n  reserve: 64GiB\n  gate: "+gate+"\n"), Machine: box24})
		if e.Capacity.Reserve != 64*gib || e.Capacity.Memory != 0 || !e.Capacity.MemoryUnknown {
			t.Errorf("%s: reserve=%d memory=%d unknown=%v", gate, e.Capacity.Reserve, e.Capacity.Memory, e.Capacity.MemoryUnknown)
		}
		if e.ReserveTooLarge == nil || !strings.Contains(e.ReserveTooLarge.Error(), "capacity.reserve: 64 GiB is not less than") {
			t.Errorf("%s: not said: %v", gate, e.ReserveTooLarge)
		}
	}
}

func TestReserveTooLargeIsNotClaimed(t *testing.T) {
	for name, o := range map[string]Options{
		"fits":           {Path: writeFile(t, "capacity:\n  gate: on\n  reserve: 23GiB\n"), Machine: box24},
		"unknown memory": {Path: writeFile(t, "capacity:\n  gate: on\n  reserve: 64GiB\n"), Machine: capacity.Machine{CPUs: 8}},
		"auto":           {Path: writeFile(t, "capacity:\n  gate: on\n"), Machine: capacity.Machine{CPUs: 1, TotalMemory: gib}},
	} {
		if e := load(t, o); e.ReserveTooLarge != nil {
			t.Errorf("%s: %v", name, e.ReserveTooLarge)
		}
	}
}

// The auto reserve of a small machine is half of it. With the gate on, auto memory is the other half; without it,
// auto memory is the only limit on what runs, so it stays what it was when the reserve was never under 1 GiB.
func TestReserveTooLargeForSmallMachinesUnderAuto(t *testing.T) {
	cases := []struct {
		gate                   string
		total, reserve, memory uint64
	}{
		{"on", gib, gib / 2, gib / 2},
		{"on", 3 * gib / 2, 3 * gib / 4, 3 * gib / 4},
		{"warn", gib, gib / 2, 0},
		{"off", 3 * gib / 2, 3 * gib / 4, gib / 2},
		{"warn", 16 * gib, 2 * gib, 14 * gib},
	}
	for _, c := range cases {
		e := load(t, Options{Path: writeFile(t, "capacity:\n  gate: "+c.gate+"\n"), Machine: capacity.Machine{CPUs: 4, TotalMemory: c.total}})
		if e.Capacity.Reserve != c.reserve || e.Capacity.Memory != c.memory || e.Capacity.MemoryUnknown != (c.memory == 0) {
			t.Errorf("%s %d: reserve=%d memory=%d unknown=%v, want %d and %d", c.gate, c.total,
				e.Capacity.Reserve, e.Capacity.Memory, e.Capacity.MemoryUnknown, c.reserve, c.memory)
		}
	}
}
