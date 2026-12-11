package config

import (
	"strings"
	"testing"

	"github.com/nesolva/localci/internal/capacity"
)

func TestCapacityKeysDefaults(t *testing.T) {
	e := load(t, Options{Path: writeFile(t, "")})
	c := e.Capacity
	if c.MaxLoad != 1.5 || c.Gate != "warn" || e.Sources["capacity.max_load"] != SourceDefault || e.Sources["capacity.gate"] != SourceDefault {
		t.Errorf("max_load=%v gate=%q (%s, %s)", c.MaxLoad, c.Gate, e.Sources["capacity.max_load"], e.Sources["capacity.gate"])
	}
	// 16 GiB: a sixth is 2.67 GiB, capped at 2 GiB; memory is what is left, whatever is free right now.
	if want := capacity.Reserve(16 * gib); c.Reserve != want || c.Memory != 16*gib-want {
		t.Errorf("reserve=%d memory=%d", c.Reserve, c.Memory)
	}
	if e.Sources["capacity.reserve"] != SourceAuto || e.Sources["capacity.memory"] != SourceAuto {
		t.Errorf("sources: %s %s", e.Sources["capacity.reserve"], e.Sources["capacity.memory"])
	}
}

func TestAutoMemoryDoesNotFollowFreeMemory(t *testing.T) {
	a := load(t, Options{Path: writeFile(t, ""), Machine: capacity.Machine{CPUs: 8, TotalMemory: 16 * gib, FreeMemory: 1 * gib}})
	b := load(t, Options{Path: writeFile(t, ""), Machine: capacity.Machine{CPUs: 8, TotalMemory: 16 * gib, FreeMemory: 12 * gib}})
	if a.Capacity.Memory != b.Capacity.Memory || a.Capacity.CheckSlots != b.Capacity.CheckSlots {
		t.Errorf("memory %d vs %d, slots %d vs %d", a.Capacity.Memory, b.Capacity.Memory, a.Capacity.CheckSlots, b.Capacity.CheckSlots)
	}
}

func TestReserveByHandMovesAutoMemory(t *testing.T) {
	e := load(t, Options{Path: writeFile(t, "capacity:\n  reserve: 6GiB\n")})
	if e.Capacity.Reserve != 6*gib || e.Capacity.Memory != 10*gib || e.Sources["capacity.reserve"] != SourceFile {
		t.Errorf("reserve=%d memory=%d", e.Capacity.Reserve, e.Capacity.Memory)
	}
	// A reserve as big as the machine leaves memory unknown, not unlimited.
	e = load(t, Options{Path: writeFile(t, "capacity:\n  reserve: 16GiB\n")})
	if e.Capacity.Memory != 0 || !e.Capacity.MemoryUnknown || e.Capacity.CheckSlots != 1 {
		t.Errorf("memory=%d unknown=%v slots=%d", e.Capacity.Memory, e.Capacity.MemoryUnknown, e.Capacity.CheckSlots)
	}
}

func TestCapacityKeysFromFileEnvAndFlag(t *testing.T) {
	e := load(t, Options{
		Path: writeFile(t, "capacity:\n  max_load: 2\n  gate: warn\n"),
		Env: func(k string) string {
			if k == "LOCALCI_CAPACITY_GATE" {
				return "off"
			}
			return ""
		},
		Flags: map[string]string{"capacity.max_load": "0.75"},
	})
	if e.Capacity.Gate != "off" || e.Sources["capacity.gate"] != SourceEnv || e.Capacity.MaxLoad != 0.75 || e.Sources["capacity.max_load"] != SourceFlag {
		t.Errorf("gate=%q (%s) max_load=%v (%s)", e.Capacity.Gate, e.Sources["capacity.gate"], e.Capacity.MaxLoad, e.Sources["capacity.max_load"])
	}
	// YAML 1.1 reads a bare on/off as a boolean; here they are words.
	for _, v := range []string{"on", "off", "warn"} {
		if e := load(t, Options{Path: writeFile(t, "capacity:\n  gate: "+v+"\n")}); e.Capacity.Gate != v {
			t.Errorf("gate: %s loaded as %q", v, e.Capacity.Gate)
		}
	}
}

func TestCapacityKeysRejectBadValues(t *testing.T) {
	cases := []struct{ file, want string }{
		{"capacity:\n  gate: maybe\n", `: capacity.gate: "maybe" is not one of: on, warn, off`},
		{"capacity:\n  max_load: lots\n", `: capacity.max_load: "lots" is not a number (example: 1.5)`},
		{"capacity:\n  max_load: 0\n", ": capacity.max_load: 0 is out of range (0.1 to 10)"},
		{"capacity:\n  max_load: 11\n", ": capacity.max_load: 11 is out of range (0.1 to 10)"},
		{"capacity:\n  max_load: .nan\n", `: capacity.max_load: ".nan" is not a number (example: 1.5)`},
		{"capacity:\n  reserve: lots\n", `: capacity.reserve: "lots" is not a size (examples: 512MiB, 8GiB)`},
	}
	for _, c := range cases {
		_, err := Load(Options{Path: writeFile(t, c.file), Machine: testMachine, Env: func(string) string { return "" }})
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q: got %v, want it to contain %q", c.file, err, c.want)
		}
	}
	_, err := Load(Options{Path: writeFile(t, ""), Machine: testMachine,
		Env:   func(string) string { return "" },
		Flags: map[string]string{"capacity.gate": "nope", "capacity.max_load": "-1"}})
	if err == nil || !strings.Contains(err.Error(), `flag --capacity-gate: "nope" is not one of: on, warn, off`) ||
		!strings.Contains(err.Error(), "flag --capacity-max-load: -1 is out of range (0.1 to 10)") {
		t.Errorf("flags: %v", err)
	}
}

