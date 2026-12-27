package suite

import (
	"context"
	"os"
	osexec "os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/nesolva/localci/internal/event"
	"github.com/nesolva/localci/internal/exec"
	"github.com/nesolva/localci/internal/machine"
	"github.com/nesolva/localci/internal/sched"
	"github.com/nesolva/localci/internal/store"
)

type tellings struct{ got []uint64 }

func (o *tellings) Observe(rss uint64) { o.got = append(o.got, rss) }
func (o *tellings) last() uint64       { return o.got[len(o.got)-1] }

func kb(mib int64) exec.Sample { return exec.Sample{RSSKB: mib << 10} }

// The trees of one run are added up, each counted as it is now (not at its peak), and one that has ended counts for
// nothing from then on.
func TestObserveSumAddsTreesAndDropsFinished(t *testing.T) {
	var m memWatch
	o := &tellings{}
	m.hold(o)
	svc, tests := m.source(), m.source()
	m.onSample(svc)(kb(300))
	m.onSample(tests)(kb(500))
	if got := o.last(); got != 800<<20 {
		t.Fatalf("two trees = %d, want 800 MiB", got)
	}
	m.onSample(tests)(kb(100)) // the test command shrank: its peak no longer counts
	if got := o.last(); got != 400<<20 {
		t.Fatalf("after one shrank = %d, want 400 MiB", got)
	}
	m.drop(svc) // the service ended
	if got := o.last(); got != 100<<20 {
		t.Fatalf("after one ended = %d, want 100 MiB", got)
	}
	m.drop(tests)
	m.drop(tests) // ending twice is harmless
	if got := o.last(); got != 0 {
		t.Fatalf("with nothing running = %d, want 0", got)
	}
	m.onSample(tests)(kb(900)) // a sample that was already on its way when the process ended
	if got := o.last(); got != 0 {
		t.Fatalf("a late sample brought an ended tree back: %d, want 0", got)
	}
}

// What a run has materialized is not held back from the others: before its first sample the second request waits for
// the memory the first still has to take; once the sample says the first holds it, the second fits.
func TestObserveFreesWhatARunHasMaterialized(t *testing.T) {
	clock := machine.NewFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	probe := machine.NewFake(clock, machine.Sample{
		Load1:        machine.Known(1.0),
		MemTotal:     machine.Known(uint64(16 * gib)),
		MemAvailable: machine.Known(uint64(12 * gib)),
	})
	s := sched.New(8, 0).WithMachine(probe, clock)
	pass := func(d time.Duration) {
		for ; d > 0; d -= time.Second {
			awaitTimer(t, clock)
			clock.Advance(time.Second)
			awaitTimer(t, clock)
		}
	}
	admit := func(label string) <-chan *sched.Grant {
		ch := make(chan *sched.Grant, 1)
		go func() {
			g, err := s.AdmitGrant(context.Background(), sched.Request{Cost: sched.Cost{CPUs: 1, Memory: 4 * gib}, Label: label})
			if err != nil {
				t.Error(err)
			}
			ch <- g
		}()
		return ch
	}
	first := <-admit("first")
	var m memWatch
	release := m.track(first)
	defer release()
	// The first has taken its 4 GiB: the machine says so, and localci has not yet told it was the first's.
	probe.Set(func(s *machine.Sample) { s.MemAvailable = machine.Known(uint64(8 * gib)) })
	pass(3 * time.Second)

	second := admit("second")
	waitFor(t, "the second to wait for memory", func() bool {
		q := s.Stats().Queue
		return len(q) == 1 && q[0].Why == sched.WhyMemory
	})
	pass(3 * time.Second)
	select {
	case <-second:
		t.Fatal("the second started before the first had been seen to hold its memory")
	default:
	}

	m.onSample(m.source())(kb(4 << 10)) // the first sample: its tree holds 4 GiB
	pass(3 * time.Second)
	select {
	case g := <-second:
		g.Release()
	case <-time.After(2 * time.Second):
		t.Fatalf("the second still waits: %+v", s.Stats().Queue)
	}
}

// A run that holds several grants is seen as a whole: what it uses counts against what each of them reserved, so
// memory it has materialized is not held back a second time.
func TestObserveOfSeveralGrantsHoldsBackOnlyWhatTheyHaveNotUsed(t *testing.T) {
	clock := machine.NewFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	probe := machine.NewFake(clock, machine.Sample{
		Load1:        machine.Known(1.0),
		MemTotal:     machine.Known(uint64(16 * gib)),
		MemAvailable: machine.Known(uint64(12 * gib)),
	})
	s := sched.New(8, 0).WithMachine(probe, clock)
	four := sched.Request{Cost: sched.Cost{CPUs: 1, Memory: 4 * gib}}
	base, err := s.AdmitGrant(t.Context(), four)
	if err != nil {
		t.Fatal(err)
	}
	defer base.Release()
	extra, _ := s.Try(four)
	if extra == nil {
		t.Fatalf("no second grant: %+v", s.Stats())
	}
	defer extra.Release()
	var m memWatch
	m.hold(sched.Grants{base, extra})
	defer m.hold(nil)

	// Both have taken their 4 GiB, so 4 GiB is free, of which 2 GiB must stay so.
	probe.Set(func(s *machine.Sample) { s.MemAvailable = machine.Known(uint64(4 * gib)) })
	m.onSample(m.source())(kb(8 << 10))
	for range 3 {
		awaitTimer(t, clock)
		clock.Advance(time.Second)
		awaitTimer(t, clock)
	}
	next, stale := s.Try(sched.Request{Cost: sched.Cost{CPUs: 1, Memory: 2 * gib}})
	if next == nil {
		t.Fatalf("the next lane does not fit (stale %v): %+v", stale, s.Stats())
	}
	next.Release()
}

