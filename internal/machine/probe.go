// Package machine reads how loaded the host is now: CPU load, memory, swapping, memory pressure and what the Docker
// daemon's containers use. It reads in-process (no child processes) and only when called; nothing runs in between.
// Tests replace it with Fake and FakeClock.
package machine

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"strconv"
	"strings"
	"time"
)

// Probe reads the machine's live load. Implementations are safe for concurrent use.
type Probe interface {
	// Read measures the machine. A source that fails leaves its fields missing and is named in the error; the other
	// fields of the returned Sample are still valid. A source the platform does not have leaves its fields missing
	// without an error. Docker is read only when ctx comes from WithDocker.
	Read(ctx context.Context) (Sample, error)
}

// Clock tells the time and wakes waiters, so a test can drive both.
type Clock interface {
	Now() time.Time
	// After returns a channel that receives once d has passed.
	After(d time.Duration) <-chan time.Time
}

// SystemClock is the real time.
var SystemClock Clock = systemClock{}

type systemClock struct{}

func (systemClock) Now() time.Time                         { return time.Now() }
func (systemClock) After(d time.Duration) <-chan time.Time { return time.After(d) }

func (systemClock) NewTimer(d time.Duration) (<-chan time.Time, func()) {
	t := time.NewTimer(d)
	return t.C, func() { t.Stop() }
}

// NewTimer is After with a way to give the timer up: stop releases it before it comes due. A clock that cannot stop
// its timers gets After and a stop that does nothing.
func NewTimer(c Clock, d time.Duration) (<-chan time.Time, func()) {
	if t, ok := c.(interface {
		NewTimer(d time.Duration) (<-chan time.Time, func())
	}); ok {
		return t.NewTimer(d)
	}
	return c.After(d), func() {}
}

// Value is a measurement that may be missing. The zero Value is missing, and the number can only be had together with
// whether it is there, so a missing one is never mistaken for a measured zero.
type Value[T any] struct {
	v  T
	ok bool
}

// Known is a measured value.
func Known[T any](v T) Value[T] { return Value[T]{v: v, ok: true} }

// Get returns the measurement and whether there is one. Without one the number means nothing.
func (v Value[T]) Get() (T, bool) { return v.v, v.ok }

// String prints the measurement, or "unknown".
func (v Value[T]) String() string {
	if !v.ok {
		return "unknown"
	}
	return fmt.Sprint(v.v)
}

// Sample is the machine at one moment. The zero Sample knows nothing. Memory is in bytes.
type Sample struct {
	At       time.Time
	Load1    Value[float64] // one-minute load average
	MemTotal Value[uint64]
	// MemAvailable is what new work can take without pushing other processes' memory out.
	MemAvailable Value[uint64]
	// SwapOutBytes counts everything swapped out since boot; the difference between two samples gives the rate.
	SwapOutBytes Value[uint64]
	Pressure     Pressure

	// Docker says whether the two figures after it can be read: only DockerOK has them.
	Docker      DockerState
	DockerTotal Value[uint64] // memory the Docker daemon can use
	DockerUsed  Value[uint64] // memory its running containers use now, without reclaimable file cache
	// DockerLocalci is the part of DockerUsed that belongs to containers carrying localci's label.
	DockerLocalci Value[uint64]
}

// Pressure is the kernel's own view of how short of memory it is. Each platform has one of the two.
type Pressure struct {
	Level Value[PressureLevel] // macOS
	// Stall is Linux's pressure stall figure "some avg10": the percentage of the last ten seconds in which at least
	// one task waited for memory.
	Stall Value[float64]
}

// PressureLevel is the macOS memory pressure level, with the kernel's numbers.
type PressureLevel int

const (
	PressureNormal   PressureLevel = 1
	PressureWarning  PressureLevel = 2
	PressureCritical PressureLevel = 4
)

// DockerState is what a sample knows about Docker.
type DockerState int

const (
	// DockerUnknown: Docker was not asked, or it did not answer properly.
	DockerUnknown DockerState = iota
	// DockerAbsent: there is no daemon socket on this machine.
	DockerAbsent
	// DockerOK: the daemon answered and both Docker figures are known.
	DockerOK
)

