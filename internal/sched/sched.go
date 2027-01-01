// Package sched admits work against the machine's capacity. Suites and PR checks ask for what they need
// (CPUs and memory) and wait in one first-in-first-out line, so total admitted work never exceeds capacity and a
// large request is never starved by a stream of small ones. An exclusive request waits for everything running to
// finish and holds back all later work while it runs.
//
// A scheduler given a machine (WithMachine) also asks the machine before it admits: a request starts only when it
// fits the memory that is free now, and not while the machine is overloaded or swapping. Without one it works from
// the capacity it was given and reads nothing.
package sched

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/nesolva/localci/internal/machine/state"
)

// Cost is what a piece of work needs while it runs.
type Cost struct {
	CPUs      int    // whole CPUs
	MilliCPUs int    // thousandths of a CPU; used instead of CPUs when above 0
	Memory    uint64 // bytes
	Docker    uint64 // bytes of the Docker VM's memory; checked against the machine only, when it is read
}

// milli is the CPU cost in thousandths of a CPU.
func (c Cost) milli() int {
	if c.MilliCPUs > 0 {
		return c.MilliCPUs
	}
	return max(c.CPUs, 0) * 1000
}

// Request is a piece of work that asks to run.
type Request struct {
	Cost
	// Label says what the work is, for the queue view.
	Label string
	// Exclusive waits for everything running to finish and holds back all later work: it takes the whole machine.
	// Cost is ignored.
	Exclusive bool
	// CountsDocker says that the work, while it holds this grant, counts how many Docker stacks fit (see Room): the
	// readings made meanwhile include Docker, so the figure is there when it asks.
	CountsDocker bool
}

// Admitter is what runners code against; *Scheduler implements it.
type Admitter interface {
	// Admit blocks until cost fits free capacity, then returns the function that gives it back.
	Admit(ctx context.Context, c Cost) (release func(), err error)
}

// Scheduler is safe for concurrent use.
type Scheduler struct {
	mu     sync.Mutex
	cpus   int    // capacity; always at least 1
	memory uint64 // capacity in bytes; 0 = not limited
	docker uint64 // memory of the Docker VM in bytes; 0 = unknown or no Docker. Not admitted against: it only informs shard counts

	usedMilli  int // thousandths of a CPU
	usedMemory uint64
	usedDocker uint64
	grants     []*waiter // what runs
	alone      bool      // what runs holds the whole machine
	queue      []*waiter
	peakMilli  int

	live *live // nil without a machine
}

type waiter struct {
	req     Request
	milli   int    // what it holds while it runs, in thousandths of a CPU
	memory  uint64 // bytes
	docker  uint64 // bytes
	granted bool
	alone   bool // it was granted the whole machine
	ready   chan struct{}

	// With the machine's account (see WithShared): its place in the machine's line while it waits, and its
	// reservation once it holds something. holdsAll is alone as the account says it.
	ticket, booked *state.Held
	holdsAll       bool

	why    Why // while it waits
	detail string

	note    string // what the grant says about itself
	warning string // in ModeWarn, what the machine would have said

	// What the grant has been seen to use, against what it reserved: memory it has reserved and not used yet is
	// memory that others cannot count on.
	observed uint64
	pending  uint64 // observed when the reading in progress began
	counted  uint64 // what the last reading includes
}

// New returns a scheduler for a machine with cpus logical CPUs and memory bytes available (0 = unknown, not
// limited).
func New(cpus int, memory uint64) *Scheduler {
	return &Scheduler{cpus: max(cpus, 1), memory: memory}
}

// WithDockerMemory records the Docker VM's memory, which bounds how many stacks fit although the host has more
// free; it returns the scheduler.
func (s *Scheduler) WithDockerMemory(bytes uint64) *Scheduler {
	s.docker = bytes
	return s
}

// DockerMemory is the Docker VM's memory in bytes, 0 when unknown.
func (s *Scheduler) DockerMemory() uint64 { return s.docker }

