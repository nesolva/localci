//go:build unix

package state_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/nesolva/localci/internal/machine"
	"github.com/nesolva/localci/internal/machine/state"
	"github.com/nesolva/localci/internal/sched"
)

// local is a localci inside the test: a scheduler on a fake machine and a fake clock, with what it logged.
type local struct {
	t     *testing.T
	clock *machine.FakeClock
	probe *machine.Fake
	s     *sched.Scheduler

	mu  sync.Mutex
	log []string
}

func newLocal(t *testing.T, account *state.Account, opts ...sched.MachineOption) *local {
	t.Helper()
	clock := machine.NewFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	l := &local{t: t, clock: clock, probe: machine.NewFake(clock, calm())}
	opts = append(opts, sched.WithShared(account, func(format string, args ...any) {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.log = append(l.log, fmt.Sprintf(format, args...))
	}))
	l.s = sched.New(16, 0).WithMachine(l.probe, clock, opts...)
	return l
}

func (l *local) logged() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.log, "\n")
}

func (l *local) start(cpus int, mem uint64) <-chan *sched.Grant {
	ch := make(chan *sched.Grant, 1)
	go func() {
		g, err := l.s.AdmitGrant(context.Background(), sched.Request{Cost: sched.Cost{CPUs: cpus, Memory: mem}})
		if err != nil {
			l.t.Error(err)
		}
		ch <- g
	}()
	return ch
}

func (l *local) admitted(ch <-chan *sched.Grant) *sched.Grant {
	l.t.Helper()
	select {
	case g := <-ch:
		return g
	case <-time.After(2 * time.Second):
		l.t.Fatalf("not admitted; line: %+v", l.s.Stats().Queue)
		return nil
	}
}

// held returns once the head of the line waits for something, and says for what.
func (l *local) held(ch <-chan *sched.Grant) sched.Waiter {
	l.t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		select {
		case <-ch:
			l.t.Fatal("admitted, want it waiting")
		default:
		}
		if q := l.s.Stats().Queue; len(q) > 0 && q[0].Detail != "" {
			return q[0]
		}
		if time.Now().After(deadline) {
			l.t.Fatalf("no reason for the wait; line: %+v", l.s.Stats().Queue)
		}
		runtime.Gosched()
	}
}

// tick passes one second: the scheduler's loop looks at its line again.
func (l *local) tick() {
	l.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := l.clock.AwaitTimers(ctx, 1); err != nil {
		l.t.Fatal("no timer is set though work runs or waits")
	}
	l.clock.Advance(time.Second)
	if err := l.clock.AwaitTimers(ctx, 1); err != nil {
		l.t.Fatal("no timer is set though work runs or waits")
	}
}

// oneAtATime expects what an account that cannot be used must give: one piece of work, then a wait that says why.
func oneAtATime(t *testing.T, l *local) {
	t.Helper()
	first := l.admitted(l.start(1, 0))
	second := l.start(1, 0)
	w := l.held(second)
	if w.Why != sched.WhyProbe || !strings.Contains(w.Detail, "shared account") {
		t.Fatalf("waits %+v, want the shared account named", w)
	}
	// Said once, not at every look: each failed write names a new file.
	for range 3 {
		l.tick()
	}
	if n := strings.Count(l.logged(), "shared account"); n != 1 {
		t.Fatalf("log = %q, want it to say once that the account cannot be used", l.logged())
	}
	first.Release()
	l.admitted(second).Release()
}

func TestDegradeDirectoryCannotBeMade(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	oneAtATime(t, newLocal(t, state.Open(filepath.Join(file, "machine"))))
}

func TestDegradeReadOnlyDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes to a read-only directory")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "machine.lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o700) })
	oneAtATime(t, newLocal(t, state.Open(dir)))
}

func TestDegradeFullDisk(t *testing.T) {
	dir := t.TempDir()
	account := state.Open(dir)
	account.FailWrites(syscall.ENOSPC)
	oneAtATime(t, newLocal(t, account))
	if left := entries(t, dir); len(left) != 0 {
		t.Fatalf("half-written entries left behind: %v", left)
	}
}

// With the gate on warn nothing waits, and it is still said that the other localci cannot be counted.
func TestDegradeWarnAdmitsAndSays(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	l := newLocal(t, state.Open(filepath.Join(file, "machine")), sched.WithMode(sched.ModeWarn))
	a := l.admitted(l.start(1, 0))
	b := l.admitted(l.start(1, 0))
	a.Release()
	b.Release()
	if !strings.Contains(l.logged(), "shared account") {
		t.Fatalf("log = %q, want it to say the account cannot be used", l.logged())
	}
}

// hold writes an entry and locks it, as its live owner would, and returns what gives the lock up.
func hold(t *testing.T, path, content string) func() {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return func() { f.Close() }
}

const whole = `{"label":"x","cost":{"milli_cpus":0,"memory":0,"docker":0},"observed":0,"alone":false}`

