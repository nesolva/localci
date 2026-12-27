package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nesolva/localci/internal/exec"
	"github.com/nesolva/localci/internal/machine"
	"github.com/nesolva/localci/internal/memo"
	"github.com/nesolva/localci/internal/sched"
	"github.com/nesolva/localci/internal/shard"
	"github.com/nesolva/localci/internal/store"
)

const laneMemory = 2 << 30

// crewRig drives the lanes of a run by hand: the scheduler is real, over a fake machine, and the raiser waits on a
// clock of its own. A fake lane takes batches as a lane does, and each batch ends when the test says so.
type crewRig struct {
	t              *testing.T
	ex             *execution
	c              *crew
	sc             *sched.Scheduler
	probe          *machine.Fake
	sclock, cclock *machine.FakeClock
	cancel         context.CancelCauseFunc
	base           *sched.Grant
	done           chan error

	mu      sync.Mutex
	busy    map[int]chan error    // lanes with a batch: send ends it, an error is a crash
	hold    map[int]chan error    // lanes that stay opening until told how to end
	fail    map[int]bool          // lanes that cannot open
	took    map[string]int        // how often each test was handed out
	atClose map[int]int           // by lane: the grants held when its environment was closed
	opening map[int]bool          // lanes waiting in open
	closing map[int]bool          // lanes whose environment is closing
	stuck   map[int]chan struct{} // lanes whose environment does not close until the channel does
}

// newCrewRig prepares tests tests, one batch each (their medians are a batch long), for lanes planned and at most max.
func newCrewRig(t *testing.T, tests, planned, max int, plan planner) *crewRig {
	t.Helper()
	ex := envExecution(t, &nameDB{})
	start := time.Unix(1_700_000_000, 0)
	r := &crewRig{t: t, ex: ex, sclock: machine.NewFakeClock(start), cclock: machine.NewFakeClock(start),
		busy: map[int]chan error{}, hold: map[int]chan error{}, fail: map[int]bool{}, took: map[string]int{},
		atClose: map[int]int{}, opening: map[int]bool{},
		closing: map[int]bool{}, stuck: map[int]chan struct{}{}}
	r.probe = machine.NewFake(r.sclock, calmMachine(11<<30))
	th := sched.DefaultThresholds()
	th.Reopen, th.Reserve = 0, 1<<30
	r.sc = sched.New(16, 0).WithMachine(r.probe, r.sclock, sched.WithThresholds(th))
	ex.r.d.Sched, ex.r.d.clock = r.sc, r.cclock
	ex.ctx, r.cancel = context.WithCancelCause(context.Background())
	t.Cleanup(func() { r.cancel(nil) })

	var ids []shard.TestID
	medians := map[shard.TestID]time.Duration{}
	for i := range tests {
		ids = append(ids, shard.TestID(fmt.Sprintf("t%02d", i)))
		medians[ids[i]] = time.Minute
	}
	if plan == nil {
		plan = newBatchPlanner(ids, medians, planned)
	}
	var err error
	if r.base, err = r.sc.AdmitGrant(ex.ctx, sched.Request{Cost: sched.Cost{CPUs: 1, Memory: laneMemory}, Label: ex.id}); err != nil {
		t.Fatal(err)
	}
	ex.mem.track(r.base)
	r.c = ex.newCrew(plan, tests)
	r.c.base, r.c.planned, r.c.max, r.c.open = r.base, planned, max, r.open
	r.c.extra = sched.Request{Cost: sched.Cost{CPUs: 1, Memory: laneMemory}, Label: ex.id}
	return r
}

func calmMachine(free uint64) machine.Sample {
	return machine.Sample{Load1: machine.Known(1.0), MemTotal: machine.Known(uint64(32 << 30)), MemAvailable: machine.Known(free),
		SwapOutBytes: machine.Known(uint64(0)), Pressure: machine.Pressure{Level: machine.Known(machine.PressureNormal)},
		Docker: machine.DockerOK, DockerTotal: machine.Known(uint64(16 << 30)), DockerUsed: machine.Known(uint64(0)),
		DockerLocalci: machine.Known(uint64(0))}
}

