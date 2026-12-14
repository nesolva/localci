package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/nesolva/localci/internal/event"
	"github.com/nesolva/localci/internal/machine"
	"github.com/nesolva/localci/internal/machine/state"
	"github.com/nesolva/localci/internal/sched"
	"github.com/nesolva/localci/internal/server"
	"github.com/nesolva/localci/internal/store"
)

// sharedServe is a serve on the account in LOCALCI_MACHINE_DIR, with runs in its store under these ids.
func sharedServe(t *testing.T, runs map[string]string) (string, *sched.Scheduler) {
	t.Helper()
	clock := machine.NewFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	probe := machine.NewFake(clock, machine.Sample{Load1: machine.Known(1.0),
		MemTotal: machine.Known(uint64(16 << 30)), MemAvailable: machine.Known(uint64(12 << 30))})
	sc := sched.New(8, 12<<30).WithMachine(probe, clock, sched.WithShared(state.Default(), nil))
	st, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	for id, s := range runs {
		if err := st.PutRun(t.Context(), store.Run{ID: id, Suite: "acme", Kind: store.KindSuite, State: s}); err != nil {
			t.Fatal(err)
		}
	}
	srv := server.New(server.Deps{Store: st, Bus: event.NewBus(), Sched: sc, DataDir: t.TempDir(), Token: "t",
		OthersWait: 50 * time.Millisecond})
	return onSocket(t, srv.SocketHandler()), sc
}

func admit(t *testing.T, sc *sched.Scheduler, label string, cpus int, memory uint64) {
	t.Helper()
	g, err := sc.AdmitGrant(t.Context(), sched.Request{Label: label, Cost: sched.Cost{CPUs: cpus, Memory: memory}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(g.Release)
}

// linesStarting are the lines of out that start with prefix, each with how many times it is there.
func linesStarting(out, prefix string) map[string]int {
	lines := map[string]int{}
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, prefix) {
			lines[l]++
		}
	}
	return lines
}

func TestQueueMachineTwoServesAndALease(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(state.EnvDir, dir)
	a, schedA := sharedServe(t, map[string]string{"41": store.StateRunning})
	b, schedB := sharedServe(t, map[string]string{"57": store.StateRunning, "58": store.StateQueued})
	admit(t, schedA, "41", 2, 1<<30)

	for _, cmd := range []string{"queue", "status"} {
		if out, errb, code := cli(t, a, cmd); code != 0 || strings.Contains(out, "other localci") {
			t.Fatalf("%s with nobody else: exit %d, stderr %q\n%s", cmd, code, errb, out)
		}
	}

	admit(t, schedB, "57", 1, 512<<20)
	lease := state.Open(dir)
	tx, err := lease.Begin()
	if err != nil {
		t.Fatal(err)
	}
	held, err := tx.Reserve(state.Reservation{Label: "go test ./...", Cost: state.Cost{MilliCPUs: 4000, Memory: 3 << 30}})
	tx.End()
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()
	// An owner that died leaves its file behind, unlocked.
	dead := `{"label":"gone","cost":{"milli_cpus":1000,"memory":1,"docker":0},"observed":0,"alone":false}`
	if err := os.WriteFile(filepath.Join(dir, "r-1-dead"), []byte(dead), 0o600); err != nil {
		t.Fatal(err)
	}

	// The second serve has one more run, which does not fit, so it stands in line; a second lease stands behind it.
	ctx, cancel := context.WithCancel(t.Context())
	left := make(chan struct{})
	go func() {
		defer close(left)
		schedB.AdmitGrant(ctx, sched.Request{Label: "58", Cost: sched.Cost{CPUs: 8}})
	}()
	defer func() { cancel(); <-left }()
	for deadline := time.Now().Add(5 * time.Second); ; runtime.Gosched() {
		if q := schedB.Stats().Queue; len(q) == 1 && q[0].Detail != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the run that does not fit is not in line")
		}
	}
	tx, err = lease.Begin()
	if err != nil {
		t.Fatal(err)
	}
	ticket, err := tx.Queue("acme lease")
	tx.End()
	if err != nil {
		t.Fatal(err)
	}
	defer ticket.Release()

	leased := "other localci · holds 4 CPUs, 3.0 GiB · go test ./..."
	for _, c := range []struct {
		name, url string
		runs      []string
		others    []string
	}{
		{"first", a, []string{"#41 "}, []string{
			"other localci · holds 1 CPU, 512 MiB · 57", leased,
			"other localci · waiting: first in line · 58", "other localci · waiting: 1 ahead · acme lease"}},
		{"second", b, []string{"#57 ", "#58 "}, []string{
			"other localci · holds 2 CPUs, 1.0 GiB · 41", leased,
			// Its own run stands before the lease, though it is not listed as another's.
			"other localci · waiting: 1 ahead · acme lease"}},
	} {
		for _, cmd := range []string{"queue", "status"} {
			out, errb, code := cli(t, c.url, cmd)
			if code != 0 {
				t.Fatalf("%s %s: exit %d: %s", c.name, cmd, code, errb)
			}
			want := map[string]int{}
			for _, l := range c.others {
				want[l] = 1
			}
			if got := linesStarting(out, "other localci"); fmt.Sprint(got) != fmt.Sprint(want) {
				t.Errorf("%s %s: others %v, want %v\n%s", c.name, cmd, got, want, out)
			}
			for _, run := range c.runs {
				if n := len(linesStarting(out, run)); n != 1 {
					t.Errorf("%s %s: %d rows of run %s\n%s", c.name, cmd, n, run, out)
				}
			}
			jsonOut, _, _ := cli(t, c.url, cmd, "--json")
			if n := len(linesStarting(jsonOut, `{"type":"holder",`)); n != len(c.others) {
				t.Errorf("%s %s --json: %d holders, want %d\n%s", c.name, cmd, n, len(c.others), jsonOut)
			}
		}
	}
}

