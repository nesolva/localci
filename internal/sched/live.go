package sched

import (
	"context"
	"errors"
	"math"
	"slices"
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

	op      *readOp // the read in progress that has not passed its deadline; nil when none
	probing bool    // a read of the probe has not returned, though it may be past its deadline

	at     time.Time // when the last reading finished; zero while there has been none
	asked  bool      // whether that reading included Docker
	last   machine.Sample
	failed bool  // the last reading reported an error
	err    error // that error
	gate   gate
	swap   []swapPoint

	shared *machineShare // the machine's account; nil when nothing is shared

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

	var sw swapWindows
	if n, ok := smp.SwapOutBytes.Get(); ok {
		at := smp.At
		if at.IsZero() {
			at = now
		}
		sw, m.swap = swapRate(m.swap, swapPoint{at: at, bytes: n})
	}
	m.gate.update(now, m.th, signals(m.th, cpus, smp, sw))
}

// readDeadline is how long the probe has to answer; a read that takes longer is recorded as a failed one. warnGrace is
// how long, in warn, the request that began a read waits for it to be able to say what the machine said: a probe that
// answers does so far sooner, and one that does not is not waited for any longer.
const (
	readDeadline = 5 * time.Second
	warnGrace    = 100 * time.Millisecond
)

var errProbeSilent = errors.New("the probe did not answer in time")

// readOp is a read of the probe that is in progress.
type readOp struct{ done chan struct{} } // closed once the reading is recorded

type readResult struct {
	smp machine.Sample
	err error
}

// refresh reads the machine unless the last reading is still fresh, and returns when there is a reading to decide on
// (or ctx is done). The probe is read on a goroutine of its own, one read at a time: a read that is not over within
// readDeadline is recorded as a failed reading, and while it hangs no other read begins and the later refreshes record
// the failure again at once instead of waiting. What a read that comes back after its deadline says is dropped. In
// warn no request and no release waits for the machine, except that the request being admitted (first) waits warnGrace
// for a read it began; the loop (tick) waits in warn as in on, because it holds nobody back and its next look counts
// from the end of the read: sooner, it would find the reading still fresh and skip. It is called without mu.
func (s *Scheduler) refresh(ctx context.Context, tick, first bool) {
	m := s.live
	for {
		s.mu.Lock()
		docker := s.readsDocker()
		if m.fresh(docker) {
			s.mu.Unlock()
			return
		}
		op, began := m.op, false
		if op == nil {
			if m.probing {
				// The read that passed its deadline has not come back: the machine is still unreadable.
				m.take(m.clock.Now(), machine.Sample{}, errProbeSilent, docker, s.cpus)
				s.mu.Unlock()
				return
			}
			op, began = s.beginRead(docker), true
		}
		s.mu.Unlock()

		if m.mode == ModeWarn && !tick {
			if first && began {
				grace, stop := machine.NewTimer(m.clock, warnGrace)
				defer stop()
				select {
				case <-op.done:
				case <-grace:
				case <-ctx.Done():
				}
			}
			return
		}
		select {
		case <-op.done:
		case <-ctx.Done():
			return
		}
		if began {
			return
		}
		// The read that was joined may have been begun without what this caller needs (Docker): look again.
	}
}

// beginRead starts a read of the probe and the goroutine that records it. The caller holds mu.
func (s *Scheduler) beginRead(docker bool) *readOp {
	m := s.live
	// What a grant has used by now is in the reading about to be made; what it uses later is not.
	for _, w := range s.grants {
		w.pending = w.observed
	}
	if m.shared != nil {
		s.snapshot()
	}
	op := &readOp{done: make(chan struct{})}
	m.op, m.probing = op, true
	// The probe gets its own context: a waiter that gives up is no failure of the machine.
	ctx := context.Background()
	if docker {
		ctx = machine.WithDocker(ctx)
	}
	res := make(chan readResult, 1)
	go func() {
		smp, err := m.probe.Read(ctx)
		s.mu.Lock()
		m.probing = false
		s.mu.Unlock()
		res <- readResult{smp, err}
	}()
	go func() {
		late, stop := machine.NewTimer(m.clock, readDeadline)
		var r readResult
		select {
		case r = <-res:
			stop()
		case <-late:
			r = readResult{err: errProbeSilent}
		}
		s.mu.Lock()
		m.take(m.clock.Now(), r.smp, r.err, docker, s.cpus)
		for _, w := range s.grants {
			w.counted = w.pending
		}
		if m.shared != nil {
			m.shared.counted = m.shared.pending
		}
		m.op = nil
		s.mu.Unlock()
		close(op.done)
	}()
	return op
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

// Room is what a count of shards can be sized to now, by the figures the admission decides on: memory is what is
// free less the reserve and what running work has reserved and not used yet, never over what localci may hold less
// what that work holds of it; docker is the same for the Docker VM, whose limit is all of it. What running work has
// used is not counted as coming back: memory that processes share is in the figure of each of them, and a count
// sized to more than is ever free waits for ever. So what is asked for by these figures fits at the latest when
// nothing else runs. own is the grant the caller gives back before it asks for more (nil for none): what it reserved
// is not held against the figures. A figure can be 0. It is unknown when there is nothing to size by: the gate does
// not bind, there is no recent reading, or the reading does not say (for Docker's, see Request.CountsDocker). It
// reads nothing.
func (s *Scheduler) Room(own *Grant) (memory, docker machine.Value[uint64]) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Recent enough to size by, not to admit by: a reading is only reused for sampleEvery, and the loop takes another.
	if !s.gating() || s.live.at.IsZero() || s.live.clock.Now().Sub(s.live.at) >= staleAfter {
		return
	}
	lim := s.limits()
	if !lim.availKnown {
		return
	}
	other := s.elsewhere()
	held, unused, usedDocker := other.memory, other.unused, other.docker
	for _, g := range s.grants {
		if own == nil || g != own.w {
			held += g.memory
			unused += satSub(g.memory, g.counted)
			usedDocker += g.docker
		}
	}
	room := satSub(lim.avail, satAdd(lim.reserve, unused))
	if lim.memCeilKnown {
		room = min(room, satSub(lim.memCeil, held))
	}
	memory = machine.Known(room)
	if lim.dockerOK {
		taken := satAdd(lim.dockerReserve, satSub(usedDocker, lim.dockerLocalci))
		docker = machine.Known(min(lim.dockerCeil, satSub(lim.dockerFree, taken)))
	}
	return
}

// readsDocker reports whether the next reading includes Docker: the head of the line needs it, or, while the gate
// binds, work that will count Docker stacks is at the head or running (see Request.CountsDocker). The caller holds mu.
func (s *Scheduler) readsDocker() bool {
	if s.wantsDocker() {
		return true
	}
	if !s.gating() {
		return false
	}
	return len(s.queue) > 0 && s.queue[0].req.CountsDocker ||
		slices.ContainsFunc(s.grants, func(g *waiter) bool { return g.req.CountsDocker })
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

// satAdd is the sum of its terms, or the largest number when that does not fit: a huge cost must not wrap round to a
// small one and fit.
func satAdd(terms ...uint64) uint64 {
	var sum uint64
	for _, t := range terms {
		if sum+t < sum {
			return math.MaxUint64
		}
		sum += t
	}
	return sum
}