// Capacity is the total the scheduler hands out, in whole CPUs. With a machine the memory is what the machine had
// when it was last read, less the reserve; until it is read, and without one, what New was given.
func (s *Scheduler) Capacity() Cost {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.capacity()
}

func (s *Scheduler) capacity() Cost {
	c := Cost{CPUs: s.cpus, Memory: s.memory}
	if s.gating() {
		if l := s.limits(); l.memCeilKnown {
			c.Memory = l.memCeil
		}
	}
	return c
}

// Waiter is a request in the line, with why it is not running.
type Waiter struct {
	Label  string
	Why    Why
	Detail string // the figures behind Why
}

// Stats is a snapshot for the queue view and for tests.
type Stats struct {
	Capacity   Cost
	UsedCPUs   int // whole CPUs, rounded up
	UsedMemory uint64
	Running    int
	Waiting    int
	PeakCPUs   int // highest UsedCPUs seen
	Gate       Gate
	Gating     bool     // the gate binds: a closed gate holds work back (false in warn, which only says)
	Queue      []Waiter // oldest first
}

// Stats returns the current usage.
func (s *Scheduler) Stats() Stats {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := Stats{Capacity: s.capacity(), UsedCPUs: wholeCPUs(s.usedMilli), UsedMemory: s.usedMemory, Running: len(s.grants),
		Waiting: len(s.queue), PeakCPUs: wholeCPUs(s.peakMilli), Gate: Gate{State: GateOff}, Gating: s.gating()}
	if m := s.live; m != nil {
		st.Gate = Gate{State: GateOpen, Since: m.gate.since}
		if m.gate.closed {
			st.Gate.State, st.Gate.Reason = GateClosed, m.gate.detail
		}
	}
	for _, w := range s.queue {
		st.Queue = append(st.Queue, Waiter{Label: w.req.Label, Why: w.why, Detail: w.detail})
	}
	return st
}

func wholeCPUs(milli int) int { return (milli + 999) / 1000 }

// Grant is capacity that was admitted. Give it back with Release.
type Grant struct {
	s    *Scheduler
	w    *waiter
	once sync.Once
}

// Observe tells the scheduler how much memory the work holds now. What a grant has reserved and not used yet is held
// back from others; what it has used is already in what the machine reports. A grant that never observes stays
// reserved in full.
func (g *Grant) Observe(rss uint64) {
	g.s.mu.Lock()
	defer g.s.mu.Unlock()
	w := g.w
	// An observation counts from the next reading on, for the readings made so far did not see this memory yet. A
	// smaller one counts at once: that memory is free.
	w.observed, w.pending, w.counted = rss, min(w.pending, rss), min(w.counted, rss)
	g.s.publish(w)
}

// Grants are the grants of one piece of work that is seen as a whole. Observe tells them what all of it holds now:
// each hears up to what it reserved, in order, and the last the rest, so that nothing they reserved and use is held
// back twice. Do not change the slice once something may call Observe on it.
type Grants []*Grant

// Observe is Grant.Observe for the whole set.
func (gs Grants) Observe(rss uint64) {
	for i, g := range gs {
		part := rss
		if i < len(gs)-1 {
			g.s.mu.Lock()
			part = min(rss, g.w.memory)
			g.s.mu.Unlock()
		}
		g.Observe(part)
		rss -= part
	}
}

// Correct books memory in place of what the grant reserved, once the work says what it needs. The work is already
// running, so nothing is refused: what does not fit only makes later requests wait. As for work that runs alone, a
// grant holds no more than the scheduler may hand out. After Release it does nothing.
func (g *Grant) Correct(memory uint64) {
	s, w := g.s, g.w
	s.mu.Lock()
	if !slices.Contains(s.grants, w) {
		s.mu.Unlock()
		return
	}
	if s.live != nil {
		if lim := s.limits(); lim.memCeilKnown {
			memory = min(memory, lim.memCeil)
		}
	}
	s.usedMemory = s.usedMemory - w.memory + memory
	w.memory = memory
	s.mu.Unlock()
	s.pump(false) // a smaller booking may let the head of the line start
}