func (r *crewRig) open(ctx context.Context, n int) (func() error, func(), error) {
	r.mu.Lock()
	hold, fail := r.hold[n], r.fail[n]
	r.opening[n] = true
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.opening, n)
		r.mu.Unlock()
	}()
	if hold != nil {
		select {
		case err := <-hold:
			if err != nil {
				return nil, nil, err
			}
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
	}
	if fail {
		return nil, nil, fmt.Errorf("lane %d cannot open", n)
	}
	closeEnv := func() {
		r.mu.Lock()
		r.atClose[n] = r.grants()
		r.closing[n] = true
		stuck := r.stuck[n]
		r.mu.Unlock()
		if stuck != nil {
			<-stuck
		}
	}
	run := func() error {
		defer closeEnv()
		for {
			w, err := r.c.Next(r.ex.ctx, n)
			if err != nil || w.Done {
				return nil
			}
			end := make(chan error, 1) // a lane stopped with the run no longer reads it
			r.mu.Lock()
			for _, id := range w.Tests {
				r.took[id]++
			}
			r.busy[n] = end
			r.mu.Unlock()
			select {
			case err := <-end:
				if err != nil {
					r.c.Release(n) // as runBatches does before it closes the environment
					return err
				}
			case <-r.ex.ctx.Done():
				r.mu.Lock()
				delete(r.busy, n)
				r.mu.Unlock()
				return nil
			}
		}
	}
	return run, closeEnv, nil
}

func (r *crewRig) start() {
	r.done = make(chan error, 1)
	go func() { r.done <- r.c.run() }()
}

func (r *crewRig) grants() int { return r.sc.Stats().Running }

func (r *crewRig) busyLanes() []int {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []int
	for n := range r.busy {
		out = append(out, n)
	}
	slices.Sort(out)
	return out
}

func (r *crewRig) waitBusy(want ...int) {
	r.t.Helper()
	waitFor(r.t, fmt.Sprintf("the lanes %v on a batch, got %v", want, r.busyLanes()), func() bool { return slices.Equal(r.busyLanes(), want) })
}

// finish ends the batches of the lanes, at once.
func (r *crewRig) finish(err error, lanes ...int) {
	r.t.Helper()
	var ends []chan error
	for _, n := range lanes {
		waitFor(r.t, fmt.Sprintf("lane %d on a batch", n), func() bool { return slices.Contains(r.busyLanes(), n) })
		r.mu.Lock()
		ends = append(ends, r.busy[n])
		delete(r.busy, n)
		r.mu.Unlock()
	}
	for _, end := range ends {
		end <- err
	}
}

// raise lets one reopen window pass for the raiser and waits until it is waiting again.
func (r *crewRig) raise() {
	r.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := r.cclock.AwaitGuards(ctx, 1); err != nil {
		r.t.Fatalf("the raiser is not waiting: %v", err)
	}
	r.cclock.Advance(sched.DefaultThresholds().Reopen)
	if err := r.cclock.AwaitGuards(ctx, 1); err != nil {
		r.t.Fatalf("the raiser did not come back: %v", err)
	}
}

// gate closes or opens the scheduler's gate and waits until a reading says so.
func (r *crewRig) gate(closed bool) {
	r.t.Helper()
	load, want := 1.0, sched.GateOpen
	if closed {
		load, want = 100.0, sched.GateClosed
	}
	r.probe.Set(func(s *machine.Sample) { s.Load1 = machine.Known(load) })
	r.read(func() bool { return r.sc.Stats().Gate.State == want })
}

// read passes the scheduler's time until ok.
func (r *crewRig) read(ok func() bool) {
	r.t.Helper()
	waitFor(r.t, "a reading", func() bool {
		r.sclock.Advance(time.Second)
		return ok()
	})
}

// freshReading makes the next try see the machine as it is now.
func (r *crewRig) freshReading() {
	r.t.Helper()
	r.gate(true)
	r.gate(false)
}

func (r *crewRig) end() error {
	r.t.Helper()
	select {
	case err := <-r.done:
		return err
	case <-time.After(30 * time.Second):
		r.t.Fatalf("the crew did not end: lanes %v on a batch", r.busyLanes())
		return nil
	}
}

// drain ends every batch there is until the run ends.
func (r *crewRig) drain() error {
	r.t.Helper()
	deadline := time.After(30 * time.Second)
	for {
		r.mu.Lock() // a lane stopped with the run may leave at any time: end whichever is on a batch now
		for n, end := range r.busy {
			delete(r.busy, n)
			end <- nil
		}
		r.mu.Unlock()
		select {
		case err := <-r.done:
			return err
		case <-deadline:
			r.t.Fatalf("the crew did not end: lanes %v on a batch", r.busyLanes())
		case <-time.After(time.Millisecond):
		}
	}
}

