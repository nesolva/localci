package sched

import (
	"context"
	"errors"

	"github.com/nesolva/localci/internal/machine/state"
)

// Holder is what another localci on this machine holds, or waits in line to hold, as the shared account says.
type Holder struct {
	Label   string     // the other process's own name for its work
	Cost    state.Cost // zero for one that waits
	Alone   bool       // nothing else may run beside it
	Waiting bool
	Ahead   int   // of one that waits: the places in the machine's line before its own
	Problem error // why its entry cannot be read; it then counts as the whole machine
}

var errAccountBusy = errors.New("the shared account is busy")

// Others lists what the other localci on this machine hold and wait for: what runs first, then the line in order. An
// entry whose owner has died is not listed. It holds the account's guard for one read, and waits for the guard
// without keeping this scheduler from admitting. Nil when nothing is shared. An error, which says why in a line, when
// the account cannot be used or is still held by another when ctx is done.
func (s *Scheduler) Others(ctx context.Context) ([]Holder, error) {
	if s.live == nil || s.live.shared == nil {
		return nil, nil
	}
	sh := s.live.shared
	for {
		s.mu.Lock()
		tx, err := sh.account.Begin()
		if errors.Is(err, state.ErrBusy) {
			freed := sh.whenFree(s)
			s.mu.Unlock()
			select {
			case <-freed:
				continue
			case <-ctx.Done():
				return nil, errAccountBusy
			}
		}
		if err != nil {
			s.mu.Unlock()
			return nil, unusableAccount(err)
		}
		v, err := tx.View()
		tx.End()
		var own []uint64 // the places of this scheduler, which the others stand behind too
		for _, w := range s.queue {
			if w.ticket != nil {
				own = append(own, w.ticket.Seq)
			}
		}
		s.mu.Unlock()
		if err != nil {
			return nil, unusableAccount(err)
		}
		return holdersOf(v, own), nil
	}
}

func unusableAccount(err error) error {
	return errors.New("the shared account cannot be used: " + firstLine(err))
}

// whenFree is a channel that closes once the guard has been free. One goroutine waits for it however many ask. The
// caller holds s.mu.
func (sh *machineShare) whenFree(s *Scheduler) <-chan struct{} {
	if sh.freed == nil {
		freed := make(chan struct{})
		sh.freed = freed
		go func() {
			sh.account.Wait()
			s.mu.Lock()
			sh.freed = nil
			s.mu.Unlock()
			close(freed)
		}()
	}
	return sh.freed
}

func holdersOf(v state.View, own []uint64) []Holder {
	var out []Holder
	for _, e := range v.Others {
		out = append(out, Holder{Label: e.Label, Cost: e.Cost, Alone: e.Alone, Problem: e.Problem})
	}
	for i, p := range v.Line {
		ahead := i
		for _, seq := range own {
			if seq < p.Seq {
				ahead++
			}
		}
		out = append(out, Holder{Label: p.Label, Waiting: true, Ahead: ahead})
	}
	return out
}