// Note is what the scheduler has to say about this grant: "runs alone: ..." when it took the whole machine because it
// is exclusive or larger than the machine. Empty otherwise.
func (g *Grant) Note() string { return g.w.note }

// Warning is, in ModeWarn, what the machine would have made the request wait for. Empty when it would not have.
func (g *Grant) Warning() string { return g.w.warning }

// ID names the grant's reservation in the machine's account (see WithShared). Empty when none is written there: no
// account, one that cannot be used, or after Release.
func (g *Grant) ID() string {
	g.s.mu.Lock()
	defer g.s.mu.Unlock()
	if g.w.booked == nil {
		return ""
	}
	return g.w.booked.ID()
}

// Release gives the capacity back. Only the first call does anything.
func (g *Grant) Release() {
	g.once.Do(func() { g.s.release(g.w) })
}

// Admit waits in line until c fits. Without a machine a cost larger than the machine is cut to the machine, so it
// runs alone instead of waiting for ever; with one it runs alone too, but only when the machine is calm. Cancelling
// ctx leaves the line.
func (s *Scheduler) Admit(ctx context.Context, c Cost) (func(), error) {
	g, err := s.AdmitGrant(ctx, Request{Cost: c})
	if err != nil {
		return nil, err
	}
	return g.Release, nil
}

// AdmitExclusive waits until nothing else is running, then holds the whole machine: later requests wait until
// the returned release is called.
func (s *Scheduler) AdmitExclusive(ctx context.Context) (func(), error) {
	g, err := s.AdmitGrant(ctx, Request{Exclusive: true})
	if err != nil {
		return nil, err
	}
	return g.Release, nil
}

// AdmitGrant is Admit with a label for the queue view, and a grant that can be told what the work uses.
func (s *Scheduler) AdmitGrant(ctx context.Context, r Request) (*Grant, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	w := &waiter{req: r, milli: r.milli(), memory: r.Memory, docker: r.Docker, ready: make(chan struct{}), why: WhyQueued}
	if !s.gating() {
		// A request larger than the machine is cut to it. With a machine this is decided when it runs, against the
		// machine as it is then.
		if r.Exclusive {
			w.milli, w.memory = s.cpus*1000, s.memory
		} else {
			w.milli = min(w.milli, s.cpus*1000)
			if s.memory > 0 {
				w.memory = min(w.memory, s.memory)
			}
		}
	}

	s.mu.Lock()
	s.queue = append(s.queue, w)
	s.mu.Unlock()
	s.pumpFor(ctx, false, true)

	g := &Grant{s: s, w: w}
	select {
	case <-w.ready:
		s.written(ctx, w)
		return g, nil
	case <-ctx.Done():
		s.mu.Lock()
		granted := w.granted
		if !granted {
			s.remove(w)
		}
		s.mu.Unlock()
		if granted {
			g.Release()
		} else {
			s.pump(false) // the line may have been blocked behind this one
		}
		return nil, ctx.Err()
	}
}

// Try grants r only when it can start at once, by the rules of an admission: it is for work that may as well not
// happen, so it never waits, never takes a place in a line and never takes one from a request that has it. Nothing is
// granted while a request waits here or another scheduler of the machine waits for its turn, while work runs alone, or
// when r is exclusive or would have to run alone. It reads nothing: while the gate binds, a reading that is too old to
// admit on, or lacks Docker when it is needed, grants nothing and says stale. Readings go on only while work runs or
// waits, and include Docker while some of it counts stacks (see Request.CountsDocker).
func (s *Scheduler) Try(r Request) (g *Grant, stale bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r.Exclusive || s.alone || len(s.queue) > 0 {
		return nil, false
	}
	if s.gating() && !s.live.fresh(r.Docker > 0 || s.readsDocker()) {
		return nil, true
	}
	var (
		tx   *state.Tx
		busy bool
	)
	if s.live != nil && s.live.shared != nil {
		tx, busy = s.look()
		defer func() { s.settle(tx) }()
	}
	w := &waiter{req: r, milli: r.milli(), memory: r.Memory, docker: r.Docker, ready: make(chan struct{})}
	v := s.judge(w, busy)
	if !v.ok() || v.alone {
		return nil, false
	}
	if held := s.grant(tx, w, v); !held.ok() {
		if w.booked != nil {
			w.booked.Release()
		}
		return nil, false
	}
	s.watch()
	return &Grant{s: s, w: w}, false
}