// ran fails unless every one of n tests was handed out once.
func (r *crewRig) ran(n int) {
	r.t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	for id, times := range r.took {
		if times != 1 {
			r.t.Errorf("test %s was handed out %d times", id, times)
		}
	}
	if len(r.took) != n {
		r.t.Errorf("%d tests were handed out, want %d", len(r.took), n)
	}
}

// lanesSaid are the lanes.changed events, as "count/why".
func (r *crewRig) lanesSaid() []string {
	r.t.Helper()
	all, err := r.ex.r.d.Store.EventsAfter(context.Background(), 0, 1000)
	if err != nil {
		r.t.Fatal(err)
	}
	var out []string
	for _, e := range all {
		if e.Kind != "lanes.changed" {
			continue
		}
		var d struct {
			Lanes int
			Why   string
		}
		if err := json.Unmarshal(e.Data, &d); err != nil {
			r.t.Fatal(err)
		}
		why := ""
		if d.Why != "" {
			why = "gate"
		}
		out = append(out, fmt.Sprintf("%d/%s", d.Lanes, why))
	}
	return out
}

// P1: whatever lanes come, go or cannot open, every test is handed out once. At the end only the base is held.
func TestLanesHandEveryTestOutOnceWhileTheyComeAndGo(t *testing.T) {
	for seed := range uint64(12) {
		rng := rand.New(rand.NewPCG(seed, 7))
		tests, planned := 4+rng.IntN(14), 1+rng.IntN(3)
		r := newCrewRig(t, tests, planned, planned+rng.IntN(3), nil)
		for n := 2; n < 8; n++ {
			r.fail[n] = rng.IntN(5) == 0
		}
		r.start()
		closed := false
		for over := false; !over; {
			select {
			case err := <-r.done:
				if err != nil {
					t.Fatalf("seed %d: %v", seed, err)
				}
				over = true
				continue
			default:
			}
			busy := r.busyLanes()
			switch k := rng.IntN(8); {
			case k == 0:
				closed = !closed
				r.gate(closed)
			case k == 1:
				r.cclock.Advance(sched.DefaultThresholds().Reopen) // the raiser's window, if it is waiting for one
			case len(busy) > 0:
				r.finish(nil, busy[rng.IntN(len(busy))])
			}
		}
		r.ran(tests)
		if got := r.grants(); got != 1 {
			t.Fatalf("seed %d: %d grants are held at the end, want the base", seed, got)
		}
	}
}

// P2, P6: two lanes end a batch at the same instant with the gate closed. One retires, giving back an extra grant only
// after its environment is closed, and the other takes what is left.
func TestLanesTwoEndingTogetherWithTheGateClosedLeaveOne(t *testing.T) {
	r := newCrewRig(t, 6, 2, 2, nil)
	r.start()
	r.waitBusy(1, 2)
	r.gate(true)
	r.finish(nil, 1, 2)
	waitFor(t, "one lane", func() bool { return r.grants() == 1 && len(r.busyLanes()) == 1 })
	left := r.busyLanes()[0]
	gone := 3 - left
	r.mu.Lock()
	held := r.atClose[gone]
	r.mu.Unlock()
	if held != 2 {
		t.Errorf("%d grants were held when lane %d's environment was closed, want both", held, gone)
	}
	for range 4 {
		r.finish(nil, left)
	}
	if err := r.end(); err != nil {
		t.Fatal(err)
	}
	r.ran(6)
	if got := r.lanesSaid(); !slices.Equal(got, []string{"2/", "1/gate", "0/"}) {
		t.Errorf("lanes.changed said %q", got)
	}
}

// P6: it is the first lane that retires: the run still holds one grant for the other, and the first lane's number is
// not used again.
func TestLanesTheFirstLaneRetiresAndTheBaseCoversTheLast(t *testing.T) {
	r := newCrewRig(t, 6, 2, 3, nil)
	r.start()
	r.waitBusy(1, 2)
	r.gate(true)
	r.finish(nil, 1)
	waitFor(t, "lane 1 gone", func() bool { return r.grants() == 1 })
	r.waitBusy(2)
	r.gate(false)
	r.raise()
	r.waitBusy(2, 3)
	if err := r.drain(); err != nil {
		t.Fatal(err)
	}
	r.ran(6)
}

