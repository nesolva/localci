package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	osexec "os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unicode"

	"golang.org/x/sys/unix"

	"github.com/nesolva/localci/internal/capacity"
	"github.com/nesolva/localci/internal/config"
	"github.com/nesolva/localci/internal/machine"
	"github.com/nesolva/localci/internal/machine/state"
	"github.com/nesolva/localci/internal/sched"
)

func init() {
	register("lease", "run a command once the machine has room for it", false, cmdLease)
}

const leaseUsage = "usage: localci lease [--cpus N] [--mem S] [--docker-mem S] [--label L] [--timeout D] -- <command> [args…]"

// envLease tells a command which lease it runs inside: the id of the lease's reservation in the machine's account.
const envLease = "LOCALCI_LEASE"

// What a shell answers for a command it cannot start.
const (
	exitNotRunnable = 126
	exitNotFound    = 127
)

var (
	// hostProbe and hostClock are what lease and serve read the machine with; tests give them fakes. nil: this machine.
	hostProbe machine.Probe
	hostClock machine.Clock
	// leaseSayEvery is how often a waiting lease looks at why it waits; tests shorten it.
	leaseSayEvery = time.Second
)

func cmdLease(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("localci lease", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() {
		fmt.Fprintln(stderr, leaseUsage)
		flags.PrintDefaults()
	}
	cpus := flags.Int("cpus", 1, "CPUs the command needs")
	mem := flags.String("mem", "0", "memory it needs, such as 2GiB")
	dockerMem := flags.String("docker-mem", "0", "memory of the Docker VM its containers need")
	label := flags.String("label", "", "name shown to whoever waits behind it (default: the command's name)")
	timeout := flags.Duration("timeout", 0, "give up waiting after this long (exit 4); 0 waits for as long as it takes")
	path := flags.String("config", "", "config file (default ~/.config/localci/config.yaml)")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return exitUsage
	}
	// The `--` is required: everything after it is the command's, its flags included.
	argv := flags.Args()
	if n := len(args) - len(argv); len(argv) == 0 || n == 0 || args[n-1] != "--" {
		fmt.Fprintln(stderr, leaseUsage)
		return exitUsage
	}
	req := sched.Request{Label: *label, Cost: sched.Cost{CPUs: *cpus}}
	if req.Label == "" {
		req.Label = filepath.Base(argv[0]) // never its arguments: they can hold anything
	}
	var err error
	if *cpus < 0 || *cpus > 1<<20 {
		err = fmt.Errorf("--cpus %d is out of range", *cpus)
	} else if *timeout < 0 {
		err = fmt.Errorf("--timeout %s is below zero", *timeout)
	} else if req.Memory, err = config.ParseSize(*mem); err != nil {
		err = fmt.Errorf("--mem: %w", err)
	} else if req.Docker, err = config.ParseSize(*dockerMem); err != nil {
		err = fmt.Errorf("--docker-mem: %w", err)
	}
	if err != nil {
		fmt.Fprintln(stderr, "localci lease:", err)
		return exitUsage
	}
	// A command that cannot be started is not worth a place in line.
	program, err := osexec.LookPath(argv[0])
	if err != nil {
		fmt.Fprintln(stderr, "localci lease:", err)
		return notStarted(err)
	}

	parent, err := parentLease()
	if err != nil {
		fmt.Fprintln(stderr, "localci lease: cannot reserve:", err)
		return exitInfra
	}
	signals := catchSignals()
	defer signal.Stop(signals)

	id := os.Getenv(envLease) // inside a lease nothing new is taken: the command works within what that one holds
	release := func() {}
	if parent == nil {
		g, code, sig := takeLease(req, *timeout, *path, signals, stderr)
		if g == nil {
			dieBy(sig, false)
			return code
		}
		id, release = g.ID(), g.Release
	}
	code, sig, terminal := runLeased(program, argv, id, signals, stdout, stderr)
	release()
	// An interrupt typed at the terminal reached the command only; whoever else waits for it has to hear of it too.
	dieBy(sig, terminal && sig == syscall.SIGINT)
	return code
}

