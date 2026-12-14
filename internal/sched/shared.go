package sched

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nesolva/localci/internal/machine"
	"github.com/nesolva/localci/internal/machine/state"
)

// Sharing the machine. A scheduler given the machine's account (WithShared) counts what every other localci on the
// machine has reserved in each condition, waits in one line with them, and writes what it holds for them to count.
// Every method here but retry expects the caller to hold mu, which also makes the account safe to use.
//
// The account binds where the gate does: with ModeWarn the scheduler writes what it holds and says what the others'
// would have made it wait for, and it takes no place in the line; with ModeOff there is no account.

// WithShared shares the machine's capacity with every other localci on it, through account, which no other scheduler
// may use; nil shares nothing. logf, which may be nil, is told when the account stops being usable.
func WithShared(account *state.Account, logf func(format string, args ...any)) MachineOption {
	return func(m *live) {
		if account == nil {
			return
		}
		if logf == nil {
			logf = func(string, ...any) {}
		}
		m.shared = &machineShare{account: account, logf: logf, view: state.View{First: state.NoTicket}}
	}
}

// LastSeen is what every other localci on the machine held when the account was last looked at; nil without an account.
func (s *Scheduler) LastSeen() []state.Entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.live == nil || s.live.shared == nil {
		return nil
	}
	return slices.Clone(s.live.shared.view.Others)
}

type machineShare struct {
	account *state.Account
	logf    func(format string, args ...any)

	view state.View // what the others held at the last look
	// What the others have been seen to use counts from the next reading on, as for a grant of our own (see
	// Grant.Observe): pending is what they had said when the reading in progress began, counted what the last
	// reading includes.
	pending, counted map[string]uint64

	broken   error  // the account could not be read or written at the last look
	said     string // what is wrong with the account, as last logged
	retrying bool   // a goroutine waits for the guard
	// freed closes once the guard has been free; nil while nobody who only lists the account waits for it.
	freed chan struct{}
}

// elsewhere is what the others hold, summed.
type elsewhere struct {
	holders        int
	milli          int
	memory, docker uint64
	unused         uint64 // memory reserved and not used yet, by what the last reading includes
	alone          bool
	unreadable     error // an entry that cannot be read: it counts as the whole machine
}

func (s *Scheduler) elsewhere() elsewhere {
	var o elsewhere
	if s.live == nil || s.live.shared == nil {
		return o
	}
	sh := s.live.shared
	for _, e := range sh.view.Others {
		o.holders++
		if e.Problem != nil {
			o.alone, o.unreadable = true, e.Problem
			continue
		}
		o.milli += e.Cost.MilliCPUs
		o.memory = satAdd(o.memory, e.Cost.Memory)
		o.docker = satAdd(o.docker, e.Cost.Docker)
		o.unused = satAdd(o.unused, satSub(e.Cost.Memory, min(sh.counted[e.ID], e.Observed)))
		o.alone = o.alone || e.Alone
	}
	return o
}

// look takes the guard, reads what the others hold and writes what this scheduler holds. busy means another has the
// guard: nothing is known to have changed, and the line is looked at again as soon as it is free. A nil transaction
// otherwise means that the account cannot be used.
func (s *Scheduler) look() (tx *state.Tx, busy bool) {
	sh := s.live.shared
	tx, err := sh.account.Begin()
	if errors.Is(err, state.ErrBusy) {
		s.retry()
		return nil, true
	}
	sh.broken, sh.view = nil, state.View{First: state.NoTicket}
	if err != nil {
		sh.broken = err
		return nil, false
	}
	if sh.view, err = tx.View(); err != nil {
		sh.broken = err
	}
	for _, g := range s.grants {
		s.book(tx, g)
	}
	// One that loses its place takes another when the look ends, and so does everyone behind it: with an older place
	// than the head's, they would hold back others that the head waits for.
	lost := false
	for _, w := range s.queue {
		if w.ticket != nil && (lost || tx.Keep(w.ticket) != nil) {
			lost = true
			w.ticket.Release()
			w.ticket = nil
		}
	}
	return tx, false
}

// book writes what a grant holds, or is about to.
func (s *Scheduler) book(tx *state.Tx, w *waiter) {
	r := state.Reservation{Label: w.req.Label, Observed: w.observed, Alone: w.holdsAll,
		Cost: state.Cost{MilliCPUs: w.milli, Memory: w.memory, Docker: w.docker}}
	var err error
	if w.booked != nil {
		err = tx.Update(w.booked, r)
	} else {
		w.booked, err = tx.Reserve(r)
	}
	if err != nil {
		s.live.shared.broken = err
	}
}