// Another that stays inside the account (stopped, say) does not take the serve's own runs with it: the list gives up
// after a short while and says so, which is not the same as nobody else.
func TestQueueMachineBusyAccount(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(state.EnvDir, dir)
	url, _ := sharedServe(t, map[string]string{"41": store.StateRunning})
	tx, err := state.Open(dir).Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.End()

	for _, cmd := range []string{"queue", "status"} {
		out, errb, code := cli(t, url, cmd)
		if code != 0 {
			t.Fatalf("%s: exit %d: %s", cmd, code, errb)
		}
		want := map[string]int{"other localci: the shared account is busy": 1}
		if got := linesStarting(out, "other localci"); fmt.Sprint(got) != fmt.Sprint(want) || len(linesStarting(out, "#41 ")) != 1 {
			t.Errorf("%s:\n%s", cmd, out)
		}
		jsonOut, _, _ := cli(t, url, cmd, "--json")
		if !strings.Contains(jsonOut, `{"type":"holder","label":"","state":"unknown",`) {
			t.Errorf("%s --json:\n%s", cmd, jsonOut)
		}
	}
}

// What another process wrote is cleaned before it reaches the terminal, an entry that cannot be read is said, and
// status stays one screen however many there are.
func TestQueueMachineRowsAreSafeAndBounded(t *testing.T) {
	others := []server.Holder{
		{Label: "\x1b[31mred\nsecond\u202eline", State: "running", Alone: true},
		{State: "unreadable", Problem: "/x/r-1-\x1b]0;t\x07: larger than 4096 bytes"},
	}
	for i := range 12 {
		others = append(others, server.Holder{Label: fmt.Sprintf("job %d", i), State: "running", MilliCPUs: 500, Docker: 2 << 30})
	}
	var runs []server.Run
	for range 9 {
		runs = append(runs, queuedRun())
	}
	routes := fixtureRoutes()
	routes["GET /api/queue"] = server.Queue{Runs: runs, Others: others}
	url := fake(t, routes)

	queue, _, _ := cli(t, url, "queue")
	status, _, _ := cli(t, url, "status")
	for _, out := range []string{queue, status} {
		for _, r := range out {
			if r < 0x20 && r != '\n' || r == 0x7f || r == '\u202e' {
				t.Fatalf("control character %q in %q", r, out)
			}
		}
		if !strings.Contains(out, "other localci · running · runs alone · ") {
			t.Errorf("no row for the one that holds no figure:\n%s", out)
		}
	}
	if !strings.Contains(queue, "other localci · unreadable entry, counts as the whole machine · /x/r-1-") ||
		!strings.Contains(queue, "other localci · holds 0.5 CPUs, 2.0 GiB Docker · job 7\n4 more on this machine: localci queue --all\n") {
		t.Errorf("queue:\n%s", queue)
	}
	if lines := strings.Count(status, "\n"); lines > listLines || !strings.Contains(status, "13 more on this machine") {
		t.Errorf("status is %d lines:\n%s", lines, status)
	}
	all, _, _ := cli(t, url, "queue", "--all")
	if n := len(linesStarting(all, "other localci")); !strings.Contains(all, "job 11") || n != len(others) {
		t.Errorf("queue --all shows %d of %d:\n%s", n, len(others), all)
	}
}