func (s *Scheduler) release(w *waiter) {
	s.mu.Lock()
	s.usedMilli -= w.milli
	s.usedMemory -= w.memory
	s.usedDocker -= w.docker
	for i, g := range s.grants {
		if g == w {
			s.grants = append(s.grants[:i], s.grants[i+1:]...)
			break
		}
	}
	if w.alone {
		s.alone = false
	}
	if w.booked != nil {
		w.booked.Release()
		w.booked = nil
	}
	s.mu.Unlock()
	s.pump(false)
}

func (s *Scheduler) remove(w *waiter) {
	for i, q := range s.queue {
		if q == w {
			s.queue = append(s.queue[:i], s.queue[i+1:]...)
			if w.ticket != nil {
				w.ticket.Release()
				w.ticket = nil
			}
			return
		}
	}
}

// pump brings the line up to date: reads the machine if the decision needs a newer reading, grants what fits and
// keeps the loop alive exactly while there is something to watch. An admission, a cancel and a release only read
// when someone waits; the loop (tick) also reads while work runs, so that a reading is never old when the next
// request arrives.
func (s *Scheduler) pump(tick bool) { s.pumpFor(context.Background(), tick, false) }

// pumpFor is pump for a caller that can give up (ctx) and may be the request being admitted (first).
func (s *Scheduler) pumpFor(ctx context.Context, tick, first bool) {
	for {
		if s.live != nil {
			s.mu.Lock()
			read := len(s.queue) > 0 || (tick && len(s.grants) > 0)
			s.mu.Unlock()
			if read {
				s.refresh(ctx, tick, first)
			}
		}
		s.mu.Lock()
		before := len(s.grants)
		s.dispatch()
		s.watch()
		// Granting the head may put a request at the head that needs Docker figures the last reading has not got: read
		// them now instead of at the next tick. Each turn needs a grant, so this ends.
		again := s.live != nil && len(s.grants) > before && len(s.queue) > 0 && !s.live.fresh(s.readsDocker())
		s.mu.Unlock()
		if !again {
			return
		}
	}
}

// hold is what keeps a request from starting; the zero hold lets it start.
type hold struct {
	why    Why
	detail string
}

func (h hold) ok() bool { return h.why == "" }

// dispatch grants the head of the line while it fits. Strict order is what keeps a large request from starving.
// The caller holds mu.
func (s *Scheduler) dispatch() {
	m := s.live
	var (
		head   hold
		tx     *state.Tx
		busy   bool
		shared *machineShare
	)
	if m != nil {
		shared = m.shared
	}
	if shared != nil && len(s.queue)+len(s.grants) > 0 {
		tx, busy = s.look()
		defer func() { s.settle(tx) }()
	}
	for len(s.queue) > 0 {
		if s.alone {
			head = hold{WhyQueued, "waiting for work that runs alone"}
			break
		}
		if s.gating() && !m.fresh(s.readsDocker()) {
			return // the reading is old: whoever reads next dispatches again, and the loop does within a second
		}
		w := s.queue[0]
		v := s.judge(w, busy)
		if !v.ok() {
			head = v.hold
			break
		}
		if head = s.grant(tx, w, v); !head.ok() {
			break
		}
		s.queue = s.queue[1:]
	}
	for i, w := range s.queue {
		if i == 0 && !head.ok() {
			w.why, w.detail = head.why, head.detail
		} else {
			w.why, w.detail = WhyQueued, ""
		}
	}
}

