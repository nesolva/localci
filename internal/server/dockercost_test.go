package server

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/nesolva/localci/internal/capacity"
	"github.com/nesolva/localci/internal/checks"
	"github.com/nesolva/localci/internal/machine"
	"github.com/nesolva/localci/internal/sched"
)

// Checks that start containers take their share of the Docker VM, so three of them that together exceed it do not start
// together: the third waits, says it is Docker it waits for, and the queue calls it by its run's id. A check that
// stays on the host asks for no Docker and starts at once.
func TestDockerCostOfChecksHoldsASuiteBack(t *testing.T) {
	clock := machine.NewFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	fake := machine.NewFake(clock, machine.Sample{
		Load1:        machine.Known(0.1),
		MemTotal:     machine.Known(uint64(64 << 30)),
		MemAvailable: machine.Known(uint64(60 << 30)),
	})
	// A 5 GiB VM, empty: two checks of 2 GiB leave less than a third one needs.
	fake.Set(func(s *machine.Sample) {
		s.Docker, s.DockerTotal, s.DockerUsed, s.DockerLocalci = machine.DockerOK, machine.Known(uint64(5<<30)), machine.Known(uint64(0)), machine.Known(uint64(0))
	})
	s := sched.New(16, 0).WithMachine(fake, clock)
	a := checkAdmitter{s: s}
	container := checks.Cost{CPU: 1, Mem: 1 << 30, Docker: capacity.DockerMemPerCheck}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	var held []checks.Grant
	for _, run := range []string{"c1", "c2"} {
		g, err := a.Admit(ctx, run, container)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, g)
	}
	host, err := a.Admit(ctx, "host", checks.Cost{CPU: 1, Mem: 1 << 30})
	if err != nil {
		t.Fatalf("a check without containers waited for the Docker VM: %v", err)
	}
	defer host.Release()

	// The third container check waits, and the queue calls it by its run's id.
	third := make(chan checks.Grant, 1)
	go func() {
		g, err := a.Admit(ctx, "c3", container)
		if err != nil {
			t.Error(err)
		}
		third <- g
	}()
	untilQueued(t, s, 1)
	q := s.Stats().Queue
	if q[0].Label != "c3" || !strings.Contains(q[0].Detail, "Docker") {
		t.Fatalf("queue = %+v, want check c3 waiting on Docker memory", q)
	}
	select {
	case <-third:
		t.Fatal("a third container check started beside two that fill the VM")
	default:
	}

	for _, g := range held {
		g.Release()
	}
	for range 3 { // the line looks again each second
		awaitTimer(t, clock)
		clock.Advance(time.Second)
	}
	select {
	case g := <-third:
		g.Release()
	case <-time.After(2 * time.Second):
		t.Fatalf("the third check never started once the others gave the VM back: %+v", s.Stats())
	}
}

func awaitTimer(t *testing.T, clock *machine.FakeClock) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := clock.AwaitTimers(ctx, 1); err != nil {
		t.Fatal("the scheduler has no timer set, though a request waits")
	}
}