// P5: a gate that stays closed takes the lanes back, one batch each at most, down to one, and the run goes on. Open
// again, a lane is added while no batch ends, one per window however often the gate flips.
func TestLanesBrakeAndRaise(t *testing.T) {
	r := newCrewRig(t, 20, 3, 5, nil)
	r.start()
	r.waitBusy(1, 2, 3)
	r.gate(true)
	r.finish(nil, 1, 2, 3)
	waitFor(t, "one lane", func() bool { return r.grants() == 1 && len(r.busyLanes()) == 1 })
	left := r.busyLanes()[0]
	r.raise() // closed: nothing is added
	r.waitBusy(left)

	r.gate(false)
	r.raise() // the one batch has not ended
	r.waitBusy(left, 4)
	for range 3 { // the gate flips at batch ends: no lane without a window
		r.gate(true)
		r.gate(false)
		r.finish(nil, left)
		r.waitBusy(left, 4)
	}
	r.raise()
	r.waitBusy(left, 4, 5)
	if err := r.drain(); err != nil {
		t.Fatal(err)
	}
	r.ran(20)
}

// P7: lanes that are opening count against the limit.
func TestLanesTheLimitCountsLanesThatAreOpening(t *testing.T) {
	r := newCrewRig(t, 10, 2, 3, nil)
	r.hold[3] = make(chan error)
	r.start()
	r.waitBusy(1, 2)
	r.finish(nil, 1, 2) // two batches end at once, one below the limit: that adds nothing by itself
	r.waitBusy(1, 2)
	r.raise()
	r.raise()
	waitFor(t, "lane 3 opening", func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.opening[3] && len(r.opening) == 1
	})
	if r.grants() != 3 {
		t.Fatalf("%d grants, want the base and two extras", r.grants())
	}
	r.hold[3] <- nil
	r.waitBusy(1, 2, 3)
	r.raise()
	r.waitBusy(1, 2, 3)
	if r.grants() != 3 {
		t.Errorf("%d grants, want 3", r.grants())
	}
	r.cancel(nil)
	if err := r.end(); err != nil {
		t.Fatal(err)
	}
}

// P3: however the run ends, when it ends nothing but the base is held: a lane still opening is stopped or waited for,
// and the raiser has ended.
func TestLanesEndWithNothingButTheBase(t *testing.T) {
	for _, c := range []struct {
		name string
		end  func(r *crewRig)
		err  bool
	}{
		{"the last batch is taken while a lane opens", func(r *crewRig) {
			r.finish(nil, 1)
			r.finish(nil, 1)
		}, false},
		{"the run is cancelled while a lane opens", func(r *crewRig) { r.cancel(context.Canceled) }, false},
		{"the run times out while a lane opens", func(r *crewRig) { r.cancel(errTimeout) }, false},
		{"the only open lane crashes while a lane opens, which then cannot", func(r *crewRig) {
			r.finish(errors.New("crashed"), 1)
			waitFor(t, "lane 1 gone", func() bool { return r.grants() == 1 })
			r.hold[2] <- errors.New("no room")
		}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newCrewRig(t, 3, 1, 2, nil)
			r.hold[2] = make(chan error)
			r.start()
			r.waitBusy(1)
			r.raise()
			waitFor(t, "lane 2 opening", func() bool { return r.grants() == 2 })
			c.end(r)
			err := r.drain()
			if held := r.grants(); held != 1 {
				t.Errorf("%d grants are held when the run ends, want the base", held)
			}
			if (err != nil) != c.err {
				t.Errorf("err = %v", err)
			}
		})
	}
}

// A lane whose command crashed takes no more batches: while its environment is still closing it must not count as one
// that can take what is left, or the other retires and tests are never run.
func TestLanesACrashedLaneThatIsStillClosingDoesNotCount(t *testing.T) {
	r := newCrewRig(t, 5, 2, 2, nil)
	closed := r.stick(1)
	r.start()
	r.waitBusy(1, 2)
	r.gate(true)
	r.finish(errors.New("crashed"), 1)
	r.waitClosing(1)
	r.finish(nil, 2)
	waitFor(t, "lane 2 on its next batch or gone", func() bool { return slices.Contains(r.busyLanes(), 2) || r.grants() == 1 })
	if !slices.Contains(r.busyLanes(), 2) {
		t.Fatal("lane 2 retired counting on the lane that crashed")
	}
	closed()
	if err := r.drain(); err == nil {
		t.Error("the run passed, want the crash")
	}
	r.ran(5)
	if got := r.lanesSaid(); !slices.Equal(got, []string{"2/", "1/", "0/"}) {
		t.Errorf("lanes.changed said %q", got)
	}
}