// judge says whether w, which is next, may start now: by the machine while the gate binds, after its turn in the line
// the machine's schedulers share (busy: see look), and by what New was given otherwise. What runs alone is cut to the
// machine. The caller holds mu.
func (s *Scheduler) judge(w *waiter, busy bool) verdict {
	if s.gating() {
		if held := s.turn(w, busy); !held.ok() {
			return verdict{hold: held}
		}
		v := s.decide(w)
		if v.ok() && v.alone {
			s.cut(w, v.lim)
		}
		return v
	}
	if m := s.live; m != nil {
		// Said again at every look: what the machine would say now, not what it said while the line was long.
		// A reading that is not fresh says nothing about now; the request starts as it would without one.
		w.warning = ""
		if m.fresh(s.wantsDocker()) {
			if would := s.decide(w); !would.ok() {
				w.warning = fmt.Sprintf("the machine would have made this wait (%s): %s", would.why, would.detail)
			}
		}
	}
	return verdict{hold: s.staticHold(w), alone: w.req.Exclusive}
}

// grant books what v lets start. It writes w in the machine's account first, so that the others count it: when that
// fails, only work that runs by itself may start, and the hold says so. The caller holds mu.
func (s *Scheduler) grant(tx *state.Tx, w *waiter, v verdict) hold {
	w.holdsAll = v.alone
	if tx != nil {
		s.book(tx, w)
		if s.gating() && s.live.shared.broken != nil && len(s.grants)+s.elsewhere().holders > 0 {
			return s.brokenHold()
		}
	}
	if w.ticket != nil {
		w.ticket.Release()
		w.ticket = nil
	}
	s.usedMilli += w.milli
	s.usedMemory += w.memory
	s.usedDocker += w.docker
	s.grants = append(s.grants, w)
	s.alone = s.alone || v.alone
	s.peakMilli = max(s.peakMilli, s.usedMilli)
	w.alone, w.note, w.granted = v.alone, v.note, true
	close(w.ready)
	return hold{}
}

// staticHold is the rule without a machine: what was given to New is the whole capacity.
func (s *Scheduler) staticHold(w *waiter) hold {
	if w.req.Exclusive {
		if len(s.grants) > 0 {
			return hold{WhyAlone, "runs alone: exclusive"}
		}
		return hold{}
	}
	if s.usedMilli+w.milli > s.cpus*1000 {
		return hold{WhyQueued, "too few free CPUs"}
	}
	if s.memory > 0 && s.usedMemory+w.memory > s.memory {
		return hold{WhyMemory, "waiting for memory"}
	}
	return hold{}
}

type verdict struct {
	hold
	alone bool   // the request takes the whole machine
	note  string // and says so
	lim   limits
}

// decide says whether the request may start now, by the machine's last reading. It starts when all of these hold:
// the CPUs fit; memory fits under the ceiling (the machine's RAM less the reserve); the memory that is free now,
// less the reserve and less what running work has reserved and not yet used, covers it; the same for the Docker VM
// when it asks for Docker; the gate is open; and, if the last reading failed, nothing is running. A request that
// does not fit the machine at all, or is exclusive, skips the fit and the memory conditions but starts only alone,
// on an open gate and with the reserve free. The caller holds mu.
func (s *Scheduler) decide(w *waiter) verdict {
	m := s.live
	lim := s.limits()
	v := verdict{lim: lim}
	v.alone, v.note = s.runsAlone(w, lim)
	other := s.elsewhere()
	running := len(s.grants) + other.holders // on the whole machine
	switch {
	case m.gate.closed:
		v.hold = hold{m.gate.why, m.gate.detail}
	case m.shared != nil && m.shared.broken != nil && running > 0:
		v.hold = s.brokenHold()
	case other.unreadable != nil:
		v.hold = hold{WhyProbe, unreadableText(other.unreadable)}
	case other.alone:
		v.hold = hold{WhyAlone, "another localci on this machine is running work that runs alone"}
	case m.failed && running > 0:
		first, _, _ := strings.Cut(m.err.Error(), "\n")
		v.hold = hold{WhyProbe, "the machine could not be read, so work starts one at a time: " + first}
	case m.memoryUnknown && !lim.memoryKnown && running > 0:
		v.hold = hold{WhyProbe, "the machine's memory is unknown, so work starts one at a time"}
	case v.alone:
		switch {
		case running > 0:
			v.hold = hold{WhyAlone, v.note}
		case lim.availKnown && lim.avail < lim.reserve:
			v.hold = hold{WhyMemory, fmt.Sprintf("%s free, %s must stay free", gib(lim.avail), gib(lim.reserve))}
		}
	default:
		v.hold = s.fit(w, lim)
	}
	return v
}

