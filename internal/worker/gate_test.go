package worker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nesolva/localci/internal/machine"
	"github.com/nesolva/localci/internal/sched"
	"github.com/nesolva/localci/internal/suite"
)

const gib = uint64(1) << 30

// primary is the part of a primary a worker's claim loop talks to: it counts claims and heartbeats, hands out the
// jobs it is given and holds every other claim open, as the real one does while it has nothing to give.
type primary struct {
	claims     chan struct{}
	heartbeats chan struct{}
	jobs       chan suite.RemoteJob
	revoked    atomic.Bool
	cfg        Config
}

func newPrimary(t *testing.T) *primary {
	t.Helper()
	p := &primary{claims: make(chan struct{}, 100), heartbeats: make(chan struct{}, 1000), jobs: make(chan suite.RemoteJob, 10)}
	mux := http.NewServeMux()
	mux.HandleFunc("/worker/v1/claim", func(w http.ResponseWriter, r *http.Request) {
		if p.revoked.Load() {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		p.claims <- struct{}{}
		select {
		case j := <-p.jobs:
			json.NewEncoder(w).Encode(j)
		case <-r.Context().Done():
		}
	})
	mux.HandleFunc("/worker/v1/heartbeat", func(w http.ResponseWriter, r *http.Request) {
		if p.revoked.Load() {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		p.heartbeats <- struct{}{}
		w.Write([]byte("{}"))
	})
	srv := httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)
	sum := sha256.Sum256(srv.Certificate().Raw)
	p.cfg = Config{URL: srv.URL, Fingerprint: hex.EncodeToString(sum[:]), Name: "w", Credential: "c"}
	return p
}

// gateRig is a worker on a fake machine, with a clock that moves only when the test says.
type gateRig struct {
	t      *testing.T
	p      *primary
	clock  *machine.FakeClock
	probe  *machine.Fake
	done   chan error
	cancel context.CancelFunc
}

// calm is a 16 GiB machine with 12 GiB free and nothing wrong.
func calm() machine.Sample {
	return machine.Sample{
		Load1:        machine.Known(0.5),
		MemTotal:     machine.Known(16 * gib),
		MemAvailable: machine.Known(12 * gib),
		SwapOutBytes: machine.Known(uint64(0)),
		Pressure:     machine.Pressure{Level: machine.Known(machine.PressureNormal)},
	}
}

// busy is a machine whose load no gate accepts.
func busy(f *machine.Fake) { f.Set(func(s *machine.Sample) { s.Load1 = machine.Known(1000.0) }) }

// broken is a machine that cannot be read.
func broken(f *machine.Fake) { f.Fail(errors.New("sysctl: broken")) }

func startGated(t *testing.T, capacity int, shard func(context.Context, *suite.RemoteJob), machineIs func(*machine.Fake)) *gateRig {
	t.Helper()
	g := &gateRig{t: t, p: newPrimary(t), done: make(chan error, 1)}
	g.clock = machine.NewFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	g.probe = machine.NewFake(g.clock, calm())
	machineIs(g.probe) // before the worker starts, so its first reading is this one
	var ctx context.Context
	ctx, g.cancel = context.WithCancel(context.Background())
	t.Cleanup(g.cancel)
	go func() {
		g.done <- Run(ctx, Options{DataDir: t.TempDir(), Config: g.p.cfg, Capacity: capacity, ClaimWait: time.Minute,
			HeartbeatEvery: 5 * time.Millisecond, Machine: g.probe, Clock: g.clock, runShard: shard})
	}()
	return g
}

// pass moves the fake clock a second at a time, waiting after each step for the gate's own timer, so the line has
// been looked at again each time.
func (g *gateRig) pass(d time.Duration) {
	g.t.Helper()
	for ; d > 0; d -= time.Second {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := g.clock.AwaitTimers(ctx, 1)
		cancel()
		if err != nil {
			g.t.Fatal("the worker never started waiting for the machine")
		}
		g.clock.Advance(time.Second)
	}
}

// claimed is true when a claim has reached the primary.
func (g *gateRig) claimed() bool {
	select {
	case <-g.p.claims:
		return true
	default:
		return false
	}
}

// noClaimFor passes d of the machine's time and fails if the worker asked the primary for a shard meanwhile.
func (g *gateRig) noClaimFor(d time.Duration) {
	g.t.Helper()
	g.pass(d)
	if g.claimed() {
		g.t.Fatal("the worker claimed a shard its machine could not take")
	}
}

// claimsWithin passes up to d of the machine's time and reports whether the worker claimed a shard.
func (g *gateRig) claimsWithin(d time.Duration) bool {
	g.t.Helper()
	for ; d > 0; d -= time.Second {
		if g.claimed() {
			return true
		}
		g.pass(time.Second)
	}
	select {
	case <-g.p.claims:
		return true
	case <-time.After(5 * time.Second): // only a failing test waits for this
		return false
	}
}

// A closed gate sends no claim, so the primary keeps the shard for someone else; once the machine is calm again the
// worker claims.
func TestGateHoldsTheClaimUntilTheMachineIsCalm(t *testing.T) {
	g := startGated(t, 1, nil, busy)
	g.noClaimFor(20 * time.Second)

	g.probe.Set(func(s *machine.Sample) { s.Load1 = machine.Known(0.5) })
	if !g.claimsWithin(60 * time.Second) {
		t.Fatal("the machine is calm and the worker still has not claimed")
	}
}

// With the gate off (no machine given) the worker claims at once, as it always did.
func TestGateOffClaimsAtOnce(t *testing.T) {
	p := newPrimary(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go Run(ctx, Options{DataDir: t.TempDir(), Config: p.cfg, Capacity: 1, ClaimWait: time.Minute, HeartbeatEvery: time.Hour})
	select {
	case <-p.claims:
	case <-time.After(10 * time.Second):
		t.Fatal("a worker without a gate did not claim")
	}
}

// When the machine cannot be read the worker takes one shard at a time: it does not know what a second would cost.
func TestGateProbeErrorTakesOneShardAtATime(t *testing.T) {
	started, finish := make(chan struct{}, 2), make(chan struct{})
	shard := func(ctx context.Context, j *suite.RemoteJob) {
		started <- struct{}{}
		<-finish
	}
	g := startGated(t, 2, shard, broken)
	g.p.jobs <- suite.RemoteJob{Run: "r", Shard: 1}
	g.p.jobs <- suite.RemoteJob{Run: "r", Shard: 2}

	if !g.claimsWithin(10 * time.Second) {
		t.Fatal("the first shard was not claimed")
	}
	<-started
	g.noClaimFor(10 * time.Second) // a second slot is free, but the machine cannot say it has room

	close(finish)
	if !g.claimsWithin(10 * time.Second) {
		t.Fatal("the second shard was not claimed once the first had ended")
	}
}

// On a machine with room the gate does not serialise: a second shard is claimed while the first still runs. This is
// what makes the probe-error test above mean "fail closed" and not "always one at a time".
func TestGateCalmMachineTakesTwoShardsAtOnce(t *testing.T) {
	started, finish := make(chan struct{}, 2), make(chan struct{})
	t.Cleanup(func() { close(finish) })
	shard := func(ctx context.Context, j *suite.RemoteJob) {
		started <- struct{}{}
		<-finish
	}
	g := startGated(t, 2, shard, func(*machine.Fake) {})
	g.p.jobs <- suite.RemoteJob{Run: "r", Shard: 1}
	g.p.jobs <- suite.RemoteJob{Run: "r", Shard: 2}
	for i := range 2 {
		if !g.claimsWithin(10 * time.Second) {
			t.Fatalf("shard %d was not claimed on a calm machine", i+1)
		}
		<-started
	}
}

// A worker that waits for its machine is not lost: its heartbeats go on.
func TestGateHeartbeatContinuesWhileGated(t *testing.T) {
	g := startGated(t, 1, nil, busy)
	g.pass(2 * time.Second) // the worker is waiting for its machine now
	for len(g.p.heartbeats) > 0 {
		<-g.p.heartbeats // those were sent before it waited
	}
	for range 3 {
		select {
		case <-g.p.heartbeats:
		case <-time.After(10 * time.Second):
			t.Fatal("no heartbeat reached the primary while the worker waited for its machine")
		}
	}
	if g.claimed() {
		t.Fatal("the worker claimed while its machine was busy")
	}
}

// Stopping the worker, or the primary revoking it, ends a wait for the machine.
func TestGateCancelEndsTheWait(t *testing.T) {
	t.Run("cancel", func(t *testing.T) {
		g := startGated(t, 1, nil, busy)
		g.pass(2 * time.Second) // it is waiting now
		g.cancel()
		select {
		case err := <-g.done:
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("a stopped worker kept waiting for its machine")
		}
	})
	t.Run("revoke", func(t *testing.T) {
		g := startGated(t, 1, nil, busy)
		g.pass(2 * time.Second)
		g.p.revoked.Store(true)
		select {
		case err := <-g.done:
			if !errors.Is(err, ErrRevoked) {
				t.Fatalf("Run: %v, want ErrRevoked", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("a revoked worker kept waiting for its machine")
		}
	})
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// In warn the worker says it claimed although the machine said wait only when it did claim a shard: an idle long poll
// that comes back empty says nothing, however busy the machine is.
func TestGateWarnLogsOnlyAClaimedShard(t *testing.T) {
	p := newPrimary(t)
	clock := machine.NewFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	probe := machine.NewFake(clock, calm())
	busy(probe)
	var out lockedBuffer
	started := make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go Run(ctx, Options{DataDir: t.TempDir(), Config: p.cfg, Capacity: 1, ClaimWait: time.Minute, HeartbeatEvery: time.Hour,
		Machine: probe, Clock: clock, GateOptions: []sched.MachineOption{sched.WithMode(sched.ModeWarn)},
		Log:      log.New(&out, "", 0),
		runShard: func(context.Context, *suite.RemoteJob) { started <- struct{}{} }})

	select {
	case <-p.claims: // the claim is waiting for a shard that does not come
	case <-time.After(10 * time.Second):
		t.Fatal("the worker did not claim in warn")
	}
	if got := out.String(); got != "" {
		t.Fatalf("log = %q, want nothing while no shard was claimed", got)
	}
	p.jobs <- suite.RemoteJob{Run: "r", Shard: 1}
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("the shard did not start")
	}
	if got := out.String(); !strings.Contains(got, "the machine would have made this wait (") || strings.Count(got, "\n") != 1 {
		t.Fatalf("log = %q, want one line saying the shard was claimed although the machine said wait", got)
	}
}

// Two running shards that use what was set aside for them are in the machine's free memory already: once they have
// been observed their reservation is not held back a second time. Until then it is, in full.
func TestObservedShardsAreNotCountedTwice(t *testing.T) {
	const used = 3 * gib / 2
	observers := make(chan interface{ Observe(uint64) }, 3)
	finish := make(chan struct{})
	t.Cleanup(func() { close(finish) })
	shard := func(ctx context.Context, j *suite.RemoteJob) {
		observers <- suite.MemoryObserver(ctx)
		<-finish
	}
	g := startGated(t, 3, shard, func(f *machine.Fake) {
		f.Set(func(s *machine.Sample) {
			s.MemTotal, s.MemAvailable = machine.Known(8*gib), machine.Known(67*gib/10)
		})
	})
	var running []interface{ Observe(uint64) }
	for i := range 2 {
		if !g.claimsWithin(10 * time.Second) {
			t.Fatalf("shard %d was not claimed", i+1)
		}
		if i == 1 { // the second claim is waiting for its job: by now the first two shards will hold their memory
			g.probe.Set(func(s *machine.Sample) { s.MemAvailable = machine.Known(37 * gib / 10) })
			g.pass(3 * time.Second)
		}
		g.p.jobs <- suite.RemoteJob{Run: "r", Shard: i + 1}
		running = append(running, <-observers)
	}
	g.noClaimFor(10 * time.Second) // never sampled: both keep their whole reservation

	for _, o := range running {
		if o != nil {
			o.Observe(used)
		}
	}
	if !g.claimsWithin(10 * time.Second) {
		t.Fatal("both shards have been observed and the third, which fits, was not claimed")
	}
}

// A job that says what its shard needs is booked at that, after the claim: the shard starts all the same, and the
// next claim is the one that waits.
func TestGateBooksTheCostTheJobDeclares(t *testing.T) {
	for name, declared := range map[string]any{"size": "4GiB", "bytes": 4 * gib} {
		t.Run(name, func(t *testing.T) {
			started := make(chan struct{}, 2)
			finish := make(chan struct{})
			t.Cleanup(func() { close(finish) })
			shard := func(context.Context, *suite.RemoteJob) {
				started <- struct{}{}
				<-finish
			}
			g := startGated(t, 2, shard, func(f *machine.Fake) {
				f.Set(func(s *machine.Sample) {
					s.MemTotal, s.MemAvailable = machine.Known(8*gib), machine.Known(67*gib/10)
				})
			})
			if !g.claimsWithin(10 * time.Second) {
				t.Fatal("the first shard was not claimed")
			}
			g.p.jobs <- suite.RemoteJob{Run: "r", Shard: 1, Config: map[string]any{"cost": map[string]any{"memory": declared}}}
			select {
			case <-started:
			case <-time.After(10 * time.Second):
				t.Fatal("a claimed shard did not start")
			}
			g.noClaimFor(10 * time.Second) // 1.5 GiB would have fitted beside 1.5 GiB, not beside 4
		})
	}
}
