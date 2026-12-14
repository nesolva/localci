//go:build unix

package state_test

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/nesolva/localci/internal/machine"
	"github.com/nesolva/localci/internal/machine/state"
	"github.com/nesolva/localci/internal/sched"
)

// Two localci with 4 CPUs between them: what they run never adds up to more, and each gets its turn.
func TestTwoProcessesShareOneCapacity(t *testing.T) {
	dir := t.TempDir()
	a, b := spawn(t, dir, 4), spawn(t, dir, 4)
	a.runs("a1", 2, 0)
	b.runs("b1", 2, 0)
	a.send("admit a2 2 0")
	a.waits("a2")
	b.send("admit b2 2 0")
	b.waits("b2")

	b.release("b1")
	a.admitted("a2")
	b.waits("b2")
	a.release("a1")
	b.admitted("b2")

	a.release("a2")
	b.release("b2")
	if left := entries(t, dir); len(left) != 0 {
		t.Fatalf("entries left after everything was given back: %v", left)
	}
}

// Memory that one has reserved and not used yet is memory that the other cannot count on.
func TestTwoProcessesShareTheMemory(t *testing.T) {
	dir := t.TempDir()
	a, b := spawn(t, dir, 16), spawn(t, dir, 16)
	a.runs("a1", 1, 6)
	b.send("admit b1 1 4")
	if l := b.waits("b1"); !strings.Contains(l, "waits memory") {
		t.Fatalf("%q, want it to wait for memory", l)
	}
	a.release("a1")
	b.admitted("b1")
}

// Work that runs alone runs alone on the machine, not only in its own process.
func TestTwoProcessesHonourWorkThatRunsAlone(t *testing.T) {
	dir := t.TempDir()
	a, b := spawn(t, dir, 4), spawn(t, dir, 16)
	a.send("exclusive a1")
	a.admitted("a1")
	b.send("admit b1 1 0") // it would fit b's own 16 CPUs
	if l := b.waits("b1"); !strings.Contains(l, "waits alone") {
		t.Fatalf("%q, want it to wait for what runs alone", l)
	}
	a.release("a1")
	b.admitted("b1")
	a.send("exclusive a2")
	a.waits("a2")
	b.release("b1")
	a.admitted("a2")
}

// kill -9 gives nothing back by itself: the kernel drops the lock, and the next admission takes the capacity.
func TestKillGivesBackWhatTheProcessHeld(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(state.EnvDir, dir)
	holder, ahead := spawn(t, dir, 4), spawn(t, dir, 4)
	holder.runs("h", 4, 0)
	ahead.send("admit q 4 0") // in line before us: its ticket must die with it too
	ahead.waits("q")

	clock := machine.SystemClock
	s := sched.New(4, 0).WithMachine(machine.NewFake(clock, calm()), clock, sched.WithShared(state.Default(), nil))
	admitted := make(chan *sched.Grant, 1)
	go func() {
		g, err := s.AdmitGrant(context.Background(), sched.Request{Cost: sched.Cost{CPUs: 4}})
		if err != nil {
			t.Error(err)
		}
		admitted <- g
	}()

	for _, p := range []*proc{ahead, holder} {
		select {
		case <-admitted:
			t.Fatal("admitted while another process holds the machine")
		default:
		}
		if err := p.cmd.Process.Kill(); err != nil {
			t.Fatal(err)
		}
		p.cmd.Wait()
	}
	start := time.Now()
	select {
	case g := <-admitted:
		t.Logf("admitted %s after the kill", time.Since(start).Round(time.Millisecond))
		g.Release()
	case <-time.After(2 * time.Second):
		t.Fatalf("not admitted 2 s after the kill; line: %+v", s.Stats().Queue)
	}
	if left := entries(t, dir); len(left) != 0 {
		t.Fatalf("entries of the dead left behind: %v", left)
	}
}

// One line for the machine: a big request is not passed by small ones that another process could start now.
func TestFifoAcrossProcesses(t *testing.T) {
	dir := t.TempDir()
	a, b, c := spawn(t, dir, 4), spawn(t, dir, 4), spawn(t, dir, 4)
	a.runs("small", 2, 0)
	b.send("admit big 4 0")
	b.waits("big")
	c.send("admit later 1 0") // 3 of 4: it fits, and it must not start
	if l := c.waits("later"); !strings.Contains(l, "asked first") {
		t.Fatalf("%q, want it behind the one that asked first", l)
	}
	a.release("small")
	b.admitted("big")
	c.waits("later")
	b.release("big")
	c.admitted("later")
}

// A request that gives up leaves the machine's line too.
func TestFifoCancelledRequestLeavesTheLine(t *testing.T) {
	dir := t.TempDir()
	a, b, c := spawn(t, dir, 4), spawn(t, dir, 4), spawn(t, dir, 4)
	a.runs("small", 2, 0)
	b.send("admit big 4 0")
	b.waits("big")
	c.send("admit later 1 0")
	c.waits("later")
	b.send("cancel big")
	c.admitted("later")
}

// LOCALCI_MACHINE_DIR replaces the user's cache directory: nothing is written there.
func TestNothingIsWrittenOutsideTheMachineDir(t *testing.T) {
	home := t.TempDir()
	dir := t.TempDir()
	t.Setenv("HOME", home)
	a := spawn(t, dir, 4)
	a.runs("x", 1, 0)
	a.release("x")
	if des, err := os.ReadDir(home); err != nil || len(des) != 0 {
		t.Fatalf("HOME = %v, %v; want it empty", des, err)
	}
}
