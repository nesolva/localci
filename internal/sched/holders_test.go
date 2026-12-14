package sched

import (
	"context"
	"testing"
	"time"

	"github.com/nesolva/localci/internal/machine"
	"github.com/nesolva/localci/internal/machine/state"
)

// Listing while another holds the account's guard waits for it instead of saying nobody is there, and no longer than
// its caller does.
func TestOthersWaitsForABusyAccount(t *testing.T) {
	dir := t.TempDir()
	clock := machine.NewFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	s := New(4, 8<<30).WithMachine(machine.NewFake(clock, machine.Sample{}), clock, WithShared(state.Open(dir), nil))
	tx, err := state.Open(dir).Begin()
	if err != nil {
		t.Fatal(err)
	}
	held, err := tx.Reserve(state.Reservation{Label: "lease"})
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()

	gone, cancel := context.WithCancel(t.Context())
	cancel()
	if got := s.Others(gone); got != nil {
		t.Errorf("caller gone: %+v", got)
	}
	listed := make(chan []Holder, 1)
	go func() { listed <- s.Others(t.Context()) }()
	tx.End()
	select {
	case got := <-listed:
		if len(got) != 1 || got[0].Label != "lease" {
			t.Errorf("listed %+v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("still waiting for a guard that is free")
	}
}
