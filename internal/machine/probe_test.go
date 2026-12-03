package machine

import (
	"context"
	"encoding/hex"
	"errors"
	"io/fs"
	"maps"
	"os"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

// darwinFixture is the raw bytes of the sysctls on a Mac with 16 KiB pages and 24 GiB of memory, one "name hex" per
// line. At that moment it had about 4.8 GiB of inactive pages, more than it could actually hand out.
func darwinFixture(t *testing.T) map[string][]byte {
	t.Helper()
	text, err := os.ReadFile("testdata/darwin-16k.sysctl")
	if err != nil {
		t.Fatal(err)
	}
	values := map[string][]byte{}
	for line := range strings.Lines(string(text)) {
		name, encoded, _ := strings.Cut(strings.TrimSpace(line), " ")
		if values[name], err = hex.DecodeString(encoded); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	return values
}

func sysctlFrom(values map[string][]byte) func(string) ([]byte, error) {
	return func(name string) ([]byte, error) {
		if b, ok := values[name]; ok {
			return b, nil
		}
		return nil, syscall.ENOENT
	}
}

// linuxFixture is /proc on a Linux without pressure stall information.
func linuxFixture(t *testing.T) map[string]string {
	t.Helper()
	files := map[string]string{}
	for path, name := range map[string]string{procLoadavg: "testdata/linux-loadavg", procMeminfo: "testdata/linux-meminfo"} {
		text, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		files[path] = string(text)
	}
	return files
}

func procFrom(files map[string]string) func(string) ([]byte, error) {
	return func(path string) ([]byte, error) {
		if text, ok := files[path]; ok {
			return []byte(text), nil
		}
		return nil, &fs.PathError{Op: "open", Path: path, Err: syscall.ENOENT}
	}
}

func TestAvailableOnDarwinLeavesOutInactiveMemory(t *testing.T) {
	got, err := parseSysctl(sysctlFrom(darwinFixture(t)))
	if err != nil {
		t.Fatal(err)
	}
	const page = 16384
	want := Sample{
		Load1:    Known(7980.0 / 2048),
		MemTotal: Known(uint64(24 << 30)),
		// 4899 free + 190903 file-backed + 7697 purgeable pages: 3.1 GiB, whatever is inactive.
		MemAvailable: Known(uint64((4899 + 190903 + 7697) * page)),
		SwapOutBytes: Known(uint64(18144993 * page)),
		Pressure:     Pressure{Level: Known(PressureWarning)},
	}
	if got != want {
		t.Errorf("sample = %+v\nwant     %+v", got, want)
	}
}

func TestAvailableOnLinuxIsMemAvailable(t *testing.T) {
	got, err := parseProc(procFrom(linuxFixture(t)))
	if err != nil {
		t.Fatal(err)
	}
	// Neither MemFree (far less) nor anything with the inactive pages added (far more). No pressure file: no figure
	// and no error.
	want := Sample{
		Load1:        Known(3.52),
		MemTotal:     Known(uint64(16384000 * 1024)),
		MemAvailable: Known(uint64(2150400 * 1024)),
	}
	if got != want {
		t.Errorf("sample = %+v\nwant     %+v", got, want)
	}
}

// present names the host figures a sample has.
func present(s Sample) string {
	var names []string
	add := func(name string, ok bool) {
		if ok {
			names = append(names, name)
		}
	}
	_, load := s.Load1.Get()
	_, total := s.MemTotal.Get()
	_, available := s.MemAvailable.Get()
	_, swap := s.SwapOutBytes.Get()
	_, level := s.Pressure.Level.Get()
	_, stall := s.Pressure.Stall.Get()
	add("load", load)
	add("total", total)
	add("available", available)
	add("swap", swap)
	add("level", level)
	add("stall", stall)
	return strings.Join(names, " ")
}

func TestDegradeOnDarwin(t *testing.T) {
	const all = "load total available swap level"
	zeros := func(n int) []byte { return make([]byte, n) }
	cases := []struct {
		source string
		bytes  []byte // nil: the sysctl fails
		left   string
	}{
		{"vm.loadavg", nil, "total available swap level"},
		{"vm.loadavg", zeros(24), "total available swap level"}, // no scale: would divide to a number
		{"vm.loadavg", zeros(12), "total available swap level"},
		{"hw.memsize", nil, "load available swap level"},
		{"hw.memsize", zeros(8), "load available swap level"},
		{"vm.pagesize", nil, "load total level"},
		{"vm.pagesize", zeros(4), "load total level"},
		// One count short, the sum would be a wrong number, not a smaller truth.
		{"vm.page_free_count", nil, "load total swap level"},
		{"vm.page_pageable_external_count", []byte{}, "load total swap level"},
		{"vm.page_purgeable_count", zeros(2), "load total swap level"},
		{"vm.compressor.swapper.swapouts_total", nil, "load total available level"},
		{"kern.memorystatus_vm_pressure_level", nil, "load total available swap"},
		{"kern.memorystatus_vm_pressure_level", zeros(4), "load total available swap"},
	}
	if got, _ := parseSysctl(sysctlFrom(darwinFixture(t))); present(got) != all {
		t.Fatalf("with every source: %q", present(got))
	}
	for _, c := range cases {
		values := maps.Clone(darwinFixture(t))
		if c.bytes == nil {
			delete(values, c.source)
		} else {
			values[c.source] = c.bytes
		}
		got, err := parseSysctl(sysctlFrom(values))
		if err == nil || !strings.Contains(err.Error(), c.source) {
			t.Errorf("%s = %v: error %v does not name it", c.source, c.bytes, err)
		}
		if present(got) != c.left {
			t.Errorf("%s = %v: has %q, want %q", c.source, c.bytes, present(got), c.left)
		}
	}
}

func TestDegradeOnLinux(t *testing.T) {
	meminfo := linuxFixture(t)[procMeminfo]
	without := func(line string) string { return strings.Replace(meminfo, line, "Other:", 1) }
	const psi = "some avg10=12.50 avg60=3.00 avg300=1.00 total=123\nfull avg10=4.00 avg60=1.00 avg300=0.00 total=45\n"
	const missing = "\x00missing"
	cases := []struct {
		name, path, text, left string
	}{
		{"no loadavg", procLoadavg, missing, "total available stall"},
		{"empty loadavg", procLoadavg, "", "total available stall"},
		{"cut loadavg", procLoadavg, "0", "total available stall"},
		{"loadavg not a number", procLoadavg, "NaN NaN NaN 1/2 3", "total available stall"},
		{"no meminfo", procMeminfo, missing, "load stall"},
		{"no MemTotal", procMeminfo, without("MemTotal:"), "load available stall"},
		{"no MemAvailable", procMeminfo, without("MemAvailable:"), "load total stall"},
		{"MemAvailable without a unit", procMeminfo, strings.Replace(meminfo, "2150400 kB", "2150400", 1), "load total stall"},
		{"empty pressure", procPressure, "", "load total available"},
		{"pressure without some", procPressure, "full avg10=0.00\n", "load total available"},
	}
	whole := linuxFixture(t)
	whole[procPressure] = psi
	got, err := parseProc(procFrom(whole))
	if stall, _ := got.Pressure.Stall.Get(); err != nil || stall != 12.5 || present(got) != "load total available stall" {
		t.Fatalf("with every source: %+v, %v", got, err)
	}
	for _, c := range cases {
		files := maps.Clone(whole)
		if c.text == missing {
			delete(files, c.path)
		} else {
			files[c.path] = c.text
		}
		got, err := parseProc(procFrom(files))
		if err == nil || !strings.Contains(err.Error(), c.path) {
			t.Errorf("%s: error %v does not name %s", c.name, err, c.path)
		}
		if present(got) != c.left {
			t.Errorf("%s: has %q, want %q", c.name, present(got), c.left)
		}
	}
}

// A pressure file that is not there, or says it is not supported, is not a failure; one that cannot be read is.
func TestDegradeOfLinuxPressureThatCannotBeRead(t *testing.T) {
	for _, c := range []struct {
		errno  syscall.Errno
		failed bool
	}{{syscall.ENOENT, false}, {syscall.EOPNOTSUPP, false}, {syscall.EACCES, true}, {syscall.EIO, true}} {
		read := procFrom(linuxFixture(t))
		got, err := parseProc(func(path string) ([]byte, error) {
			if path == procPressure {
				return nil, &fs.PathError{Op: "read", Path: path, Err: c.errno}
			}
			return read(path)
		})
		if (err != nil) != c.failed || present(got) != "load total available" {
			t.Errorf("%v: has %q, error %v", c.errno, present(got), err)
		}
	}
}

// ReadNoChild runs the real probe with nothing on PATH: reading the host must not need another program.
func TestReadNoChild(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("no host sources on " + runtime.GOOS)
	}
	t.Setenv("PATH", "")
	before := time.Now()
	got, err := New(SystemClock).Read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := "load total available swap level"
	if runtime.GOOS == "linux" {
		want = "load total available"
		if _, ok := got.Pressure.Stall.Get(); ok {
			want += " stall"
		}
	}
	if present(got) != want {
		t.Errorf("has %q, want %q", present(got), want)
	}
	total, _ := got.MemTotal.Get()
	if available, _ := got.MemAvailable.Get(); available == 0 || available > total {
		t.Errorf("available = %d of %d", available, total)
	}
	if got.At.Before(before) || got.Docker != DockerUnknown {
		t.Errorf("at %v, Docker %v without being asked for it", got.At, got.Docker)
	}
}

func TestFakeAccumulatesSwapAndFailsOnDemand(t *testing.T) {
	clock := NewFakeClock(time.Unix(1000, 0))
	fake := NewFake(clock, Sample{SwapOutBytes: Known(uint64(500)), Docker: DockerOK, DockerUsed: Known(uint64(7))})
	swapped := func() uint64 {
		t.Helper()
		s, err := fake.Read(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if s.Docker != DockerUnknown || s.DockerUsed != (Value[uint64]{}) {
			t.Fatalf("Docker reported without being asked: %+v", s)
		}
		n, _ := s.SwapOutBytes.Get()
		return n
	}
	fake.SetSwapRate(100)
	clock.Advance(3 * time.Second)
	fake.SetSwapRate(10) // the new rate counts only from now
	clock.Advance(2 * time.Second)
	if n := swapped(); n != 820 {
		t.Errorf("swapped = %d, want 500 + 3 s at 100 + 2 s at 10", n)
	}
	if n := swapped(); n != 820 {
		t.Errorf("swapped = %d after a second read at the same time", n)
	}

	broken := errors.New("broken")
	fake.Fail(broken)
	s, err := fake.Read(WithDocker(context.Background()))
	if !errors.Is(err, broken) || s.Docker != DockerOK || s.DockerUsed != Known(uint64(7)) {
		t.Errorf("failing read = %+v, %v", s, err)
	}
}

// The scheduler's tests rely on this order: wait until the code under test is waiting, then advance.
func TestFakeClockWakesAWaiterOnlyWhenDue(t *testing.T) {
	clock := NewFakeClock(time.Unix(0, 0))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	woke := make(chan time.Time)
	go func() { woke <- <-clock.After(time.Minute) }()
	if err := clock.AwaitTimers(ctx, 1); err != nil {
		t.Fatal(err)
	}
	clock.Advance(59 * time.Second)
	select {
	case <-woke:
		t.Fatal("woke early")
	default:
	}
	if err := clock.AwaitTimers(ctx, 1); err != nil {
		t.Fatalf("the timer is no longer pending: %v", err)
	}
	clock.Advance(time.Second)
	select {
	case at := <-woke:
		if at != time.Unix(60, 0) {
			t.Errorf("woke at %v", at)
		}
	case <-ctx.Done():
		t.Fatal("did not wake")
	}
}
