package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"

	"github.com/nesolva/localci/internal/capacity"
	"github.com/nesolva/localci/internal/config"
	"github.com/nesolva/localci/internal/exec"
	"github.com/nesolva/localci/internal/flock"
	"github.com/nesolva/localci/internal/notify"
	"github.com/nesolva/localci/internal/server"
	"github.com/nesolva/localci/internal/store"
)

func init() {
	register("serve", "run the dashboard, the local API, the suite runner and the pull request watcher", false, cmdServe)
}

func cmdServe(args []string, stdout, stderr io.Writer) int {
	var dataDir *string
	eff, _, code := load("serve", args, stderr, func(fs *flag.FlagSet) {
		dataDir = fs.String("data-dir", "", "where state, logs and the token live (default: the standard location)")
	})
	if eff == nil {
		return code
	}
	if *dataDir == "" {
		*dataDir = config.DataDir()
	}
	// A relative path would mean something else after a `cd`, and the socket, the lock and the database must
	// agree on one place.
	abs, err := filepath.Abs(*dataDir)
	if err != nil {
		return die(stderr, "localci: --data-dir:", exitUsage, err)
	}
	*dataDir = abs
	// One serve per data dir: the lock comes before anything is touched, the socket included, so a second serve
	// can never unlink the first one's socket.
	unlock, err := lockServe(*dataDir)
	if err != nil {
		return die(stderr, "localci:", exitInfra, err)
	}
	defer unlock()
	if len(eff.Repos) == 0 {
		fmt.Fprintln(stderr, "localci: no `repos` in the config: pull requests are not watched, `localci run` still works")
	}
	// Under a Linux user service the orphans of a run are adopted by the service manager, out of a run's cleanup's
	// reach: adopt them here instead. Nothing happens on macOS.
	exec.BecomeSubreaper()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	machine := capacity.Detect(ctx)
	// Inside a lease, serve works within what the lease holds instead of waiting for it.
	shared, err := joinMachine(&eff.Config)
	if err != nil {
		return die(stderr, "localci:", exitInfra, err)
	}
	// Read now: once an update has replaced the file, the system may no longer know this process's executable by name.
	exe, _ := os.Executable()
	var next atomic.Pointer[string] // the executable to go on as, once an update asks for it
	err = server.Start(ctx, server.Options{
		Version: versionString(),
		Exe:     exe,
		Restart: func(path string) {
			if ctx.Err() == nil { // told to stop meanwhile, it stops
				next.Store(&path)
				stop()
			}
		},
		Config:   eff,
		DataDir:  *dataDir,
		Machine:  machine,
		Log:      log.New(stderr, "", log.LstdFlags),
		Notifier: notify.New(),
		Shared:   shared,
		Probe:    hostProbe,
		Clock:    hostClock,
		Reload: func() (*config.Effective, error) {
			return eff, nil
		},
	})
	if err != nil {
		return die(stderr, "localci:", exitInfra, err)
	}
	if path := next.Load(); path != nil {
		unlock()
		// The same process goes on as the new version: a service manager sees no exit, and a terminal keeps its job.
		return die(stderr, "localci: restart after the update:", exitInfra, syscall.Exec(*path, os.Args, os.Environ()))
	}
	return exitOK
}

// serveLock is the lock file of a data directory's serve; it holds the pid of the process that has it.
const serveLock = "serve.lock"

// lockServe takes the data directory's serve lock for the life of the process (the kernel drops it when the
// process exits, however it exits). When another serve has it, the error says which process.
func lockServe(dataDir string) (func(), error) {
	if err := store.Harden(dataDir); err != nil {
		return nil, fmt.Errorf("data directory %s: %w", dataDir, err)
	}
	path := filepath.Join(dataDir, serveLock)
	unlock, err := flock.TryLock(path)
	if errors.Is(err, flock.ErrBusy) {
		if b, _ := os.ReadFile(path); strings.TrimSpace(string(b)) != "" {
			return nil, fmt.Errorf("already running (pid %s)", strings.TrimSpace(string(b)))
		}
		return nil, errors.New("already running")
	}
	if err != nil {
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	// Best effort: the lock is what counts, the pid only tells the next serve whom to look for.
	_ = os.WriteFile(path, []byte(strconv.Itoa(os.Getpid())+"\n"), store.FileMode)
	_ = os.Chmod(path, store.FileMode)
	return unlock, nil
}