// A file written before reserve, max_load and gate existed loads as it did, and
// the new keys take their defaults.
func TestOldFileLoadsUnchanged(t *testing.T) {
	old := `version: 1
repos:
  - name: acme/api
watch:
  poll: 30s
capacity:
  cpus: 4
  memory: 8GiB
  docker_memory: 6GiB
  check_slots: 3
  job_slots: 2
`
	e := load(t, Options{Path: writeFile(t, old)})
	c := e.Capacity
	if c.CPUs != 4 || c.Memory != 8*gib || c.DockerMemory != 6*gib || c.CheckSlots != 3 || c.JobSlots != 2 {
		t.Errorf("old values changed: %+v", c)
	}
	for _, k := range []string{"capacity.cpus", "capacity.memory", "capacity.docker_memory", "capacity.check_slots", "capacity.job_slots"} {
		if e.Sources[k] != SourceFile {
			t.Errorf("%s source = %s, want file", k, e.Sources[k])
		}
	}
	if c.Gate != "warn" || c.MaxLoad != 1.5 || e.Sources["capacity.gate"] != SourceDefault {
		t.Errorf("new keys: gate=%q max_load=%v", c.Gate, c.MaxLoad)
	}
	// `memory: 0` in an old file still means no memory limit.
	e = load(t, Options{Path: writeFile(t, "capacity:\n  cpus: 4\n  memory: 0\n")})
	if e.Capacity.Memory != 0 || e.Capacity.MemoryUnknown || e.Capacity.CheckSlots != 4 {
		t.Errorf("old memory: 0: memory=%d unknown=%v slots=%d", e.Capacity.Memory, e.Capacity.MemoryUnknown, e.Capacity.CheckSlots)
	}
}

func TestUnknownMemoryIsNotUnlimited(t *testing.T) {
	m := capacity.Machine{CPUs: 16, FreeMemory: 32 * gib, DockerMemory: 32 * gib} // free memory is no stand-in for the total
	e := load(t, Options{Path: writeFile(t, ""), Machine: m})
	if e.Capacity.Memory != 0 || !e.Capacity.MemoryUnknown || e.Capacity.Reserve != 0 || e.Capacity.CheckSlots != 1 || e.Capacity.JobSlots != 1 {
		t.Errorf("memory=%d reserve=%d slots=%d/%d", e.Capacity.Memory, e.Capacity.Reserve, e.Capacity.CheckSlots, e.Capacity.JobSlots)
	}
	for _, l := range e.Lines() {
		if l.Key == "capacity.memory" && l.Value != "unknown" {
			t.Errorf("capacity.memory shown as %q", l.Value)
		}
	}
	// A hand-set memory is used as given, even when the machine's memory is unknown.
	e = load(t, Options{Path: writeFile(t, "capacity:\n  memory: 12GiB\n"), Machine: m})
	if e.Capacity.Memory != 12*gib || e.Capacity.MemoryUnknown || e.Capacity.CheckSlots != 8 {
		t.Errorf("hand-set: memory=%d slots=%d", e.Capacity.Memory, e.Capacity.CheckSlots)
	}
}

// A hand-set 0 (file, env var or flag) is "no memory limit", as it always was: it
// is not the unknown that `auto` leaves, and it prints as "none".
func TestHandSetZeroMemoryIsNoLimitNotUnknown(t *testing.T) {
	for name, o := range map[string]Options{
		"file": {Path: writeFile(t, "capacity:\n  memory: 0\n")},
		"env": {Path: writeFile(t, ""), Env: func(k string) string {
			if k == "LOCALCI_CAPACITY_MEMORY" {
				return "0"
			}
			return ""
		}},
		"flag": {Path: writeFile(t, ""), Flags: map[string]string{"capacity.memory": "0"}},
	} {
		t.Run(name, func(t *testing.T) {
			o.Machine = capacity.Machine{CPUs: 8, TotalMemory: 16 * gib} // the total is known; the user's 0 still wins
			e := load(t, o)
			if e.Capacity.Memory != 0 || e.Capacity.MemoryUnknown || e.Capacity.CheckSlots != 8 {
				t.Errorf("memory=%d unknown=%v slots=%d, want 0, false, 8", e.Capacity.Memory, e.Capacity.MemoryUnknown, e.Capacity.CheckSlots)
			}
			for _, l := range e.Lines() {
				if l.Key == "capacity.memory" && l.Value != "none" {
					t.Errorf("capacity.memory shown as %q, want none", l.Value)
				}
			}
		})
	}
}