func (s DockerState) String() string {
	switch s {
	case DockerAbsent:
		return "absent"
	case DockerOK:
		return "ok"
	}
	return "unknown"
}

type withDockerKey struct{}

// WithDocker asks a Read to include Docker, which costs requests to the daemon (up to half a second when it hangs).
// Without it a Probe does not contact Docker and the sample's Docker state is DockerUnknown. Use it only for work
// that costs Docker memory.
func WithDocker(ctx context.Context) context.Context {
	return context.WithValue(ctx, withDockerKey{}, true)
}

func wantsDocker(ctx context.Context) bool {
	want, _ := ctx.Value(withDockerKey{}).(bool)
	return want
}

// Host is the Probe of the machine this process runs on.
type Host struct {
	clock  Clock
	docker *dockerProbe
}

// New returns the probe of this machine. The clock stamps samples and ages the cached Docker figures.
func New(clock Clock) *Host { return &Host{clock: clock, docker: newDockerProbe(clock)} }

// Read implements Probe. Docker's figures may be up to two seconds older than the rest of the sample.
func (h *Host) Read(ctx context.Context) (Sample, error) {
	if err := ctx.Err(); err != nil {
		return Sample{}, err
	}
	s, hostErr := readHost()
	s.At = h.clock.Now()
	if !wantsDocker(ctx) {
		return s, hostErr
	}
	d := h.docker.read(ctx)
	s.Docker, s.DockerTotal, s.DockerUsed, s.DockerLocalci = d.state, d.total, d.used, d.ours
	return s, errors.Join(hostErr, d.err)
}

// The parsers live here, away from the files that do the reading, so that they are tested on every platform.

// parseSysctl builds a sample from macOS sysctl values; get returns the raw bytes of one by name.
func parseSysctl(get func(name string) ([]byte, error)) (Sample, error) {
	var s Sample
	var errs []error
	// integer reads one sysctl, which the kernel gives as 4 or 8 little-endian bytes.
	integer := func(name string) Value[uint64] {
		b, err := get(name)
		switch {
		case err != nil:
		case len(b) == 4:
			return Known(uint64(binary.LittleEndian.Uint32(b)))
		case len(b) == 8:
			return Known(binary.LittleEndian.Uint64(b))
		default:
			err = fmt.Errorf("%d bytes, want 4 or 8", len(b))
		}
		errs = append(errs, fmt.Errorf("sysctl %s: %w", name, err))
		return Value[uint64]{}
	}
	// positive is integer for a figure that cannot be zero on a running machine.
	positive := func(name string) Value[uint64] {
		v := integer(name)
		if n, ok := v.Get(); ok && n == 0 {
			errs = append(errs, fmt.Errorf("sysctl %s: is zero", name))
			return Value[uint64]{}
		}
		return v
	}

	if load, err := loadFromSysctl(get); err != nil {
		errs = append(errs, fmt.Errorf("sysctl vm.loadavg: %w", err))
	} else {
		s.Load1 = Known(load)
	}
	s.MemTotal = positive("hw.memsize")
	pageSize, pageSizeOK := positive("vm.pagesize").Get()

	// Free pages, file-backed pages and purgeable ones can be handed out at once. Inactive anonymous pages cannot:
	// they belong to a process and would have to be compressed or swapped out first.
	var pages uint64
	counted := true
	for _, name := range []string{"vm.page_free_count", "vm.page_pageable_external_count", "vm.page_purgeable_count"} {
		n, ok := integer(name).Get()
		pages += n
		counted = counted && ok
	}
	if counted && pageSizeOK {
		s.MemAvailable = Known(pages * pageSize)
	}
	if n, ok := integer("vm.compressor.swapper.swapouts_total").Get(); ok && pageSizeOK {
		s.SwapOutBytes = Known(n * pageSize)
	}

	if n, ok := integer("kern.memorystatus_vm_pressure_level").Get(); ok {
		switch level := PressureLevel(n); level {
		case PressureNormal, PressureWarning, PressureCritical:
			s.Pressure.Level = Known(level)
		default:
			errs = append(errs, fmt.Errorf("sysctl kern.memorystatus_vm_pressure_level: unknown level %d", n))
		}
	}
	return s, errors.Join(errs...)
}