// brokenHold is what waits while the machine's account cannot be used.
func (s *Scheduler) brokenHold() hold {
	return hold{WhyProbe, "the machine's shared account cannot be used, so work starts one at a time: " + firstLine(s.live.shared.broken)}
}

// runsAlone says whether w takes the whole machine, and why.
func (s *Scheduler) runsAlone(w *waiter, lim limits) (bool, string) {
	switch {
	case w.req.Exclusive:
		return true, "runs alone: exclusive"
	case w.milli > s.cpus*1000:
		return true, fmt.Sprintf("runs alone: needs %s, machine has %s", cpuText(w.milli), cpuText(s.cpus*1000))
	case lim.memCeilKnown && w.memory > lim.memCeil:
		return true, fmt.Sprintf("runs alone: needs %s of memory, machine has %s", gib(w.memory), gib(lim.memCeil))
	}
	return dockerAlone(w, lim)
}

// fit is the CPU, memory and Docker conditions for a request that fits the machine.
func (s *Scheduler) fit(w *waiter, lim limits) hold {
	other := s.elsewhere()
	if s.usedMilli+other.milli+w.milli > s.cpus*1000 {
		return hold{WhyQueued, "too few free CPUs"}
	}
	if used := satAdd(s.usedMemory, other.memory); lim.memCeilKnown && satAdd(used, w.memory) > lim.memCeil {
		return hold{WhyMemory, fmt.Sprintf("needs %s, localci holds %s of the %s it may use", gib(w.memory), gib(used), gib(lim.memCeil))}
	}
	if lim.availKnown {
		unused := other.unused // reserved by running work and not used yet
		for _, g := range s.grants {
			unused += satSub(g.memory, g.counted)
		}
		if satAdd(w.memory, lim.reserve, unused) > lim.avail {
			return hold{WhyMemory, fmt.Sprintf("needs %s, %s is free less %s kept back and %s that running work has yet to use",
				gib(w.memory), gib(lim.avail), gib(lim.reserve), gib(unused))}
		}
	}
	return s.dockerHold(w, lim, satAdd(s.usedDocker, other.docker))
}

// cut makes a request that runs alone hold what the machine has, no more. The caller holds mu.
func (s *Scheduler) cut(w *waiter, lim limits) {
	if w.req.Exclusive {
		w.milli, w.memory, w.docker = s.cpus*1000, s.memory, 0
		if lim.memCeilKnown {
			w.memory = lim.memCeil
		}
		return
	}
	w.milli = min(w.milli, s.cpus*1000)
	if lim.memCeilKnown {
		w.memory = min(w.memory, lim.memCeil)
	}
	if lim.dockerOK {
		w.docker = min(w.docker, lim.dockerCeil)
	}
}

func gib(n uint64) string { return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30)) }

func cpuText(milli int) string {
	if milli%1000 == 0 {
		return fmt.Sprintf("%d CPUs", milli/1000)
	}
	return fmt.Sprintf("%.1f CPUs", float64(milli)/1000)
}