// With no other lane open or opening, a crash ends the adding of lanes at once, not when the environment has closed.
func TestLanesNoneIsAddedAfterTheOnlyLaneCrashed(t *testing.T) {
	r := newCrewRig(t, 5, 1, 2, nil)
	closed := r.stick(1)
	r.start()
	r.waitBusy(1)
	r.finish(errors.New("crashed"), 1)
	r.waitClosing(1)
	select {
	case <-r.c.raised:
	case <-time.After(5 * time.Second):
		t.Error("the raiser goes on while the only lane, crashed, closes its environment")
	}
	closed()
	if err := r.drain(); err == nil {
		t.Error("the run passed, want the crash")
	}
}

// stick keeps lane n's environment from closing until the returned function is called.
func (r *crewRig) stick(n int) (let func()) {
	ch := make(chan struct{})
	r.stuck[n] = ch
	let = sync.OnceFunc(func() { close(ch) })
	r.t.Cleanup(let)
	return let
}

func (r *crewRig) waitClosing(n int) {
	r.t.Helper()
	waitFor(r.t, fmt.Sprintf("lane %d closing", n), func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.closing[n]
	})
}

// P8: a lane that cannot open fails the run only when no other is open or opening. The open one, with the gate closed,
// ends its batch and stays, for a lane that is opening does not count.
func TestLanesARaiseNeverFailsARun(t *testing.T) {
	r := newCrewRig(t, 3, 1, 2, nil)
	r.hold[2] = make(chan error)
	r.start()
	r.waitBusy(1)
	r.raise()
	waitFor(t, "lane 2 opening", func() bool { return r.grants() == 2 })
	r.gate(true)
	r.finish(nil, 1)
	r.waitBusy(1)
	r.hold[2] <- errors.New("no room")
	waitFor(t, "its grant back", func() bool { return r.grants() == 1 })
	r.finish(nil, 1)
	r.finish(nil, 1)
	if err := r.end(); err != nil {
		t.Fatalf("the run failed: %v", err)
	}
	r.ran(3)
}

// Each lane that does not open has started a stack for nothing: the next tries are 0, 1, 3, 7 and then 15 windows apart,
// until one opens.
func TestLanesThatDoNotOpenAreTriedLessAndLess(t *testing.T) {
	r := newCrewRig(t, 3, 1, 2, nil)
	for n := 2; n <= 7; n++ {
		r.fail[n] = true
	}
	r.start()
	r.waitBusy(1)
	tried := func() int {
		r.c.mu.Lock()
		defer r.c.mu.Unlock()
		return r.c.next - 1
	}
	var gaps []int
	for quiet, last := 0, 1; len(gaps) < 7; {
		r.freshReading()
		r.raise()
		if tried() == last {
			if quiet++; quiet > 20 {
				t.Fatalf("no try in %d windows, after gaps %v", quiet, gaps)
			}
			continue
		}
		last = tried()
		gaps, quiet = append(gaps, quiet), 0
		if last < 8 {
			waitFor(t, "the lane to give up", func() bool { return r.grants() == 1 })
		}
	}
	if want := []int{0, 0, 1, 3, 7, 15, 15}; !slices.Equal(gaps, want) {
		t.Errorf("windows without a try = %v, want %v", gaps, want)
	}
	r.waitBusy(1, 8)
	r.c.mu.Lock()
	if r.c.fails != 0 {
		t.Errorf("%d failures still count after a lane opened", r.c.fails)
	}
	r.c.mu.Unlock()
	if err := r.drain(); err != nil {
		t.Fatal(err)
	}
	r.ran(3)
}

func TestLanesTheOnlyLaneThatCannotOpenFailsTheRun(t *testing.T) {
	r := newCrewRig(t, 3, 1, 1, nil)
	r.fail[1] = true
	r.start()
	if err := r.end(); err == nil || !strings.Contains(err.Error(), "shard 1") {
		t.Fatalf("err = %v, want lane 1's", err)
	}
	if r.grants() != 1 {
		t.Errorf("%d grants are held", r.grants())
	}
}