// An entry of a live owner that cannot be read counts as the whole machine: nothing starts, it says which entry, and
// the file stays. Once its owner is gone it is removed.
func TestDegradeUnreadableEntry(t *testing.T) {
	for name, c := range map[string]struct{ file, content string }{
		"garbage":          {"r-bad", "not json"},
		"truncated":        {"r-bad", whole[:20]},
		"empty object":     {"r-bad", "{}"},
		"null":             {"r-bad", "null"},
		"no cost":          {"r-bad", `{"label":"x","observed":0,"alone":false}`},
		"unknown field":    {"r-bad", strings.Replace(whole, `"label"`, `"extra":1,"label"`, 1)},
		"negative cpus":    {"r-bad", strings.Replace(whole, `"milli_cpus":0`, `"milli_cpus":-1000`, 1)},
		"two documents":    {"r-bad", whole + whole},
		"huge":             {"r-bad", whole + strings.Repeat(" ", 1<<20)},
		"ticket":           {"t-00000000000000000001", "not json"},
		"ticket, no order": {"t-first", `{"label":"x"}`},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, c.file)
			drop := hold(t, path, c.content)
			l := newLocal(t, state.Open(dir))
			ch := l.start(1, 0)
			w := l.held(ch)
			if !strings.Contains(w.Detail, c.file) {
				t.Fatalf("waits %+v, want the entry %s named", w, c.file)
			}
			l.tick()
			l.held(ch)
			if _, err := os.Stat(path); err != nil {
				t.Fatalf("the entry of a live owner was removed: %v", err)
			}
			drop()
			l.tick()
			l.admitted(ch).Release()
			if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("the entry of a dead owner is still there: %v", err)
			}
		})
	}
}

// An entry that cannot even be opened cannot be told alive or dead: it counts, and stays.
func TestDegradeEntryThatCannotBeOpened(t *testing.T) {
	for name, make := range map[string]func(path string) error{
		"no permission": func(path string) error { return os.WriteFile(path, []byte(whole), 0) },
		"a directory":   func(path string) error { return os.Mkdir(path, 0o700) },
		"a link":        func(path string) error { return os.Symlink("/nowhere", path) },
	} {
		t.Run(name, func(t *testing.T) {
			if name == "no permission" && os.Geteuid() == 0 {
				t.Skip("root opens everything")
			}
			dir := t.TempDir()
			path := filepath.Join(dir, "r-bad")
			if err := make(path); err != nil {
				t.Fatal(err)
			}
			l := newLocal(t, state.Open(dir))
			ch := l.start(1, 0)
			if w := l.held(ch); !strings.Contains(w.Detail, "r-bad") {
				t.Fatalf("waits %+v, want the entry named", w)
			}
			if _, err := os.Lstat(path); err != nil {
				t.Fatalf("removed: %v", err)
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			l.tick()
			l.admitted(ch).Release()
		})
	}
}

// The directory can be swept away under a running localci: what it holds is put back.
func TestDegradeDirectoryRemovedWhileHolding(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "machine")
	a := newLocal(t, state.Open(dir))
	g := a.admitted(a.start(16, 0))
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		a.tick()
	}
	b := newLocal(t, state.Open(dir))
	ch := b.start(1, 0)
	b.held(ch)
	g.Release()
	b.tick()
	b.admitted(ch).Release()
}

// Memory another has used counts as used only from a reading that was made after it was said: the reading in use may
// not have seen it.
func TestTwoUseOfAnotherCountsFromTheNextReading(t *testing.T) {
	dir := t.TempDir()
	a, b := newLocal(t, state.Open(dir)), newLocal(t, state.Open(dir))
	g := a.admitted(a.start(1, 6*gib))
	ch := b.start(1, 4*gib) // 4, plus 2 kept back, plus 6 a has yet to use: more than the 11 free
	b.held(ch)
	if mem, _ := b.s.Room(nil); mem != machine.Known(uint64(3*gib)) {
		t.Fatalf("room = %v, want 11 less 2 kept back and 6 another has yet to use", mem)
	}
	g.Observe(6 * gib)
	b.tick() // the same reading, which may not include it
	b.held(ch)
	for range 2 {
		b.tick()
	}
	b.admitted(ch).Release()
	g.Release()
}

// A localci that cannot write its own reservation is not the only one on the machine: with others holding, it waits.
func TestDegradeFullDiskWaitsForWhatOthersHold(t *testing.T) {
	dir := t.TempDir()
	a := newLocal(t, state.Open(dir))
	g := a.admitted(a.start(10, 0))
	account := state.Open(dir)
	account.FailWrites(syscall.ENOSPC)
	b := newLocal(t, account)
	ch := b.start(6, 0) // it fits beside the 10, and nobody would see it
	if w := b.held(ch); w.Why != sched.WhyProbe || !strings.Contains(w.Detail, "shared account") {
		t.Fatalf("waits %+v, want the shared account named", w)
	}
	g.Release()
	b.tick()
	b.admitted(ch).Release()
}

// The directory can be replaced between opening the guard and locking it: the lock must be on the file that is there,
// or two are inside at once.
func TestDegradeGuardReplacedWhileBeingTaken(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "machine")
	a, b := state.Open(dir), state.Open(dir)
	var theirs *state.Tx
	a.BeforeLock(func() {
		if theirs != nil {
			return
		}
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
		var err error
		if theirs, err = b.Begin(); err != nil {
			t.Fatal(err)
		}
	})
	mine, err := a.Begin()
	if !errors.Is(err, state.ErrBusy) {
		t.Fatalf("Begin = %v, %v while another holds the guard that is there; want ErrBusy", mine, err)
	}
	theirs.End()
}

// Linux over NFS takes an exclusive lock only on a descriptor open for writing: an entry of a dead owner is still
// told apart there, and removed.
func TestDegradeDeadEntryWhereLocksNeedWriting(t *testing.T) {
	t.Cleanup(state.LocksNeedWriting())
	dir := t.TempDir()
	path := filepath.Join(dir, "r-dead")
	if err := os.WriteFile(path, []byte(whole), 0o600); err != nil {
		t.Fatal(err)
	}
	l := newLocal(t, state.Open(dir))
	l.admitted(l.start(1, 0)).Release()
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the entry of a dead owner is still there: %v", err)
	}
}
