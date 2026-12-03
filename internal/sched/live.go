package sched

import (
	"context"
	"sync"
	"time"

	"github.com/nesolva/localci/internal/machine"
)

// live is what a scheduler knows about the machine it runs on. Everything but reading is guarded by the
// scheduler's mu.
type live struct {
	probe machine.Probe
	clock machine.Clock
	mode  Mode
	th    Thresholds

	memoryLimit   uint64 // an upper limit of the user's on what localci holds, in bytes; 0 = none
	memoryUnknown bool   // the machine's memory could not be worked out when the scheduler was set up

	// reading serializes the reads of the probe. It is taken before mu and never while holding it, so a slow
	// probe does not hold up Stats.
	reading sync.Mutex

	at     time.Time // when the last reading finished; zero while there has been none
	asked  bool      // whether that reading included Docker
	last   machine.Sample
	failed bool  // the last reading reported an error
	err    error // that error
	gate   gate
	swap   []swapPoint

	stop chan struct{} // closed to end the loop; nil while no loop runs
}

// WithMachine makes the scheduler admit work only when it fits the machine as it is now: memory, load, swapping and
// pressure are read from probe, timed by clock. Call it before the scheduler is used. Without it, or with
// WithMode(ModeOff), the scheduler works from the capacity it was given and reads nothing.
func (s *Scheduler) WithMachine(probe machine.Probe, clock machine.Clock, opts ...MachineOption) *Scheduler {
	m := &live{probe: probe, clock: clock, th: DefaultThresholds()}
	for _, o := range opts {
		o(m)
	}
	if probe == nil || clock == nil || m.mode == ModeOff {
		return s
	}
	s.live = m
	return s
}

// WithMemoryLimit keeps a memory limit that the user set as an upper limit once the machine's own memory is known:
// localci then holds no more than the smaller of this and the RAM less the reserve. 0 sets no limit of the user's.
func WithMemoryLimit(bytes uint64) MachineOption { return func(m *live) { m.memoryLimit = bytes } }

// WithMemoryUnknown says that the memory of the machine could not be worked out. While the machine's own reading does
// not give it either, work starts one at a time instead of without a limit.
func WithMemoryUnknown() MachineOption { return func(m *live) { m.memoryUnknown = true } }

// gating reports whether machine decisions bind admission.
func (s *Scheduler) gating() bool { return s.live != nil && s.live.mode == ModeOn }

// fresh reports whether the last reading is recent enough to admit on, and covers Docker when that is needed.
func (m *live) fresh(needDocker bool) bool {
	if m.at.IsZero() || (needDocker && !m.asked) {
		return false
	}
	age := m.clock.Now().Sub(m.at)
	return age >= 0 && age < sampleEvery
}

// take records a reading. The caller holds mu.
func (m *live) take(now time.Time, smp machine.Sample, err error, asked bool, cpus int) {
	if !m.at.IsZero() && now.Sub(m.at) > staleAfter {
		// Nothing was read for a while, so what the gate remembers says nothing about now.
		m.gate, m.swap = gate{}, nil
	}
	// Docker not answering is told apart from the host not answering: only work that needs Docker pays for the former.
	m.at, m.last, m.asked, m.failed, m.err = now, smp, asked, err != nil && !machine.DockerOnly(err), err

	var rate float64
	var known bool
	if n, ok := smp.SwapOutBytes.Get(); ok {
		at := smp.At
		if at.IsZero() {
			at = now
		}
		rate, known, m.swap = swapRate(m.swap, swapPoint{at: at, bytes: n})
	}
	m.gate.update(now, m.th, signals(m.th, cpus, smp, rate, known))
}

