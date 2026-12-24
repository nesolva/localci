package update

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"time"
)

// Phases of an update, in order. Idle is nothing to do, or nothing known.
const (
	Idle       = ""
	Available  = "available"
	Installing = "installing"
	Waiting    = "waiting" // installed; the restart waits for the runs that are going
	Restarting = "restarting"
	Failed     = "failed"
)

// Status is where an update stands.
type Status struct {
	Current string `json:"current"`
	Latest  string `json:"latest,omitempty"` // only when it is newer than Current
	Notes   string `json:"notes,omitempty"`
	Phase   string `json:"phase,omitempty"`
	Error   string `json:"error,omitempty"`
	// Command is what a person has to type because this process may not replace its binary; there is no button then.
	Command string `json:"command,omitempty"`
	// Runs is how many runs a waiting restart is for.
	Runs int `json:"runs,omitempty"`
}

// Options of an Updater.
type Options struct {
	Version string // what runs
	Exe     string // the executable that runs
	DataDir string // the replaced binary is kept here, as localci.previous; "" keeps none
	// Hold keeps runs from starting while on, so that a machine that is always busy gets to restart too. Nil holds nothing.
	Hold func(on bool)
	// Active counts the runs a restart would cut short: the ones Hold keeps from being followed by others, and the rest.
	Active func(context.Context) (holdable, others int, err error)
	// Done ends when the server is told to stop: a restart that still waits is off then. Nil never does.
	Done <-chan struct{}
	// Restart replaces this process by the executable at path. It returns at once.
	Restart func(path string)
	// Changed is called after every change of the status.
	Changed func()
	Logf    func(string, ...any)
}

// Updater follows the releases for a running server.
type Updater struct {
	o Options
	t target

	mu sync.Mutex
	s  Status
}

const (
	checkEvery = 6 * time.Hour
	idleEvery  = time.Second
)

// Runs that Hold does not stop can go on for ever on a busy machine. After holdFor of waiting for nothing else, the
// held ones go ahead for restFor before the next try. Variables for the tests.
var holdFor, restFor = 10 * time.Minute, 10 * time.Minute

// New returns an updater, or nil for a build that is not a release: there is nothing to compare it with.
func New(o Options) *Updater {
	if !Released(o.Version) {
		return nil
	}
	t, err := targetOf(o.Exe)
	if err != nil {
		return nil
	}
	if o.Logf == nil {
		o.Logf = func(string, ...any) {}
	}
	return &Updater{o: o, t: t, s: Status{Current: o.Version, Command: t.manual}}
}

// Status is where the update stands. Safe on a nil Updater.
func (u *Updater) Status() Status {
	if u == nil {
		return Status{}
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.s
}

func (u *Updater) set(change func(*Status)) {
	u.mu.Lock()
	before := u.s
	change(&u.s)
	changed := u.s != before
	u.mu.Unlock()
	if changed && u.o.Changed != nil {
		u.o.Changed()
	}
}

// Watch looks for a release now and every few hours until ctx ends. One that cannot be looked up is tried next time.
func (u *Updater) Watch(ctx context.Context) {
	if u == nil {
		return
	}
	t := time.NewTicker(checkEvery)
	defer t.Stop()
	for {
		if err := u.Check(ctx); err != nil && ctx.Err() == nil {
			u.o.Logf("looking for a new version: %v", err)
		}
		select {
		case <-t.C:
		case <-ctx.Done():
			return
		}
	}
}

// settled says that no update is on its way.
func (s Status) settled() bool { return s.Phase == Idle || s.Phase == Available || s.Phase == Failed }

// Check asks for the latest release once. What an earlier look found and is no longer the latest is forgotten.
func (u *Updater) Check(ctx context.Context) error {
	r, err := Latest(ctx)
	if err != nil {
		return err
	}
	u.set(func(s *Status) {
		switch {
		case !s.settled():
		case !Newer(r.Version, u.o.Version):
			s.Phase, s.Error, s.Latest, s.Notes = Idle, "", "", ""
		default:
			if s.Latest != r.Version {
				s.Phase, s.Error = Available, ""
			}
			s.Latest, s.Notes = r.Version, r.Notes
		}
	})
	return nil
}

// ErrNone is returned by Apply when there is no newer release.
var ErrNone = errors.New("this is the latest version")

// Apply starts the update and returns: it installs the latest release, lets the runs that are going end, starts no other
// and restarts.
// Asking again while one is on its way changes nothing.
func (u *Updater) Apply(ctx context.Context) error {
	if u == nil {
		return errors.New("this build is not a release, so it cannot update itself")
	}
	if u.t.manual != "" {
		return errors.New("this user may not replace " + u.t.path + "; run: " + u.t.manual)
	}
	// What the last look found may be hours old: what is installed is the latest release now.
	if u.Status().settled() {
		if err := u.Check(ctx); err != nil {
			return err
		}
	}
	start, version := false, ""
	u.set(func(s *Status) {
		if s.Latest != "" && (s.Phase == Available || s.Phase == Failed) {
			start, version = true, s.Latest
			s.Phase, s.Error = Installing, ""
		}
	})
	if version == "" && u.Status().Latest == "" {
		return ErrNone
	}
	if start {
		go u.run(context.WithoutCancel(ctx), version)
	}
	return nil
}

func (u *Updater) run(ctx context.Context, version string) {
	ictx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	previous := ""
	if u.o.DataDir != "" {
		previous = filepath.Join(u.o.DataDir, "localci.previous")
	}
	if err := u.t.install(ictx, version, previous); err != nil {
		u.o.Logf("update to %s: %v", version, err)
		u.set(func(s *Status) { s.Phase, s.Error = Failed, err.Error() })
		return
	}
	u.o.Logf("installed %s", version)
	if !u.idle(ctx) {
		return
	}
	u.set(func(s *Status) { s.Phase, s.Runs = Restarting, 0 })
	u.o.Logf("restarting as %s", version)
	u.o.Restart(u.t.restart)
}

// idle waits until no run is active, with new ones held, and says whether it came to that before the server was told to
// stop.
func (u *Updater) idle(ctx context.Context) bool {
	held := false
	var since time.Time // when only runs that cannot be held began to keep the others back, or when those were let go
	hold := func(on bool) {
		held, since = on, time.Now()
		if u.o.Hold != nil {
			u.o.Hold(on)
		}
	}
	hold(true)
	for {
		holdable, others, err := u.o.Active(ctx)
		select {
		case <-u.o.Done:
			return false
		default:
		}
		switch n := holdable + others; {
		case err != nil:
		case n == 0 && held:
			return true
		case n == 0:
			hold(true) // and count again: one may have started just now
			continue
		case held && holdable > 0:
			since = time.Now()
		case held && time.Since(since) >= holdFor:
			hold(false)
		case !held && time.Since(since) >= restFor:
			hold(true)
		}
		u.set(func(s *Status) { s.Phase, s.Runs = Waiting, holdable+others })
		select {
		case <-u.o.Done:
			return false
		case <-time.After(idleEvery):
		}
	}
}

// Install puts the latest release in place of exe without a server, and returns its version.
func Install(ctx context.Context, version, exe string) (string, error) {
	u := New(Options{Version: version, Exe: exe})
	if u == nil {
		return "", fmt.Errorf("%s is not a release, so it cannot update itself", version)
	}
	r, err := Latest(ctx)
	if err != nil {
		return "", err
	}
	if !Newer(r.Version, version) {
		return "", ErrNone
	}
	return r.Version, u.t.install(ctx, r.Version, "")
}