func awaitTimer(t *testing.T, clock *machine.FakeClock) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := clock.AwaitTimers(ctx, 1); err != nil {
		t.Fatal("the scheduler has no timer set, though a request waits")
	}
}

// Giving the grant back ends the observation, and does it once however often it is asked: a sample that arrives
// after (a service still stopping) tells nobody anything.
func TestReleaseEndsObservationAndGivesTheGrantBackOnce(t *testing.T) {
	s := sched.New(2, 0)
	g, err := s.AdmitGrant(t.Context(), sched.Request{Cost: sched.Cost{CPUs: 1}})
	if err != nil {
		t.Fatal(err)
	}
	var m memWatch
	release := m.track(g)
	src := m.source()
	m.onSample(src)(kb(10))
	release()
	release()
	if st := s.Stats(); st.Running != 0 || st.UsedCPUs != 0 {
		t.Fatalf("after release: %+v", st)
	}
	spy := &tellings{}
	m.hold(spy)
	m.hold(nil)
	m.onSample(src)(kb(20)) // late
	m.drop(src)
	if len(spy.got) != 1 { // the one report hold(spy) makes of what is running, none after hold(nil)
		t.Fatalf("a released run still reports: %v", spy.got)
	}
}

// The sample callback only adds numbers: it starts no process (the `ps` that makes the sample is the one the
// sampler already runs every period).
func TestObserveNoNewPs(t *testing.T) {
	bin, marker := t.TempDir(), filepath.Join(t.TempDir(), "ps.called")
	if err := os.WriteFile(filepath.Join(bin, "ps"), []byte("#!/bin/sh\necho called >> "+marker+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	var m memWatch
	o := &tellings{}
	m.hold(o)
	src := m.source()
	for range 3 {
		m.onSample(src)(kb(50))
	}
	m.drop(src)
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the sample callback ran ps")
	}
	if len(o.got) == 0 {
		t.Fatal("nothing was observed")
	}
}

// heard records what a shard's observer is told and, on the first size above zero, lets the test command end.
type heard struct {
	tellings
	once sync.Once
	seen func()
}

func (h *heard) Observe(rss uint64) {
	h.tellings.Observe(rss)
	if rss > 0 {
		h.once.Do(h.seen)
	}
}

// A worker's shard tells its observer what it holds, from the samples already taken: the test command's process tree,
// and the services of its stack.
func TestRunShardTellsItsObserver(t *testing.T) {
	// What is observed blocks on a pipe until the observer has heard from it.
	t.Run("test command", func(t *testing.T) {
		told := observeShard(t, func(pipe string) map[string]any {
			return map[string]any{"repos": []any{"acme/web"}, "test": map[string]any{"repo": "acme/web", "list": "true",
				"run": "cat '" + pipe + "'"}}
		})
		if told.last() != 0 {
			t.Fatalf("told %v, want nothing at the end", told.got)
		}
	})
	t.Run("stack service", func(t *testing.T) {
		observeShard(t, func(pipe string) map[string]any {
			// Ready once it was heard, then it stays up: nobody writes to the pipe a second time.
			return map[string]any{"repos": []any{"acme/web"}, "test": map[string]any{"repo": "acme/web", "list": "true", "run": "true"},
				"stack": []any{map[string]any{"name": "api", "repo": "acme/web", "run": "cat '" + pipe + "'; echo; cat '" + pipe + "'",
					"ready": map[string]any{"log": "seen", "timeout": "10s"}}}}
		})
	})
}

// observeShard runs a shard of the suite that config gives and returns what its observer was told. The pipe passed to
// config can be read to its end once the observer has heard of a size above zero.
func observeShard(t *testing.T, config func(pipe string) map[string]any) *heard {
	t.Helper()
	pipe := filepath.Join(t.TempDir(), "seen")
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Fatal(err)
	}
	o := &heard{seen: func() { os.WriteFile(pipe, []byte("seen"), 0o600) }}
	runWorkerShard(t, WithMemoryObserver(context.Background(), o), RemoteJob{}, config(pipe))
	if !slices.ContainsFunc(o.got, func(n uint64) bool { return n > 0 }) {
		t.Fatalf("told %v, want a running tree's size", o.got)
	}
	return o
}

// runWorkerShard runs shard 1 of a suite with this config on a worker of its own, at the only commit of a new repository,
// and expects it to end well. The job says the rest.
func runWorkerShard(t *testing.T, ctx context.Context, job RemoteJob, config map[string]any) {
	t.Helper()
	src := t.TempDir()
	git(t, src, "init", "-q", "-b", "main")
	git(t, src, "commit", "-q", "--allow-empty", "-m", "one")
	sha, err := osexec.Command("git", "-C", src, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	data := t.TempDir()
	st, err := store.Open(filepath.Join(data, "store.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	w, err := NewWorkerRunner(Deps{Store: st, Log: event.NewLog(st, event.NewBus()), Sched: sched.New(1, 0), DataDir: data,
		RepoURL: func(string) string { return src }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(w.Close)

	job.Run, job.Suite, job.Shard, job.Gen, job.Config = "r1", "e2e", 1, 1, config
	job.Heads = []RemoteHead{{Repo: "acme/web", SHA: strings.TrimSpace(string(sha))}}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	res, err := w.RunShard(ctx, job, discard{})
	if err != nil || res.Error != "" || res.ExitCode != 0 {
		t.Fatalf("RunShard: %+v, %v", res, err)
	}
}

// discard is a primary that takes a shard's output and keeps none of it.
type discard struct{}

func (discard) Report([]byte) error    { return nil }
func (discard) Log([]byte) error       { return nil }
func (discard) Artifacts(string) error { return nil }