func notStarted(err error) int {
	if errors.Is(err, osexec.ErrNotFound) || errors.Is(err, fs.ErrNotExist) {
		return exitNotFound
	}
	return exitNotRunnable
}

// takeLease waits in the machine's line until req fits, saying why and who holds the machine. With no grant it returns
// the exit code, and the signal when one ended the wait.
func takeLease(req sched.Request, timeout time.Duration, path string, signals <-chan os.Signal, stderr io.Writer) (*sched.Grant, int, syscall.Signal) {
	logf := func(format string, args ...any) {
		fmt.Fprintf(stderr, "localci lease: "+format+"\n", args...)
	}
	probe, clock := hostProbe, hostClock
	if clock == nil {
		clock = machine.SystemClock
	}
	if probe == nil {
		probe = machine.New(clock)
	}
	// Only the machine's size is wanted here, and a partial reading is fine: what is missing stays unknown.
	smp, _ := probe.Read(context.Background())
	total, _ := smp.MemTotal.Get()
	// Not `load`: that one asks Docker through a child process, which admission must not need.
	eff, err := config.Load(config.Options{Path: path, Machine: capacity.Machine{CPUs: runtime.NumCPU(), TotalMemory: total}})
	if err != nil {
		fmt.Fprintln(stderr, err)
		return nil, exitUsage, 0
	}
	account := state.Default()
	if err := writable(account); err != nil {
		logf("cannot reserve: the machine's shared account cannot be used: %v", err)
		return nil, exitInfra, 0
	}

	// A lease holds the line whatever capacity.gate says about localci's own runs: asking for it is asking to wait.
	c := eff.Config
	c.Capacity.Gate = "on"
	opts := append(workerGate(c), sched.WithMemoryLimit(c.Capacity.Memory), sched.WithShared(account, logf))
	if c.Capacity.MemoryUnknown {
		opts = append(opts, sched.WithMemoryUnknown())
	}
	s := sched.New(c.Capacity.CPUs, c.Capacity.Memory).WithMachine(probe, clock, opts...)

	type answer struct {
		g   *sched.Grant
		err error
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	got := make(chan answer, 1)
	go func() {
		g, err := s.AdmitGrant(ctx, req)
		got <- answer{g, err}
	}()
	leave := func() {
		cancel()
		if a := <-got; a.g != nil {
			a.g.Release()
		}
	}
	var deadline <-chan time.Time
	if timeout > 0 {
		deadline = time.After(timeout)
	}
	look := time.NewTicker(leaseSayEvery)
	defer look.Stop()
	said := ""
	for {
		select {
		case a := <-got:
			switch {
			case a.err != nil: // cannot happen: only leave cancels
				logf("cannot reserve: %v", a.err)
				return nil, exitInfra, 0
			case a.g.ID() == "":
				a.g.Release()
				logf("cannot reserve: the reservation could not be written to the machine's shared account")
				return nil, exitInfra, 0
			}
			if note := a.g.Note(); note != "" {
				logf("%s", note)
			}
			return a.g, exitOK, 0
		case sig := <-signals:
			leave()
			n := sig.(syscall.Signal)
			return nil, 128 + int(n), n
		case <-deadline:
			sayWaiting(s, said, stderr)
			leave()
			logf("timed out after %s waiting for the machine", timeout)
			return nil, exitTimeout, 0
		case <-look.C:
			said = sayWaiting(s, said, stderr)
		}
	}
}

// writable says whether a reservation can be written to the account. It does not wait: one that another holds is in use.
func writable(a *state.Account) error {
	tx, err := a.Begin()
	if errors.Is(err, state.ErrBusy) {
		return nil
	}
	if err != nil {
		return err
	}
	defer tx.End()
	h, err := tx.Queue("")
	if err == nil {
		h.Release()
	}
	return err
}

// sayWaiting prints why the lease waits and who holds the machine, once for every wording of the reason and set of
// holders: a new figure is not news. It returns what to compare the next look with.
func sayWaiting(s *sched.Scheduler, said string, w io.Writer) string {
	q := s.Stats().Queue
	if len(q) == 0 || q[0].Detail == "" {
		return said
	}
	news := strings.Map(func(r rune) rune {
		if unicode.IsDigit(r) {
			return -1
		}
		return r
	}, q[0].Detail)
	var holders []string
	for _, e := range s.LastSeen() {
		if e.Problem == nil { // one that cannot be read is named by the reason itself
			news += " " + e.ID
			holders = append(holders, holderText(e))
		}
	}
	if news == said {
		return said
	}
	why := q[0].Detail
	if !strings.HasPrefix(why, "waiting") {
		why = "waiting: " + why
	}
	fmt.Fprintf(w, "localci lease: %s\n", printable(why))
	for _, h := range holders {
		fmt.Fprintf(w, "localci lease: held by %s\n", h)
	}
	return news
}

// holderText is one reservation of another: its label, the process that has it and what it holds.
func holderText(e state.Entry) string {
	name := printable(e.Label) // written by another process
	if name == "" {
		name = "unnamed work"
	}
	// The id of a reservation is r-<pid>-<random>.
	if parts := strings.Split(e.ID, "-"); len(parts) == 3 {
		name += " (pid " + printable(parts[1]) + ")"
	}
	cpus := fmt.Sprintf("%g CPUs", float64(e.Cost.MilliCPUs)/1000)
	if e.Cost.MilliCPUs == 1000 {
		cpus = "1 CPU"
	}
	out := fmt.Sprintf("%s: %s, %s of memory", name, cpus, config.FormatSize(e.Cost.Memory))
	if e.Cost.Docker > 0 {
		out += ", " + config.FormatSize(e.Cost.Docker) + " of Docker memory"
	}
	return out
}

// parentLease is what the lease this process runs inside holds; nil outside one. A lease that is gone is an error:
// whoever counts on it would run on a machine that holds nothing for them.
func parentLease() (*state.Reservation, error) {
	id := os.Getenv(envLease)
	if id == "" {
		return nil, nil
	}
	account := state.Default()
	for {
		tx, err := account.Begin()
		if errors.Is(err, state.ErrBusy) {
			account.Wait()
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("%s=%q cannot be looked up: %w", envLease, id, err)
		}
		v, err := tx.View()
		tx.End()
		if err != nil {
			return nil, fmt.Errorf("%s=%q cannot be looked up: %w", envLease, id, err)
		}
		for _, e := range v.Others {
			if e.ID == id && e.Problem == nil {
				return &e.Reservation, nil
			}
		}
		return nil, fmt.Errorf("%s=%q names no lease that is held: it has ended, or %s is not the directory it was taken in; "+
			"unset %s to run outside a lease", envLease, id, state.EnvDir, envLease)
	}
}

// joinMachine is how serve and worker take part in the machine's account. Outside a lease they share it. Inside one
// they take nothing new, for what they would wait for is held by the lease above them, and c is cut to what it holds.
func joinMachine(c *config.Config) (*state.Account, error) {
	parent, err := parentLease()
	if err != nil {
		return nil, err
	}
	if parent == nil {
		return state.Default(), nil
	}
	if cpus := max(parent.Cost.MilliCPUs/1000, 1); c.Capacity.CPUs == 0 || cpus < c.Capacity.CPUs {
		c.Capacity.CPUs = cpus
	}
	// A lease that named no memory holds none, so it says nothing about how much may be used.
	if m := parent.Cost.Memory; m > 0 && (c.Capacity.Memory == 0 || m < c.Capacity.Memory) {
		c.Capacity.Memory, c.Capacity.MemoryUnknown = m, false
	}
	return nil, nil
}

// catchSignals is the signals lease passes on. One that was ignored from above (nohup) stays ignored, for the command
// too.
func catchSignals() chan os.Signal {
	ch := make(chan os.Signal, 16)
	for _, s := range []os.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT, syscall.SIGUSR1, syscall.SIGUSR2} {
		if !signal.Ignored(s) {
			signal.Notify(ch, s)
		}
	}
	return ch
}

