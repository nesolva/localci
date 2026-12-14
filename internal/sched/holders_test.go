package sched

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nesolva/localci/internal/machine"
	"github.com/nesolva/localci/internal/machine/state"
)

// Listing while another holds the account's guard waits for it, and no longer than its caller does: then it is an
// error, not an empty list.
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
	if got, err := s.Others(gone); got != nil || err == nil {
		t.Errorf("caller gone: %+v, %v", got, err)
	}
	listed := make(chan []Holder, 1)
	go func() {
		got, err := s.Others(t.Context())
		if err != nil {
			t.Error(err)
		}
		listed <- got
	}()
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

// An account that cannot be used is an error too: an empty list would say that nobody else is there.
func TestOthersSaysAnUnusableAccount(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	clock := machine.NewFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	s := New(4, 8<<30).WithMachine(machine.NewFake(clock, machine.Sample{}), clock,
		WithShared(state.Open(filepath.Join(file, "machine")), nil))
	if got, err := s.Others(t.Context()); got != nil || err == nil || !strings.Contains(err.Error(), "cannot be used") {
		t.Errorf("listed %+v, %v", got, err)
	}
}