// A memoized lane waits for what another lane builds. That lane retires instead of asking again, so it must release its
// batch, or the other waits for ever.
func TestLanesARetiringLaneReleasesWhatOthersWaitFor(t *testing.T) {
	// b needs the flow that a builds: whoever asks second waits.
	plan := memo.NewPlanner(map[string][]string{"a": {"login"}, "b": {"login"}}, []string{"a", "b"}, 2)
	r := newCrewRig(t, 2, 2, 2, plan)
	r.start()
	waitFor(t, "one lane with a batch", func() bool { return len(r.busyLanes()) == 1 })
	first := r.busyLanes()[0]
	waitFor(t, "both lanes open", func() bool {
		r.c.mu.Lock()
		defer r.c.mu.Unlock()
		return len(r.c.lanes) == 2 && r.c.lanes[3-first].phase == laneOpen
	})
	r.gate(true)
	r.finish(nil, first)
	r.waitBusy(3 - first)
	r.finish(nil, 3-first)
	if err := r.end(); err != nil {
		t.Fatal(err)
	}
	r.ran(2)
}

// What the lanes use of what they reserved is not held back a second time, so the next lane still fits.
func TestLanesUsingWhatTheyReservedLeaveRoomForTheNext(t *testing.T) {
	r := newCrewRig(t, 20, 2, 3, nil)
	r.start()
	r.waitBusy(1, 2)
	// Each lane now holds its 2 GiB, which the machine no longer has free: 4 GiB free, 1 of them the reserve.
	r.ex.mem.onSample(r.ex.mem.source())(exec.Sample{RSSKB: 2 * laneMemory / 1024})
	r.probe.Set(func(s *machine.Sample) { s.MemAvailable = machine.Known(uint64(4 << 30)) })
	r.freshReading()
	r.raise()
	r.waitBusy(1, 2, 3)
	r.cancel(nil)
	if err := r.end(); err != nil {
		t.Fatal(err)
	}
}

// laneRun is a whole run whose lanes can move: an automatic count, a fake machine and a raiser on its own clock.
type laneRun struct {
	*rig
	probe          *machine.Fake
	sclock, cclock *machine.FakeClock
}

func newLaneRun(t *testing.T, tests, cpus int, mode sched.Mode, extra ...string) *laneRun {
	t.Helper()
	return newLaneRunOf(t, strings.Replace(fakeSuite(strings.Join(extra, "")), "    shards: 2\n", "", 1), tests, cpus, mode)
}

// newLaneRunOf is newLaneRun for a suite written out in full.
func newLaneRunOf(t *testing.T, yaml string, tests, cpus int, mode sched.Mode) *laneRun {
	t.Helper()
	g := &laneRun{rig: newRig(t, yaml, numbered("held", tests), cpus)}
	start := time.Unix(1_700_000_000, 0)
	g.sclock, g.cclock = machine.NewFakeClock(start), machine.NewFakeClock(start)
	g.probe = machine.NewFake(g.sclock, calmMachine(11<<30))
	th := sched.DefaultThresholds()
	th.Reopen, th.Reserve = 0, 1<<30
	g.sc.WithMachine(g.probe, g.sclock, sched.WithThresholds(th), sched.WithMode(mode))
	g.r.d.clock = g.cclock
	return g
}

// lanes waits until n lanes are in their first batch, all of them held.
func (g *laneRun) lanes(n int) {
	g.t.Helper()
	there := false
	defer func() {
		if !there {
			g.tellLanes()
		}
	}()
	waitFor(g.t, fmt.Sprintf("%d lanes on a batch", n), func() bool {
		shards, _ := g.invocations()
		there = len(shards) == n
		return there
	})
}

// tellLanes logs how far the runs came: the lanes that should be there are not.
func (g *laneRun) tellLanes() {
	g.t.Helper()
	shards, _ := g.invocations()
	g.t.Logf("test commands ran on shards %v", shards)
	runs, _ := g.st.Runs(context.Background(), 0)
	for _, r := range runs {
		g.t.Logf("run %s: %s (%s)", r.ID, r.State, r.Reason)
	}
	events, _ := g.st.EventsAfter(context.Background(), 0, 10_000)
	for _, e := range events {
		if !strings.HasPrefix(e.Kind, "test.") {
			g.t.Logf("%d shard %d %s %s", e.TS, e.Shard, e.Kind, e.Data)
		}
	}
}