// runLeased runs the command in a process group of its own, passes it the signals lease gets and returns how it ended:
// its exit code, and the signal when one killed it. Processes it leaves behind are not touched. terminal says that the
// command's group had the terminal, which lease then takes back.
func runLeased(program string, argv []string, id string, signals <-chan os.Signal, stdout, stderr io.Writer) (code int, killed syscall.Signal, terminal bool) {
	cmd := &osexec.Cmd{Path: program, Args: argv, Env: append(os.Environ(), envLease+"="+id),
		Stdin: os.Stdin, Stdout: stdout, Stderr: stderr, SysProcAttr: &syscall.SysProcAttr{Setpgid: true}}
	// A group of its own is in the background of the terminal, where reading from it would stop the command for ever.
	// So it gets the terminal when both its input and its output are the terminal; with the output piped, what reads
	// the pipe may want the terminal too (a pager), and the command reads nothing instead.
	front, in := terminalGroup(os.Stdin)
	_, out := terminalGroup(os.Stdout)
	terminal = in && out && front == syscall.Getpgrp()
	if in && !terminal {
		cmd.Stdin = nil
	}
	if terminal {
		cmd.SysProcAttr.Foreground, cmd.SysProcAttr.Ctty = true, int(os.Stdin.Fd())
		// Ignored by the command too: stopped, it would keep its reservation and leave the shell waiting for lease.
		signal.Ignore(syscall.SIGTSTP)
		defer func() {
			signal.Ignore(syscall.SIGTTOU) // taking the terminal back is done from the background
			_ = unix.IoctlSetPointerInt(int(os.Stdin.Fd()), unix.TIOCSPGRP, front)
			signal.Reset(syscall.SIGTTOU, syscall.SIGTSTP)
		}()
	}
	if err := cmd.Start(); err != nil {
		fmt.Fprintln(stderr, "localci lease:", err)
		return notStarted(err), 0, terminal
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	for {
		select {
		case s := <-signals:
			_ = syscall.Kill(-cmd.Process.Pid, s.(syscall.Signal)) // the group may be gone already
		case err := <-done:
			if cmd.ProcessState == nil {
				fmt.Fprintln(stderr, "localci lease:", err)
				return exitInfra, 0, terminal
			}
			if ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
				return 128 + int(ws.Signal()), ws.Signal(), terminal
			}
			return cmd.ProcessState.ExitCode(), 0, terminal
		}
	}
}

// terminalGroup is the process group in the foreground of the terminal that f is; ok is false when f is no terminal.
func terminalGroup(f *os.File) (group int, ok bool) {
	// Only a device is asked: on macOS a pipe answers the question too.
	if fi, err := f.Stat(); err != nil || fi.Mode()&os.ModeCharDevice == 0 {
		return 0, false
	}
	group, err := unix.IoctlGetInt(int(f.Fd()), unix.TIOCGPGRP)
	return group, err == nil
}

// dieBy ends lease by the signal that ended its command or its wait, so that whoever started it sees a signal and not
// a number: a shell stops a loop on an interrupt only then. Only the signals a Go program dies of without a dump; for
// the others, and for one that is ignored, the caller exits with 128 plus the signal. group sends it to lease's whole
// process group, as the terminal would have.
func dieBy(sig syscall.Signal, group bool) {
	if sig != syscall.SIGINT && sig != syscall.SIGTERM && sig != syscall.SIGHUP {
		return
	}
	signal.Reset(sig)
	pid := os.Getpid()
	if group {
		pid = 0
	}
	if syscall.Kill(pid, sig) == nil {
		time.Sleep(time.Second) // it is on its way
	}
}
