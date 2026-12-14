package server

import (
	"bytes"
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
	serve := func() *sched.Scheduler {
		clock := machine.NewFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
		return newScheduler(t.Context(), gateConfig("on"),
			Options{Probe: busyMachine(clock, 1), Clock: clock, Log: log.New(&bytes.Buffer{}, "", 0), Shared: state.Open(dir)})
	}
	a, b := serve(), serve()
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
	select {
	case r := <-second:
		r()
	case <-time.After(5 * time.Second):
		t.Fatalf("not admitted once the first one gave back; line: %+v", b.Stats().Queue)
	}
}
