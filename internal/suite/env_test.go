package suite

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nesolva/localci/internal/exec"
	"github.com/nesolva/localci/internal/shard"
)

// envExecution is a run that can open environments: its databases come from db and its stack is the services given.
func envExecution(t *testing.T, db shard.DB, stack ...Service) *execution {
	t.Helper()
	g := newRig(t, fakeSuite(""), []string{"pass1"}, 4)
	ctx, cancel := context.WithCancelCause(context.Background())
	t.Cleanup(func() { cancel(nil) })
	return &execution{r: g.r, j: &job{}, suite: &Suite{Name: "e2e", Stack: stack}, id: "5",
		ctx: ctx, bg: context.Background(), cancel: cancel, logDir: t.TempDir(),
		dirs: map[string]string{"acme/web": t.TempDir()}, envOf: map[string]*shardEnv{},
		db: &dbSet{drv: shard.Track(db, t.TempDir()), tpl: "tpl",
			urlFor: func(name string) (string, error) { return "db://" + name, nil }}}
}

// stoppedDB stops the environment while its database is being cloned, and like createdb leaves the database behind
// when the clone itself is cut off.
type stoppedDB struct {
	*nameDB
	stop func()
}

func (d *stoppedDB) Clone(ctx context.Context, template, name string) error {
	d.stop()
	err := d.nameDB.Clone(context.Background(), template, name)
	return errors.Join(err, ctx.Err())
}

// An environment that is given up while it opens (a lane that is no longer wanted) is not a broken stack: nothing
// of it stays and the run goes on.
func TestOpenEnvCancelledWhileItOpensLeavesNothing(t *testing.T) {
	check := func(t *testing.T, ex *execution, db *nameDB, err error) {
		t.Helper()
		var broken *stackError
		if err == nil || errors.As(err, &broken) {
			t.Errorf("err = %v, want the cancellation", err)
		}
		if ex.infra != "" || ex.ctx.Err() != nil {
			t.Errorf("the run was marked %q, its context %v", ex.infra, ex.ctx.Err())
		}
		db.mu.Lock()
		defer db.mu.Unlock()
		if len(db.live) != 0 {
			t.Errorf("databases left: %v", db.live)
		}
	}

	t.Run("while a service starts", func(t *testing.T) {
		pids := filepath.Join(t.TempDir(), "pids")
		service := func(name, ready string) Service {
			return Service{Name: name, Repo: "acme/web", Ready: Ready{Log: ready},
				Run: fmt.Sprintf(`echo $$ >> %q; echo up; exec sleep 300`, pids)}
		}
		db := &nameDB{live: map[string]bool{}}
		ex := envExecution(t, db, service("app", "^up"), service("worker", "^never"))
		ctx, stop := context.WithCancel(ex.ctx)
		defer stop()
		done := make(chan error, 1)
		go func() {
			_, err := ex.openEnvIn(ctx, 3, nil, &ex.mem, 0)
			done <- err
		}()
		waitFor(t, "the second service to start", func() bool { return len(pidsIn(pids)) == 2 })
		stop()
		check(t, ex, db, <-done)
		for _, p := range pidsIn(pids) {
			waitFor(t, "a stack process to end", func() bool { return !alive(p) })
		}
		// A service that the cancellation takes down is reported from its own goroutine, at any time.
		(&shardEnv{ex: ex, ctx: ctx}).serviceDied("app", exec.Result{})
		check(t, ex, db, ctx.Err())
	})

	t.Run("while the database is cloned", func(t *testing.T) {
		db := &stoppedDB{nameDB: &nameDB{live: map[string]bool{}}}
		ex := envExecution(t, db)
		ctx, stop := context.WithCancel(ex.ctx)
		db.stop = stop
		_, err := ex.openEnvIn(ctx, 3, nil, &ex.mem, 0)
		check(t, ex, db.nameDB, err)
	})
}

// A stack that does not start is the caller's to judge; openEnv, which every shard of a run uses, makes it the
// run's infrastructure failure.
func TestOpenEnvBrokenStackMarksTheRunOnlyThroughOpenEnv(t *testing.T) {
	db := &nameDB{live: map[string]bool{}}
	ex := envExecution(t, db, Service{Name: "app", Repo: "acme/web", Run: "exit 3", Ready: Ready{Log: "^up"}})

	_, err := ex.buildEnv(ex.ctx, 2, nil, &ex.mem, 0)
	var broken *stackError
	if !errors.As(err, &broken) || !strings.HasPrefix(broken.reason, "stack app did not start: ") {
		t.Fatalf("err = %v, want the reason the stack did not start", err)
	}
	if ex.infra != "" {
		t.Fatalf("buildEnv marked the run: %q", ex.infra)
	}
	if _, err := ex.openEnv(ex.ctx, 3, nil); err == nil || ex.infra != broken.reason {
		t.Errorf("openEnv: err %v, run marked %q, want %q", err, ex.infra, broken.reason)
	}
	if len(db.live) != 0 {
		t.Errorf("databases left: %v", db.live)
	}
}

// A lane added to a tenant run after it was planned has a number past the planned ones: it runs on the shared stack
// all the same, instead of starting a stack and a database of its own.
func TestOpenEnvPastThePlannedLanesBorrowsTheSharedStack(t *testing.T) {
	db := &nameDB{live: map[string]bool{}}
	ex := envExecution(t, db, Service{Name: "app", Repo: "acme/web", Run: "exit 3", Ready: Ready{Log: "^up"}})
	ex.iso = &isoRun{nShared: 1, shared: "shared",
		stack: &shardEnv{ex: ex, ports: map[string]int{"app": 4000}, dbName: "shared", dbURL: "db://shared"}}

	e, err := ex.openEnv(ex.ctx, 3, nil)
	if err != nil {
		t.Fatalf("lane 3 started a stack of its own: %v", err)
	}
	defer e.close()
	if e.n != 3 || !e.shared || e.dbName != "shared" || e.ports["app"] != 4000 || len(db.live) != 0 {
		t.Errorf("lane %d: shared %v, database %s, ports %v, clones %v", e.n, e.shared, e.dbName, e.ports, db.live)
	}
}
