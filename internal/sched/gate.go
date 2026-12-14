package sched

import (
	"fmt"
	"time"

	"github.com/nesolva/localci/internal/capacity"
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
	// 1 GiB, no more than 2 GiB and never more than half of the RAM. The Docker VM always uses that rule on its own
	// memory.
	Reserve uint64

	// Load closes the gate above this one-minute load average per CPU; LoadReopen is where it counts as calm again.
	Load, LoadReopen float64
	// Swap closes the gate when more than this many bytes per second were swapped out in each of two ten-second
	// windows in a row, so one burst does not close it; SwapReopen, over the last window alone, is where it counts as
	// calm again. A swap counter that is not there (Linux) is not a signal.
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
)

// derivedReserve is capacity.Reserve; without a total it is the smallest reserve.
func derivedReserve(total uint64) uint64 {
	if total == 0 {
		return capacity.MinReserve
	}
	return capacity.Reserve(total)
}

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
func signals(th Thresholds, cpus int, s machine.Sample, sw swapWindows) []signal {
	var out []signal
	if load, ok := s.Load1.Get(); ok {
		over, calm := th.Load*float64(cpus), min(th.LoadReopen, th.Load)*float64(cpus)
		out = append(out, signal{why: WhyLoad, over: load > over, calm: load < calm,
			overText: fmt.Sprintf("load %.1f is over %.1f", load, over),
			between:  fmt.Sprintf("load %.1f has not dropped below %.1f", load, calm)})
	}
	if sw.known {
		// Over only when the window before was over too: a single burst of swapping, such as one large process
		// paged out at once, is in one window only. Calm is judged on the last window alone.
		over, calm := float64(th.Swap), float64(min(th.SwapReopen, th.Swap))
		out = append(out, signal{why: WhySwap, over: sw.last > over && sw.beforeKnown && sw.before > over, calm: sw.last < calm,
			overText: fmt.Sprintf("swapping out %.1f MiB/s, over %.1f for 20 s", sw.last/(1<<20), over/(1<<20)),
			between:  fmt.Sprintf("swapping out %.1f MiB/s, not yet below %.1f", sw.last/(1<<20), calm/(1<<20))})
	}
	if level, ok := s.Pressure.Level.Get(); ok {
		// Critical, not warning: an hour of a real Mac at ordinary work read warning in nine samples out of ten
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

// swapWindows is how fast the machine swapped out in the last ten seconds and in the ten seconds before them.
type swapWindows struct {
	last, before       float64 // bytes per second
	known, beforeKnown bool
}

// swapRate measures swapping once p is added to the history. The last window is unknown without an earlier reading
// no older than staleAfter, because the counter alone says nothing: the first reading after an idle spell cannot
// tell. With less than ten seconds of history the bytes are still spread over ten, so a short burst is not mistaken
// for a sustained one. The window before ends where the last one starts, and is unknown until the history reaches
// that far back.
func swapRate(history []swapPoint, p swapPoint) (sw swapWindows, kept []swapPoint) {
	kept = history[:0:0]
	var oldest *swapPoint
	for _, h := range history {
		if age := p.at.Sub(h.at); age >= 0 && age <= staleAfter {
			kept = append(kept, h)
		}
	}
	for i := range kept {
		if oldest == nil || kept[i].at.Before(oldest.at) {
			oldest = &kept[i]
		}
	}
	base := windowStart(kept, p.at)
	if base == nil {
		base = oldest
	} else if b := windowStart(kept, base.at); b != nil && base.bytes >= b.bytes {
		sw.before, sw.beforeKnown = perSecond(*b, *base), true
	}
	if base != nil && p.bytes >= base.bytes {
		sw.last, sw.known = perSecond(*base, p), true
	}
	return sw, append(kept, p)
}

// windowStart is the newest reading at least a window before end, or nil.
func windowStart(points []swapPoint, end time.Time) *swapPoint {
	var start *swapPoint
	for i := range points {
		h := &points[i]
		if end.Sub(h.at) >= swapWindow && (start == nil || h.at.After(start.at)) {
			start = h
		}
	}
	return start
}

// perSecond is the bytes swapped out per second from a to b, spread over a window at least.
func perSecond(a, b swapPoint) float64 {
	return float64(b.bytes-a.bytes) / max(b.at.Sub(a.at), swapWindow).Seconds()
}
