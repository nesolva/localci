package machine

import (
	"context"
	"slices"
	"sync"
	"time"
)

// Fake is a Probe that a test drives. Like Host, it reports Docker only when the context comes from WithDocker. It is
// safe for concurrent use.
type Fake struct {
	clock Clock

	mu       sync.Mutex
	sample   Sample
	err      error
	swapRate uint64    // bytes per second
	swapAt   time.Time // when sample.SwapOutBytes was last brought up to date
}

// NewFake returns a probe that reads as start until it is changed.
func NewFake(clock Clock, start Sample) *Fake {
	return &Fake{clock: clock, sample: start, swapAt: clock.Now()}
}

// Set changes what the next reads return: load, memory, pressure, Docker. A zero Value makes a figure missing.
func (f *Fake) Set(change func(s *Sample)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.swap()
	change(&f.sample)
}

// SetSwapRate makes SwapOutBytes grow by bytesPerSecond as the clock advances. It does nothing to a sample whose
// SwapOutBytes is missing.
func (f *Fake) SetSwapRate(bytesPerSecond uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.swap()
	f.swapRate = bytesPerSecond
}

// Fail makes every Read return err, along with the sample as it is, until Fail(nil). To play a source that failed,
// also make its figures missing with Set.
func (f *Fake) Fail(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

// Read implements Probe.
func (f *Fake) Read(ctx context.Context) (Sample, error) {
	if err := ctx.Err(); err != nil {
		return Sample{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.swap()
	s := f.sample
	s.At = f.swapAt
	if !wantsDocker(ctx) {
		s.Docker, s.DockerTotal, s.DockerUsed, s.DockerLocalci = DockerUnknown, Value[uint64]{}, Value[uint64]{}, Value[uint64]{}
	}
	return s, f.err
}

// swap adds what was swapped out since the last time.
func (f *Fake) swap() {
	now := f.clock.Now()
	if n, ok := f.sample.SwapOutBytes.Get(); ok {
		f.sample.SwapOutBytes = Known(n + uint64(float64(f.swapRate)*now.Sub(f.swapAt).Seconds()))
	}
	f.swapAt = now
}

// FakeClock is a Clock that moves only when a test advances it. It is safe for concurrent use.
type FakeClock struct {
	mu      sync.Mutex
	now     time.Time
	timers  []fakeTimer
	changed chan struct{} // closed and replaced whenever a timer is added
}

type fakeTimer struct {
	at    time.Time
	c     chan time.Time
	guard bool // from NewTimer: a limit on something in progress, not a wait; AwaitTimers does not count it
}

// NewFakeClock returns a clock that reads start.
func NewFakeClock(start time.Time) *FakeClock {
	return &FakeClock{now: start, changed: make(chan struct{})}
}

// Now implements Clock.
func (c *FakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// After implements Clock. The channel receives when Advance reaches the time, or at once if d is not positive.
func (c *FakeClock) After(d time.Duration) <-chan time.Time {
	ch, _ := c.add(d, false)
	return ch
}

// NewTimer is After for a limit on something in progress: stop removes the timer, and AwaitTimers does not count it
// (AwaitGuards does), so that a test waiting for the code under test to be idle is not answered by a limit that is
// about to be given up.
func (c *FakeClock) NewTimer(d time.Duration) (<-chan time.Time, func()) {
	ch, t := c.add(d, true)
	return ch, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.timers = slices.DeleteFunc(c.timers, func(x fakeTimer) bool { return x.c == t.c })
	}
}

func (c *FakeClock) add(d time.Duration, guard bool) (<-chan time.Time, fakeTimer) {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := fakeTimer{at: c.now.Add(d), c: make(chan time.Time, 1), guard: guard}
	if d <= 0 {
		t.c <- c.now
		return t.c, t
	}
	c.timers = append(c.timers, t)
	close(c.changed)
	c.changed = make(chan struct{})
	return t.c, t
}

// Advance moves the clock forward and fires the timers that come due.
func (c *FakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	c.timers = slices.DeleteFunc(c.timers, func(t fakeTimer) bool {
		due := !t.at.After(c.now)
		if due {
			t.c <- c.now
		}
		return due
	})
}

// AwaitTimers waits until at least n timers have been asked for and have not come due, so that a test knows the code
// under test is waiting before it calls Advance. A timer its asker stopped listening to still counts until it is due.
func (c *FakeClock) AwaitTimers(ctx context.Context, n int) error { return c.await(ctx, n, false) }

// AwaitGuards is AwaitTimers for the timers made by NewTimer.
func (c *FakeClock) AwaitGuards(ctx context.Context, n int) error { return c.await(ctx, n, true) }

func (c *FakeClock) await(ctx context.Context, n int, guard bool) error {
	for {
		c.mu.Lock()
		pending, changed := 0, c.changed
		for _, t := range c.timers {
			if t.guard == guard {
				pending++
			}
		}
		c.mu.Unlock()
		if pending >= n {
			return nil
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