func (g *laneRun) window() {
	g.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for range 2 { // before and after: the raiser has come back
		if err := g.cclock.AwaitGuards(ctx, 1); err != nil {
			g.t.Fatalf("no raiser is waiting: %v", err)
		}
		g.cclock.Advance(sched.DefaultThresholds().Reopen / 2)
	}
}

func (g *laneRun) release() {
	g.t.Helper()
	if err := os.WriteFile(filepath.Join(g.shared, "go"), nil, 0o644); err != nil {
		g.t.Fatal(err)
	}
}

// onlyOneLaneFits takes the memory a second lane would need, until the returned function is called.
func (g *laneRun) onlyOneLaneFits() func() {
	g.t.Helper()
	other, err := g.sc.AdmitGrant(context.Background(), sched.Request{Cost: sched.Cost{CPUs: 1, Memory: 8 << 30}})
	if err != nil {
		g.t.Fatal(err)
	}
	return other.Release
}

// A run whose lanes move starts with what fits, adds a lane per window while the machine allows, also while no batch
// ends, and leaves nothing behind: no grant, database or stack. Where the lanes share one stack an added one joins it.
func TestLanesMoveInARun(t *testing.T) {
	t.Run("each lane with its stack", func(t *testing.T) { lanesMoveInARun(t, "", 3) })
	t.Run("tenant", func(t *testing.T) { lanesMoveInARun(t, tenantKeys, 1) })
}

func lanesMoveInARun(t *testing.T, keys string, stacks int) {
	g := newLaneRun(t, 20, 4, sched.ModeOn, keys)
	release := g.onlyOneLaneFits()
	id := mustSubmit(t, g.rig, Request{Suite: "e2e", Heads: mainHead()})
	g.lanes(1)
	release()
	g.window()
	g.lanes(2)
	g.window()
	g.lanes(3)
	g.release()
	run := g.wait(id)
	g.mustPass(run)

	if _, tests := g.invocations(); tests != 20 {
		t.Errorf("the test commands were given %d tests, want 20", tests)
	}
	if all := g.attempts(run.ID); len(all) != 20 || len(last(all)) != 20 {
		t.Errorf("%d attempts of %d tests are stored, want each of 20 once", len(all), len(last(all)))
	}
	if st := g.sc.Stats(); st.Running != 0 {
		t.Errorf("%d grants are still held", st.Running)
	}
	if left := g.dbFiles(); len(left) != 0 {
		t.Errorf("databases left: %v", left)
	}
	pids := pidsIn(filepath.Join(g.shared, "stack.pids"))
	if len(pids) != stacks {
		t.Errorf("%d stacks were started for three lanes, want %d", len(pids), stacks)
	}
	for _, pid := range pids {
		if alive(pid) {
			t.Errorf("stack process %d is alive", pid)
		}
	}
	events, err := g.st.EventsAfter(context.Background(), 0, 10_000)
	if err != nil {
		t.Fatal(err)
	}
	var counts []int
	var planned struct {
		Mode                string
		Max, Shards, Pooled int
	}
	for _, e := range events {
		var d struct{ Lanes int }
		switch e.Kind {
		case "lanes.changed":
			if err := json.Unmarshal(e.Data, &d); err != nil {
				t.Fatal(err)
			}
			counts = append(counts, d.Lanes)
		case "run.planned":
			if err := json.Unmarshal(e.Data, &planned); err != nil {
				t.Fatal(err)
			}
		}
	}
	if planned.Mode != "fast" || planned.Max < 3 {
		t.Errorf("run.planned said mode %q, max %d, want fast and at least 3", planned.Mode, planned.Max)
	}
	if planned.Pooled != planned.Shards {
		t.Errorf("run.planned said %d of %d shards take from one queue, want all", planned.Pooled, planned.Shards)
	}
	if len(counts) < 4 || !slices.Equal(counts[:3], []int{1, 2, 3}) || counts[len(counts)-1] != 0 {
		t.Errorf("lanes.changed said %v, want 1, 2, 3 and at last 0", counts)
	}
}