// refresh reads the machine unless the last reading is still fresh. It is called without mu.
func (s *Scheduler) refresh() {
	m := s.live
	m.reading.Lock()
	defer m.reading.Unlock()

	s.mu.Lock()
	docker := s.wantsDocker()
	if m.fresh(docker) {
		s.mu.Unlock()
		return
	}
	// What a grant has used by now is in the reading about to be made; what it uses later is not.
	for _, w := range s.grants {
		w.pending = w.observed
	}
	s.mu.Unlock()

	// The probe gets its own context: a waiter that gives up is no failure of the machine.
	ctx := context.Background()
	if docker {
		ctx = machine.WithDocker(ctx)
	}
	smp, err := m.probe.Read(ctx)

	s.mu.Lock()
	m.take(m.clock.Now(), smp, err, docker, s.cpus)
	for _, w := range s.grants {
		w.counted = w.pending
	}
	s.mu.Unlock()
}

// watch keeps the loop running exactly while something runs or waits. The caller holds mu.
func (s *Scheduler) watch() {
	m := s.live
	if m == nil {
		return
	}
	busy := len(s.queue) > 0 || len(s.grants) > 0
	switch {
	case busy && m.stop == nil:
		m.stop = make(chan struct{})
		go s.loop(m.stop, m.clock.After(s.period()))
	case !busy && m.stop != nil:
		close(m.stop)
		m.stop = nil
	}
}

// period is how long the loop waits: a line that waits looks again every second, running work only keeps the
// reading from going stale.
func (s *Scheduler) period() time.Duration {
	if len(s.queue) > 0 {
		return tickEvery
	}
	return sampleEvery
}

// loop reads the machine and looks at the line again each time the timer fires, until stop is closed. It is the only
// timer: it exists while something runs or waits and not otherwise.
func (s *Scheduler) loop(stop chan struct{}, next <-chan time.Time) {
	m := s.live
	for {
		select {
		case <-stop:
			return
		case <-next:
		}
		s.pump(true)
		s.mu.Lock()
		if m.stop != stop {
			s.mu.Unlock()
			return
		}
		next = m.clock.After(s.period())
		s.mu.Unlock()
	}
}

// limits is what the machine allows right now.
type limits struct {
	reserve      uint64
	memCeil      uint64 // memory localci may hold in all
	memCeilKnown bool
	memoryKnown  bool   // the machine's total memory is known
	avail        uint64 // memory that can be had without pushing other processes' memory out
	availKnown   bool

	dockerOK      bool // Docker answered; the rest of the Docker figures mean something only then
	dockerReserve uint64
	dockerCeil    uint64
	dockerFree    uint64
	dockerLocalci uint64 // of what the VM's containers use, what localci's own use
	dockerDown    bool   // Docker was asked for and did not answer
}

// limits reads the last sample. The caller holds mu.
func (s *Scheduler) limits() limits {
	var l limits
	m := s.live
	total, totalKnown := m.last.MemTotal.Get()
	l.reserve = m.th.Reserve
	if l.reserve == 0 {
		l.reserve = derivedReserve(total) // without a total this is the smallest reserve
	}
	switch {
	case totalKnown:
		l.memCeil, l.memCeilKnown = satSub(total, l.reserve), true
		if m.memoryLimit > 0 {
			l.memCeil = min(l.memCeil, m.memoryLimit)
		}
		l.memoryKnown = true
	case s.memory > 0:
		l.memCeil, l.memCeilKnown = s.memory, true
	}
	l.avail, l.availKnown = m.last.MemAvailable.Get()
	if m.last.Docker == machine.DockerOK {
		dtotal, ok1 := m.last.DockerTotal.Get()
		used, ok2 := m.last.DockerUsed.Get()
		if l.dockerOK = ok1 && ok2; l.dockerOK {
			l.dockerReserve = derivedReserve(dtotal)
			l.dockerCeil = satSub(dtotal, l.dockerReserve)
			l.dockerFree = satSub(dtotal, used)
			if ours, ok := m.last.DockerLocalci.Get(); ok {
				l.dockerLocalci = min(ours, used)
			}
		}
	}
	l.dockerDown = m.asked && m.last.Docker == machine.DockerUnknown
	return l
}

func satSub(a, b uint64) uint64 {
	if a < b {
		return 0
	}
	return a - b
}
