package sched

import (
	"fmt"
	"time"

	"github.com/nesolva/localci/internal/machine"
)

// Mode says what the machine gate does with what it decides.
type Mode int

const (
	// ModeOn makes the scheduler admit work only when it fits the machine as it is now.
	ModeOn Mode = iota
	// ModeWarn decides and reports what ModeOn would do (Grant.Warning), but admits exactly what ModeOff would.
	ModeWarn
	// ModeOff is the scheduler without a machine: capacity as given to New, nothing read.
	ModeOff
)

// Thresholds are every limit the machine gate works from, in one place. Take DefaultThresholds and change what
// needs changing: a zero Thresholds closes on any load.
type Thresholds struct {
	// Reserve is the memory kept free for everything else on the machine. 0 means a sixth of the RAM, no less than
	// 1 GiB and no more than 4 GiB. The Docker VM always uses that rule on its own memory.
	Reserve uint64

	// Load closes the gate above this one-minute load average per CPU; LoadReopen is where it counts as calm again.
	Load, LoadReopen float64
	// Swap closes the gate above this many bytes swapped out per second, averaged over ten seconds; SwapReopen is
	// where it counts as calm again. A swap counter that is not there (Linux) is not a signal.
	Swap, SwapReopen uint64
	// Stall closes the gate above this share of the last ten seconds in which a task waited for memory (Linux
	// pressure stall, "some avg10", in percent); StallReopen is where it counts as calm again.
	Stall, StallReopen float64
	// On macOS the gate closes at memory pressure level critical and counts any lower level as calm.

	// Reopen is how long every signal must stay calm before a closed gate opens again.
	Reopen time.Duration
}

// DefaultThresholds are the starting limits.
func DefaultThresholds() Thresholds {
	return Thresholds{
		Load: 1.5, LoadReopen: 1.0,
		Swap: 20 << 20, SwapReopen: 2 << 20,
		Stall: 20, StallReopen: 5,
		Reopen: 15 * time.Second,
	}
}

// MachineOption configures WithMachine.
type MachineOption func(*live)

// WithMode sets what the gate does with its decisions; the default is ModeOn.
func WithMode(mode Mode) MachineOption { return func(m *live) { m.mode = mode } }

// WithThresholds replaces the default limits.
func WithThresholds(t Thresholds) MachineOption { return func(m *live) { m.th = t } }

const (
	sampleEvery = 2 * time.Second  // a reading is reused for this long
	tickEvery   = time.Second      // how often a waiting line looks again
	staleAfter  = 30 * time.Second // what was read longer ago than this says nothing about now
	swapWindow  = 10 * time.Second // swapping is averaged over this long
	minReserve  = 1 << 30
	maxReserve  = 4 << 30
)

// derivedReserve is a sixth of total, kept between 1 and 4 GiB.
func derivedReserve(total uint64) uint64 { return min(max(total/6, minReserve), maxReserve) }

// Why a request waits.
type Why string

const (
	WhyQueued   Why = "queued"   // its turn has not come, or the CPUs it needs are in use
	WhyLoad     Why = "load"     // the machine's load is over the limit
	WhyMemory   Why = "memory"   // it would not fit the memory that is left
	WhySwap     Why = "swap"     // the machine is swapping out
	WhyPressure Why = "pressure" // the system reports memory pressure
	WhyProbe    Why = "probe"    // the machine could not be read, so work starts one at a time
	WhyAlone    Why = "alone"    // it runs alone and other work is running
)

// GateState is whether the machine lets new work start.
type GateState string

const (
	GateOff    GateState = "off" // no machine is read
	GateOpen   GateState = "open"
	GateClosed GateState = "closed"
)

// Gate is the machine's say on new work.
type Gate struct {
	State GateState
	// Reason names the signal that holds a closed gate, with its figure and its limit.
	Reason string
	// Since is when the gate got into this state; zero until the machine has been read once.
	Since time.Time
}

// gate is the hysteresis: one good reading opens it, and once closed it needs every signal calm for th.Reopen.
type gate struct {
	closed    bool
	since     time.Time
	calmSince time.Time // zero while some signal is not calm
	why       Why
	detail    string
}

// signal is one thing the gate watches, measured now.
type signal struct {
	why        Why
	over, calm bool
	overText   string // what to say while it is over the limit
	between    string // what to say while it is under the limit but not yet calm
}

