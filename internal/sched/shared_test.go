package sched

import (
	"testing"
	"time"

	"github.com/nesolva/localci/internal/machine/state"
)

// heldAccount is a scheduler in warn whose account another localci is busy with until free is called.
func heldAccount(t *testing.T) (r *rig, free func()) {
	t.Helper()
	dir := t.TempDir()
	r = newRig(t, 4, WithMode(ModeWarn), WithShared(state.Open(dir), nil))
	other, err := state.Open(dir).Begin()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		other.End()
		waitFor(t, func() bool { // what waits for the account would make its directory again
			r.s.mu.Lock()
			defer r.s.mu.Unlock()
			return !r.s.live.shared.retrying && r.s.live.shared.freed == nil
		})
	})
	return r, other.End
}

// With the gate on warn, work admitted while another localci is busy with the account starts with its reservation
// written, for the commands it starts are told its name.
func TestWarnStartsWithItsReservationWritten(t *testing.T) {
	r, free := heldAccount(t)
	ch := r.start(Request{Cost: Cost{CPUs: 1}})
	waitFor(t, func() bool { return r.s.Stats().Running == 1 })
	select {
	case <-ch:
		t.Fatal("started although its reservation could not be written yet")
	case <-time.After(20 * time.Millisecond): // the clock that limits the wait does not move
	}
	free()
	g := r.admitted(ch)
	defer g.Release()
	if g.ID() == "" {
		t.Error("started with no reservation written, although the account was free again")
	}
}

// In warn an account that another localci keeps holding does not keep work from starting: the reservation is written
// once it is free.
func TestWarnDoesNotWaitForAStuckAccount(t *testing.T) {
	r, free := heldAccount(t)
	ch := r.start(Request{Cost: Cost{CPUs: 1}})
	var g *Grant
	waitFor(t, func() bool {
		r.clock.Advance(warnGrace)
		select {
		case g = <-ch:
			return true
		default:
			return false
		}
	})
	defer g.Release()
	if id := g.ID(); id != "" {
		t.Errorf("named %q while another holds the account", id)
	}
	free()
	waitFor(t, func() bool { return g.ID() != "" })
}
