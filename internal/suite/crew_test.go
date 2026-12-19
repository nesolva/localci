package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nesolva/localci/internal/exec"
	"github.com/nesolva/localci/internal/machine"
	"github.com/nesolva/localci/internal/memo"
	"github.com/nesolva/localci/internal/sched"
	"github.com/nesolva/localci/internal/shard"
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
	busy    map[int]chan error // lanes with a batch: send ends it, an error is a crash
	hold    map[int]chan error // lanes that stay opening until told how to end
	fail    map[int]bool       // lanes that cannot open
	took    map[string]int     // how often each test was handed out
	atClose map[int]int        // by lane: the grants held when its environment was closed
	opening map[int]bool       // lanes waiting in open
}

// newCrewRig prepares tests tests, one batch each (their medians are a batch long), for lanes planned and at most max.
func newCrewRig(t *testing.T, tests, planned, max int, plan planner) *crewRig {
	t.Helper()
	ex := envExecution(t, &nameDB{})
	start := time.Unix(1_700_000_000, 0)
	r := &crewRig{t: t, ex: ex, sclock: machine.NewFakeClock(start), cclock: machine.NewFakeClock(start),
		busy: map[int]chan error{}, hold: map[int]chan error{}, fail: map[int]bool{}, took: map[string]int{},
		atClose: map[int]int{}, opening: map[int]bool{}}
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
		SwapOutBytes: machine.Known(uint64(0)), Pressure: machine.Pressure{Level: machine.Known(machine.PressureNormal)}}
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
		defer r.mu.Unlock()
		r.atClose[n] = r.grants()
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
