//go:build unix

package state_test

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nesolva/localci/internal/machine"
	"github.com/nesolva/localci/internal/machine/state"
	"github.com/nesolva/localci/internal/sched"
)

const gib = 1 << 30

// calm is a 16 GiB machine with 11 GiB free and nothing wrong: its reserve is 2 GiB, so 14 GiB may be used.
func calm() machine.Sample {
	return machine.Sample{
		Load1:        machine.Known(1.0),
		MemTotal:     machine.Known(uint64(16 * gib)),
		MemAvailable: machine.Known(uint64(11 * gib)),
		SwapOutBytes: machine.Known(uint64(0)),
		Pressure:     machine.Pressure{Level: machine.Known(machine.PressureNormal)},
	}
}

const helperEnv = "STATE_TEST_HELPER_CPUS"

// TestMain also is the other localci of the tests that need more than one process: with helperEnv set it is a
// scheduler on a calm machine, sharing the account of LOCALCI_MACHINE_DIR, driven over stdin.
func TestMain(m *testing.M) {
	if n, err := strconv.Atoi(os.Getenv(helperEnv)); err == nil {
		helper(n, os.Stdin, os.Stdout)
		os.Exit(0)
	}
	// No test may reach the real account of whoever runs them.
	dir, err := os.MkdirTemp("", "machine")
	if err != nil {
		panic(err)
	}
	os.Setenv(state.EnvDir, dir)
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// helper runs one command per line: `admit <label> <cpus> <GiB>`, `exclusive <label>`, `state <label>`,
// `release <label>`, `cancel <label>`.
func helper(cpus int, in io.Reader, out io.Writer) {
	clock := machine.SystemClock
	s := sched.New(cpus, 0).WithMachine(machine.NewFake(clock, calm()), clock, sched.WithShared(state.Default(), nil))
	var mu sync.Mutex
	grants := map[string]*sched.Grant{}
	cancels := map[string]context.CancelFunc{}
	say := func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		fmt.Fprintf(out, format+"\n", args...)
	}
	ask := func(r sched.Request) {
		ctx, cancel := context.WithCancel(context.Background())
		cancels[r.Label] = cancel
		go func() {
			g, err := s.AdmitGrant(ctx, r)
			if err != nil {
				say("cancelled %s", r.Label)
				return
			}
			mu.Lock()
			grants[r.Label] = g
			mu.Unlock()
			say("admitted %s", r.Label)
		}()
	}
	lines := bufio.NewScanner(in)
	for lines.Scan() {
		f := strings.Fields(lines.Text())
		cmd, label := f[0], f[1]
		switch cmd {
		case "admit":
			n, _ := strconv.Atoi(f[2])
			mem, _ := strconv.Atoi(f[3])
			ask(sched.Request{Label: label, Cost: sched.Cost{CPUs: n, Memory: uint64(mem) * gib}})
		case "exclusive":
			ask(sched.Request{Label: label, Exclusive: true})
		case "state":
			for deadline := time.Now().Add(5 * time.Second); ; runtime.Gosched() {
				mu.Lock()
				running := grants[label] != nil
				mu.Unlock()
				if running {
					say("state %s running", label)
					break
				}
				q := s.Stats().Queue
				i := slices.IndexFunc(q, func(w sched.Waiter) bool { return w.Label == label })
				if i >= 0 && (i > 0 || q[i].Detail != "") {
					say("state %s waits %s: %s", label, q[i].Why, q[i].Detail)
					break
				}
				if time.Now().After(deadline) {
					say("state %s unknown", label)
					break
				}
			}
		case "release":
			mu.Lock()
			g := grants[label]
			delete(grants, label)
			mu.Unlock()
			g.Release()
			say("released %s", label)
		case "cancel":
			cancels[label]()
		}
	}
}

// proc is another localci, as a process of its own.
type proc struct {
	t     *testing.T
	cmd   *exec.Cmd
	in    io.WriteCloser
	lines chan string
	seen  []string // lines read and not asked for yet
}

func spawn(t *testing.T, dir string, cpus int) *proc {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(), state.EnvDir+"="+dir, helperEnv+"="+strconv.Itoa(cpus))
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	p := &proc{t: t, cmd: cmd, in: in, lines: make(chan string, 64)}
	go func() {
		s := bufio.NewScanner(out)
		for s.Scan() {
			p.lines <- s.Text()
		}
		close(p.lines)
	}()
	t.Cleanup(func() {
		cmd.Process.Kill()
		cmd.Wait()
	})
	return p
}

func (p *proc) send(format string, args ...any) {
	p.t.Helper()
	if _, err := fmt.Fprintf(p.in, format+"\n", args...); err != nil {
		p.t.Fatal(err)
	}
}

// line returns the first line that starts with prefix, waiting up to limit for it.
func (p *proc) line(prefix string, limit time.Duration) string {
	p.t.Helper()
	for i, l := range p.seen {
		if strings.HasPrefix(l, prefix) {
			p.seen = slices.Delete(p.seen, i, i+1)
			return l
		}
	}
	deadline := time.After(limit)
	for {
		select {
		case l, ok := <-p.lines:
			if !ok {
				p.t.Fatalf("the process ended before saying %q", prefix)
			}
			if strings.HasPrefix(l, prefix) {
				return l
			}
			p.seen = append(p.seen, l)
		case <-deadline:
			p.t.Fatalf("no %q within %s; said: %q", prefix, limit, p.seen)
		}
	}
}

func (p *proc) admitted(label string) {
	p.t.Helper()
	p.line("admitted "+label, 5*time.Second)
}

// runs asks for label and expects it to start.
func (p *proc) runs(label string, cpus, mem int) {
	p.t.Helper()
	p.send("admit %s %d %d", label, cpus, mem)
	p.admitted(label)
}

// waits asks for what label's line says now and expects it to be waiting; it returns that line.
func (p *proc) waits(label string) string {
	p.t.Helper()
	p.send("state %s", label)
	l := p.line("state "+label+" ", 10*time.Second)
	if !strings.HasPrefix(l, "state "+label+" waits ") {
		p.t.Fatalf("%q, want %s waiting", l, label)
	}
	return l
}

func (p *proc) release(label string) {
	p.t.Helper()
	p.send("release %s", label)
	p.line("released "+label, 5*time.Second)
}

// entries is what is in the account besides the guard.
func entries(t *testing.T, dir string) []string {
	t.Helper()
	des, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, d := range des {
		if d.Name() != "machine.lock" {
			out = append(out, filepath.Join(dir, d.Name()))
		}
	}
	return out
}