// loadFromSysctl decodes struct loadavg: three 32-bit fixed-point averages, 4 bytes of padding, and the 64-bit scale
// they are multiplied by.
func loadFromSysctl(get func(name string) ([]byte, error)) (float64, error) {
	b, err := get("vm.loadavg")
	if err != nil {
		return 0, err
	}
	if len(b) != 24 {
		return 0, fmt.Errorf("%d bytes, want 24", len(b))
	}
	scale := binary.LittleEndian.Uint64(b[16:])
	if scale == 0 {
		return 0, errors.New("scale is zero")
	}
	return float64(binary.LittleEndian.Uint32(b)) / float64(scale), nil
}

const (
	procLoadavg  = "/proc/loadavg"
	procMeminfo  = "/proc/meminfo"
	procPressure = "/proc/pressure/memory"
)

// parseProc builds a sample from Linux's /proc; readFile returns one file's contents. SwapOutBytes stays missing:
// none of these files counts it.
func parseProc(readFile func(path string) ([]byte, error)) (Sample, error) {
	var s Sample
	var errs []error
	fail := func(path string, err error) { errs = append(errs, fmt.Errorf("%s: %w", path, err)) }

	if b, err := readFile(procLoadavg); err != nil {
		fail(procLoadavg, err)
	} else if load, err := parseLoadavg(string(b)); err != nil {
		fail(procLoadavg, err)
	} else {
		s.Load1 = Known(load)
	}

	if b, err := readFile(procMeminfo); err != nil {
		fail(procMeminfo, err)
	} else {
		if total, err := meminfoBytes(string(b), "MemTotal"); err != nil {
			fail(procMeminfo, err)
		} else if total == 0 {
			fail(procMeminfo, errors.New("MemTotal is zero"))
		} else {
			s.MemTotal = Known(total)
		}
		// MemFree is no stand-in for MemAvailable: it leaves out all the cache the kernel would give back.
		if available, err := meminfoBytes(string(b), "MemAvailable"); err != nil {
			fail(procMeminfo, err)
		} else {
			s.MemAvailable = Known(available)
		}
	}

	// A kernel built without pressure stall information has no file; one booted with it turned off has a file that
	// answers "not supported". Neither is a failure.
	switch b, err := readFile(procPressure); {
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, errors.ErrUnsupported):
	case err != nil:
		fail(procPressure, err)
	default:
		if stall, err := parseStall(string(b)); err != nil {
			fail(procPressure, err)
		} else {
			s.Pressure.Stall = Known(stall)
		}
	}
	return s, errors.Join(errs...)
}

func parseLoadavg(text string) (float64, error) {
	fields := strings.Fields(text)
	if len(fields) < 3 {
		return 0, errors.New("want three load averages")
	}
	return parseAmount(fields[0])
}

func meminfoBytes(text, name string) (uint64, error) {
	for line := range strings.Lines(text) {
		rest, found := strings.CutPrefix(line, name+":")
		if !found {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) != 2 || fields[1] != "kB" {
			return 0, fmt.Errorf("%s: want a size in kB", name)
		}
		kb, err := strconv.ParseUint(fields[0], 10, 54) // 54 bits: the bytes still fit in 64
		if err != nil {
			return 0, fmt.Errorf("%s: %w", name, err)
		}
		return kb * 1024, nil
	}
	return 0, fmt.Errorf("no %s line", name)
}

// parseStall returns avg10 of the "some" line of a pressure file.
func parseStall(text string) (float64, error) {
	for line := range strings.Lines(text) {
		fields := strings.Fields(line)
		if len(fields) == 0 || fields[0] != "some" {
			continue
		}
		for _, f := range fields[1:] {
			if v, found := strings.CutPrefix(f, "avg10="); found {
				return parseAmount(v)
			}
		}
	}
	return 0, errors.New(`no avg10 on a "some" line`)
}

// parseAmount parses a finite number that is not negative.
func parseAmount(text string) (float64, error) {
	v, err := strconv.ParseFloat(text, 64)
	if err != nil {
		return 0, err
	}
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0, fmt.Errorf("%q is not an amount", text)
	}
	return v, nil
}