// signals measures what the gate watches in a sample. A figure that is missing is no signal: a platform without it
// has nothing to say, and a failed reading is dealt with by the probe condition, not by keeping the gate shut.
func signals(th Thresholds, cpus int, s machine.Sample, swapRate float64, swapKnown bool) []signal {
	var out []signal
	if load, ok := s.Load1.Get(); ok {
		over, calm := th.Load*float64(cpus), min(th.LoadReopen, th.Load)*float64(cpus)
		out = append(out, signal{why: WhyLoad, over: load > over, calm: load < calm,
			overText: fmt.Sprintf("load %.1f is over %.1f", load, over),
			between:  fmt.Sprintf("load %.1f has not dropped below %.1f", load, calm)})
	}
	if swapKnown {
		over, calm := float64(th.Swap), float64(min(th.SwapReopen, th.Swap))
		out = append(out, signal{why: WhySwap, over: swapRate > over, calm: swapRate < calm,
			overText: fmt.Sprintf("swapping out %.1f MiB/s, over %.1f", swapRate/(1<<20), over/(1<<20)),
			between:  fmt.Sprintf("swapping out %.1f MiB/s, not yet below %.1f", swapRate/(1<<20), calm/(1<<20))})
	}
	if level, ok := s.Pressure.Level.Get(); ok {
		// Critical, not warning: a calm hour of a real Mac read warning in nine samples out of ten
		// (internal/sched/testdata/trace-calm.json), so warning says nothing about now.
		out = append(out, signal{why: WhyPressure, over: level >= machine.PressureCritical, calm: level < machine.PressureCritical,
			overText: fmt.Sprintf("memory pressure is %s", levelName(level))})
	}
	if stall, ok := s.Pressure.Stall.Get(); ok {
		over, calm := th.Stall, min(th.StallReopen, th.Stall)
		out = append(out, signal{why: WhyPressure, over: stall > over, calm: stall < calm,
			overText: fmt.Sprintf("memory stall %.1f%% is over %.1f%%", stall, over),
			between:  fmt.Sprintf("memory stall %.1f%% has not dropped below %.1f%%", stall, calm)})
	}
	return out
}

func levelName(l machine.PressureLevel) string {
	switch {
	case l >= machine.PressureCritical:
		return "critical"
	case l >= machine.PressureWarning:
		return "warning"
	}
	return "normal"
}

// update moves the gate by one reading. Hysteresis only delays reopening: any signal over its limit closes an
// open gate at once, and a closed one opens when every signal has been calm for th.Reopen.
func (g *gate) update(now time.Time, th Thresholds, sigs []signal) {
	if g.since.IsZero() {
		g.since = now
	}
	if !g.closed {
		for _, s := range sigs {
			if s.over {
				*g = gate{closed: true, since: now, why: s.why, detail: s.overText}
				return
			}
		}
		return
	}
	for _, s := range sigs {
		if !s.calm {
			g.calmSince, g.why = time.Time{}, s.why
			if s.over {
				g.detail = s.overText
			} else {
				g.detail = s.between
			}
			return
		}
	}
	if g.calmSince.IsZero() {
		g.calmSince = now
	}
	if now.Sub(g.calmSince) >= th.Reopen {
		*g = gate{since: now}
		return
	}
	g.detail = fmt.Sprintf("calm again, opens after %s of it", th.Reopen)
}

// swapPoint is the swap-out counter at a moment.
type swapPoint struct {
	at    time.Time
	bytes uint64
}

// swapRate is the bytes per second swapped out over the last ten seconds, once p is added to the history. It is
// unknown without an earlier reading no older than staleAfter, because the counter alone says nothing: the first
// reading after an idle spell cannot tell. With less than ten seconds of history the bytes are still spread over
// ten, so a short burst is not mistaken for a sustained one.
func swapRate(history []swapPoint, p swapPoint) (rate float64, known bool, kept []swapPoint) {
	kept = history[:0:0]
	for _, h := range history {
		if age := p.at.Sub(h.at); age >= 0 && age <= staleAfter {
			kept = append(kept, h)
		}
	}
	// The base is the newest reading at least a window old; with none that old, the oldest there is.
	var base, oldest *swapPoint
	for i := range kept {
		h := &kept[i]
		if oldest == nil || h.at.Before(oldest.at) {
			oldest = h
		}
		if p.at.Sub(h.at) >= swapWindow && (base == nil || h.at.After(base.at)) {
			base = h
		}
	}
	if base == nil {
		base = oldest
	}
	kept = append(kept, p)
	if base == nil || p.bytes < base.bytes {
		return 0, false, kept
	}
	return float64(p.bytes-base.bytes) / max(p.at.Sub(base.at), swapWindow).Seconds(), true, kept
}
