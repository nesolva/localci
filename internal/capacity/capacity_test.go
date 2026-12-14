package capacity

import (
	"bufio"
	"strings"
	"testing"
)

func TestSlots(t *testing.T) {
	cases := []struct {
		name               string
		cpus               int
		mem, docker        uint64
		wantCheck, wantJob int
	}{
		{"cpu bound", 4, 64 * gib, 0, 4, 2},
		{"memory bound", 16, 6 * gib, 0, 4, 2},
		{"docker bound", 16, 64 * gib, 8 * gib, 4, 2},
		{"unknown docker and cpus do not limit, capped", 64, 128 * gib, 0, 32, 16},
		{"memory set to 0 by hand is no memory limit", 64, 0, 0, 32, 16},
		{"tiny machine still runs one", 1, gib / 2, gib / 2, 1, 1},
		{"no docker means no docker limit", 8, 32 * gib, 0, 8, 4},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			check, job := Slots(c.cpus, c.mem, c.docker)
			if check != c.wantCheck || job != c.wantJob {
				t.Errorf("Slots(%d, %d, %d) = %d, %d; want %d, %d", c.cpus, c.mem, c.docker, check, job, c.wantCheck, c.wantJob)
			}
		})
	}
}

func TestParseMeminfo(t *testing.T) {
	withAvail := "MemTotal:       16000000 kB\nMemFree:          500000 kB\nMemAvailable:    8000000 kB\n"
	if got := parseMeminfo(bufio.NewScanner(strings.NewReader(withAvail))); got != 8000000*1024 {
		t.Errorf("MemAvailable must win: %d", got)
	}
	noAvail := "MemTotal:       16000000 kB\nMemFree:          500000 kB\n"
	if got := parseMeminfo(bufio.NewScanner(strings.NewReader(noAvail))); got != 500000*1024 {
		t.Errorf("falls back to MemFree: %d", got)
	}
}

func TestParseVMStat(t *testing.T) {
	out := `Mach Virtual Memory Statistics: (page size of 16384 bytes)
Pages free:                               1000.
Pages active:                            50000.
Pages inactive:                           2000.
Pages speculative:                         500.
`
	if got, want := parseVMStat(out), uint64(3500*16384); got != want {
		t.Errorf("parseVMStat = %d, want %d (free + inactive + speculative, not active)", got, want)
	}
}

func TestReserveIsASixthBetweenOneAndTwoGiBAndHalfAtMost(t *testing.T) {
	cases := []struct {
		total, want uint64
	}{
		{8 * gib, 8 * gib / 6}, // 1.33 GiB
		{24 * gib, 2 * gib},    // a sixth would be 4 GiB, and then nothing fits on a busy 24 GiB Mac
		{4 * gib, gib},         // a sixth would be 0.67 GiB
		{128 * gib, 2 * gib},
		{2 * gib, gib},
		{16 * gib, 2 * gib},
		{64 * gib, 2 * gib},
		{gib, gib / 2}, // never more than half: a 1 GiB machine has to run something
		{3 * gib / 2, 3 * gib / 4},
		{0, 0}, // unknown total: nothing to reserve against
	}
	for _, c := range cases {
		if got := Reserve(c.total); got != c.want {
			t.Errorf("Reserve(%d) = %d, want %d", c.total, got, c.want)
		}
	}
}

func TestUsableMemoryIsTotalMinusReserve(t *testing.T) {
	if got := UsableMemory(16*gib, 4*gib); got != 12*gib {
		t.Errorf("16 GiB - 4 GiB = %d", got)
	}
	// A reserve as big as the machine leaves nothing known, which is not "unlimited".
	if got := UsableMemory(4*gib, 4*gib); got != 0 {
		t.Errorf("reserve = total: %d", got)
	}
	if got := UsableMemory(0, gib); got != 0 {
		t.Errorf("unknown total: %d", got)
	}
}

func TestUnknownMemoryIsOneSlotNotUnlimited(t *testing.T) {
	check, job := SlotsFor(64, 0, 0, true)
	if check != 1 || job != 1 {
		t.Errorf("SlotsFor with unknown memory = %d, %d; want 1, 1", check, job)
	}
	// Even a roomy Docker VM does not make up for memory nobody knows.
	if check, job = SlotsFor(64, 0, 64*gib, true); check != 1 || job != 1 {
		t.Errorf("SlotsFor with unknown memory and Docker = %d, %d; want 1, 1", check, job)
	}
	// A memory of 0 that is not unknown is the user's "no limit".
	if check, job = SlotsFor(64, 0, 0, false); check != 32 || job != 16 {
		t.Errorf("SlotsFor with memory 0 set by hand = %d, %d; want 32, 16", check, job)
	}
}