// written waits, in warn, for the reservation of work just admitted to be in the account when another had the guard at
// that moment: the commands the work starts are told its name (Grant.ID), and a lease in one that was not would wait
// for its own run. An account that stays held is waited for warnGrace at most; the reservation is then written when
// the guard is free. It is called without mu.
func (s *Scheduler) written(ctx context.Context, w *waiter) {
	if s.live == nil || s.live.shared == nil || s.gating() {
		return // in on, nothing starts before it is written
	}
	sh := s.live.shared
	var grace <-chan time.Time
	for {
		s.mu.Lock()
		if w.booked != nil {
			s.mu.Unlock()
			return
		}
		tx, err := sh.account.Begin()
		if err == nil {
			s.book(tx, w)
			tx.End()
		}
		if !errors.Is(err, state.ErrBusy) {
			s.mu.Unlock()
			return
		}
		freed := sh.whenFree(s)
		s.mu.Unlock()
		if grace == nil {
			c, stop := machine.NewTimer(s.live.clock, warnGrace)
			defer stop()
			grace = c
		}
		select {
		case <-freed:
		case <-grace:
			return
		case <-ctx.Done():
			return
		}
	}
}

// publish writes what the grants hold now, when the guard is free; the next look does it otherwise.
func (s *Scheduler) publish(w *waiter) {
	if s.live == nil || s.live.shared == nil || w.booked == nil {
		return
	}
	if tx, err := s.live.shared.account.Begin(); err == nil {
		s.book(tx, w)
		tx.End()
	}
}

// settle gives everyone who goes on waiting a place in the machine's line, in their own order, says what is wrong with
// the account and gives the guard back.
func (s *Scheduler) settle(tx *state.Tx) {
	sh := s.live.shared
	if tx != nil {
		for _, w := range s.queue {
			if !s.gating() || w.ticket != nil {
				continue
			}
			var err error
			if w.ticket, err = tx.Queue(w.req.Label); err != nil {
				sh.broken = err
				break
			}
		}
		tx.End()
	}
	// Once for as long as it lasts: a failed write names another file every time.
	var what, text string
	if sh.broken != nil {
		effect := "so capacity.gate warn does not count other localci"
		if s.gating() {
			effect = "so work starts one at a time"
		}
		what, text = "broken", fmt.Sprintf("the machine's shared account cannot be used, %s: %s", effect, firstLine(sh.broken))
	} else if o := s.elsewhere(); o.unreadable != nil {
		text = unreadableText(o.unreadable)
		what = text
	}
	if what != "" && what != sh.said {
		sh.logf("%s", text)
	}
	sh.said = what
}

// retry looks at the line again once the guard has been free.
func (s *Scheduler) retry() {
	sh := s.live.shared
	if sh.retrying {
		return
	}
	sh.retrying = true
	go func() {
		sh.account.Wait()
		s.mu.Lock()
		sh.retrying = false
		s.mu.Unlock()
		s.pump(false)
	}()
}

// turn is what the machine's line says about w, the head of this scheduler's.
func (s *Scheduler) turn(w *waiter, busy bool) hold {
	if s.live.shared == nil {
		return hold{}
	}
	if busy {
		return hold{WhyQueued, "waiting for another localci on this machine to finish with the shared account"}
	}
	first := s.live.shared.view.First
	// One with no place yet asked after all who have one.
	if first == state.NoTicket || (w.ticket != nil && w.ticket.Seq < first) {
		return hold{}
	}
	return hold{WhyQueued, "behind another localci on this machine that asked first"}
}

// snapshot notes what the others say they use, as a reading begins.
func (s *Scheduler) snapshot() {
	sh := s.live.shared
	if tx, err := sh.account.Begin(); err == nil {
		if v, err := tx.View(); err == nil {
			sh.view = v
		}
		tx.End()
	}
	sh.pending = map[string]uint64{}
	for _, e := range sh.view.Others {
		sh.pending[e.ID] = e.Observed
	}
}

func unreadableText(err error) string {
	return "an entry of the machine's shared account cannot be read, so it counts as the whole machine: " + firstLine(err)
}

func firstLine(err error) string {
	first, _, _ := strings.Cut(err.Error(), "\n")
	return first
}
