package server

import (
	"bytes"
	"context"
	"log"
	"testing"
	"time"

	"github.com/nesolva/localci/internal/machine"
	"github.com/nesolva/localci/internal/machine/state"
	"github.com/nesolva/localci/internal/sched"
)

// The lines of two serves of one machine count each other: what one holds, the other does not hand out.
func TestTwoServesShareTheMachine(t *testing.T) {
	dir := t.TempDir()
	serve := func(clock *machine.FakeClock) *sched.Scheduler {
		return newScheduler(t.Context(), gateConfig("on"),
			Options{Probe: busyMachine(clock, 1), Clock: clock, Log: log.New(&bytes.Buffer{}, "", 0), Shared: state.Open(dir)})
	}
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	other := machine.NewFakeClock(start)
	a, b := serve(machine.NewFakeClock(start)), serve(other)
	all := sched.Cost{CPUs: a.Capacity().CPUs}
	release, err := a.Admit(t.Context(), all)
	if err != nil {
		t.Fatal(err)
	}
	second := make(chan func(), 1)
	go func() {
		r, err := b.Admit(t.Context(), sched.Cost{CPUs: 1})
		if err != nil {
			t.Error(err)
		}
		second <- r
	}()
	untilQueued(t, b, 1)
	release()
	// Nothing tells the second one: it sees it the next time it looks, a second later.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := other.AwaitTimers(ctx, 1); err != nil {
		t.Fatal("the second serve has no timer set, though work waits")
	}
	other.Advance(time.Second)
	select {
	case r := <-second:
		r()
	case <-time.After(5 * time.Second):
		t.Fatalf("not admitted once the first one gave back; line: %+v", b.Stats().Queue)
	}
}