// The tests a cancelled run gave to nobody are kept as not run, and their rows name a lane that opened: the shards the
// layout gave them to never did. Here two or more are planned and one stack starts: the first to make a file, which
// `set -C` leaves to one of them. mkdir would not do: the one of uutils, which Ubuntu 26.04 ships, looks before it
// makes, so two at the same moment can both succeed.
func TestLanesACancelledRunKeepsWhatNoLaneTook(t *testing.T) {
	yaml := strings.Replace(fakeSuite(""), "    shards: 2\n", "", 1)
	yaml = strings.Replace(yaml, `run: 'echo $$`, `run: 'set -C; : > "$FAKE_DIR/one" || exit 1; set +C; echo $$`, 1)
	g := newLaneRunOf(t, yaml, 20, 4, sched.ModeOn)
	id := mustSubmit(t, g.rig, Request{Suite: "e2e", Heads: mainHead()})
	g.lanes(1)
	lane, _ := g.invocations()
	planned, err := g.st.EventsAfter(context.Background(), 0, 10_000)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range planned {
		var d struct{ Shards int }
		if e.Kind == "run.planned" && (json.Unmarshal(e.Data, &d) != nil || d.Shards < 2) {
			t.Fatalf("%s, want at least 2 shards", e.Data)
		}
	}
	if !g.r.Cancel(id) {
		t.Fatal("the run is not there to cancel")
	}
	if run := g.wait(id); run.State != store.StateCancelled {
		t.Fatalf("run %s (%s), want cancelled", run.State, run.Reason)
	}
	rows := last(g.attempts(id))
	if len(rows) != 20 {
		t.Errorf("%d tests are in the run, want 20", len(rows))
	}
	for test, a := range rows {
		if a.Status != "interrupted" || strconv.Itoa(a.Shard) != lane[0] {
			t.Errorf("%s: %s on shard %d, want interrupted on %s", test, a.Status, a.Shard, lane[0])
		}
	}
}

// P4: while another run waits in line this one gets no new lane, and that run starts when this one ends.
func TestLanesNoneIsAddedPastARunInTheLine(t *testing.T) {
	g := newLaneRun(t, 20, 4, sched.ModeOn)
	release := g.onlyOneLaneFits()
	id := mustSubmit(t, g.rig, Request{Suite: "e2e", Heads: mainHead()})
	g.lanes(1)
	other := make(chan *sched.Grant, 1)
	go func() {
		gr, err := g.sc.AdmitGrant(context.Background(), sched.Request{Label: "other", Exclusive: true})
		if err != nil {
			t.Error(err)
		}
		other <- gr
	}()
	waitFor(t, "the other run in line", func() bool { return g.sc.Stats().Waiting == 1 })
	release()
	g.window()
	g.window()
	if st := g.sc.Stats(); st.Running != 1 || st.Waiting != 1 {
		t.Errorf("%d grants and %d waiting, want this run's one and the other in line", st.Running, st.Waiting)
	}
	g.release()
	g.mustPass(g.wait(id))
	select {
	case gr := <-other:
		gr.Release()
	case <-time.After(30 * time.Second):
		t.Fatal("the other run did not start")
	}
}

// In warn the lanes are the planned ones whatever the machine says, and the log says once what would have been done.
func TestLanesWarnOnlySaysWhatItWouldDo(t *testing.T) {
	g := newLaneRun(t, 20, 2, sched.ModeWarn)
	var said strings.Builder
	var mu sync.Mutex
	g.r.d.Logger = log.New(lockedWriter{&mu, &said}, "", 0)
	g.probe.Set(func(s *machine.Sample) { s.Load1 = machine.Known(100.0) })
	id := mustSubmit(t, g.rig, Request{Suite: "e2e", Heads: mainHead()})
	g.lanes(2)
	g.release()
	g.mustPass(g.wait(id))

	shards, tests := g.invocations()
	slices.Sort(shards)
	if !slices.Equal(slices.Compact(shards), []string{"1", "2"}) || tests != 20 {
		t.Errorf("shards %v ran %d tests, want lanes 1 and 2 and all 20", shards, tests)
	}
	mu.Lock()
	defer mu.Unlock()
	if n := strings.Count(said.String(), "would have retired a lane"); n != 1 {
		t.Errorf("the log says it %d times, want once:\n%s", n, said.String())
	}
	events, err := g.st.EventsAfter(context.Background(), 0, 10_000)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range events {
		if e.Kind == "lanes.changed" {
			t.Errorf("lanes.changed: %s", e.Data)
		}
	}
}

type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}
