package main

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"os"
	osexec "os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/nesolva/localci/internal/machine"
	"github.com/nesolva/localci/internal/machine/state"
	"github.com/nesolva/localci/internal/server"
	"github.com/nesolva/localci/internal/worker"
)

// A test binary run as localci gets a machine with nothing else on it, so that what else runs here changes nothing.
func init() {
	if os.Getenv("LOCALCI_TEST_AS_CLI") != "1" {
		os.Unsetenv(envLease) // the tests themselves may run inside a lease
		return
	}
	if os.Getenv("LOCALCI_TEST_ROOMY") == "1" {
		roomy()
	}
}

// roomy gives lease and serve a machine of 16 GiB with 14 free and no load.
func roomy() {
	hostProbe = machine.NewFake(machine.SystemClock, machine.Sample{Load1: machine.Known(0.0),
		MemTotal: machine.Known(uint64(16 << 30)), MemAvailable: machine.Known(uint64(14 << 30)), Docker: machine.DockerAbsent})
	leaseSayEvery = 10 * time.Millisecond
}

// leaseBox sets up 4 CPUs and 8 GiB to lease, with an account of its own, here and in the processes the test starts.
func leaseBox(t *testing.T) (account string) {
	t.Helper()
	account = t.TempDir()
	for name, value := range map[string]string{
		state.EnvDir: account, envLease: "", "DOCKER_HOST": "unix:///nonexistent",
		"LOCALCI_CONFIG": writeConfig(t, "# empty\n"), "LOCALCI_CAPACITY_CPUS": "4", "LOCALCI_CAPACITY_MEMORY": "8GiB",
		"LOCALCI_TEST_AS_CLI": "1", "LOCALCI_TEST_ROOMY": "1",
	} {
		t.Setenv(name, value)
	}
	probe, every := hostProbe, leaseSayEvery
	t.Cleanup(func() { hostProbe, leaseSayEvery = probe, every })
	roomy()
	return account
}

// held is a command that says it runs and then runs until its input is closed.
const held = "echo up; exec cat >/dev/null"

// proc is `localci lease …` as a process of its own.
type proc struct {
	t         *testing.T
	cmd       *osexec.Cmd
	stdin     *os.File // closing it ends a command that reads it
	out, errs *stream
}

type stream struct {
	lines chan string
	seen  []string
}

func follow(r io.Reader) *stream {
	s := &stream{lines: make(chan string, 256)}
	go func() {
		for sc := bufio.NewScanner(r); sc.Scan(); {
			s.lines <- sc.Text()
		}
		close(s.lines)
	}()
	return s
}

func startLease(t *testing.T, args ...string) *proc {
	t.Helper()
	cmd := osexec.Command(os.Args[0], append([]string{"lease"}, args...)...)
	// Not StdinPipe: Wait closes that one, which would end a command that outlives lease.
	in, stdin, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdin = in
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	errs, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	in.Close()
	p := &proc{t: t, cmd: cmd, stdin: stdin, out: follow(out), errs: follow(errs)}
	t.Cleanup(func() {
		stdin.Close()
		if cmd.ProcessState == nil {
			cmd.Process.Signal(syscall.SIGTERM)
			stuck := time.AfterFunc(20*time.Second, func() { cmd.Process.Kill() })
			defer stuck.Stop()
			cmd.Wait()
		}
	})
	return p
}

// says returns the first line of s, read already or not, that starts with prefix.
func (p *proc) says(s *stream, prefix string) string {
	p.t.Helper()
	for i, l := range s.seen {
		if strings.HasPrefix(l, prefix) {
			s.seen = slices.Delete(s.seen, i, i+1)
			return l
		}
	}
	deadline := time.After(20 * time.Second)
	for {
		select {
		case l, ok := <-s.lines:
			if !ok {
				p.t.Fatalf("lease ended before saying %q; said %q and %q", prefix, p.out.seen, p.errs.seen)
			}
			if strings.HasPrefix(l, prefix) {
				return l
			}
			s.seen = append(s.seen, l)
		case <-deadline:
			p.t.Fatalf("no %q; said %q and %q", prefix, p.out.seen, p.errs.seen)
		}
	}
}

// silent fails if lease's command has written anything: it has not started.
func (p *proc) silent() {
	p.t.Helper()
	select {
	case l, ok := <-p.out.lines:
		if ok { // closed once lease has ended
			p.t.Fatalf("the command ran while it should wait: %q", l)
		}
	default:
	}
}

// ended waits for lease and returns how it ended.
func (p *proc) ended() syscall.WaitStatus {
	p.t.Helper()
	stuck := time.AfterFunc(20*time.Second, func() { p.cmd.Process.Kill() })
	defer stuck.Stop()
	p.cmd.Wait()
	return p.cmd.ProcessState.Sys().(syscall.WaitStatus)
}

// reservations are the names of what is held in the account.
func reservations(t *testing.T, account string) []string {
	t.Helper()
	found, err := filepath.Glob(filepath.Join(account, "r-*"))
	if err != nil {
		t.Fatal(err)
	}
	for i := range found {
		found[i] = filepath.Base(found[i])
	}
	return found
}

// hold takes a reservation in the account as another localci would.
func hold(t *testing.T, account, label string, memory uint64) *state.Held {
	t.Helper()
	tx, err := state.Open(account).Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.End()
	h, err := tx.Reserve(state.Reservation{Label: label, Cost: state.Cost{MilliCPUs: 1000, Memory: memory}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.Release)
	return h
}

// localci runs the CLI in this process.
func localci(args ...string) (stdout, stderr string, code int) {
	var out, errs bytes.Buffer
	code = run(args, &out, &errs)
	return out.String(), errs.String(), code
}

func TestLeaseIsListedInHelp(t *testing.T) {
	out, _, _ := localci("help")
	golden(t, "help.txt", out)
}

// Four leases of work that sits idle hold the memory: a fifth that does not fit waits, says who holds it, and runs
// once one of them ends.
func TestLeaseIncidentAFifthWaitsAndSaysWhoHolds(t *testing.T) {
	leaseBox(t)
	t.Setenv("LOCALCI_CAPACITY_CPUS", "8") // so that it is the memory that runs out
	var four []*proc
	for i := range 4 {
		p := startLease(t, "--mem", "2GiB", "--label", fmt.Sprintf("idle-%d", i), "--", "sh", "-c", held)
		p.says(p.out, "up")
		four = append(four, p)
	}
	fifth := startLease(t, "--mem", "2GiB", "--", "sh", "-c", held)
	fifth.says(fifth.errs, "localci lease: waiting: needs 2.0 GiB, localci holds 8.0 GiB of the 8.0 GiB it may use")
	for i, p := range four {
		fifth.says(fifth.errs, fmt.Sprintf("localci lease: held by idle-%d (pid %d): 1 CPU, 2 GiB of memory", i, p.cmd.Process.Pid))
	}
	fifth.silent()

	four[2].stdin.Close()
	fifth.says(fifth.out, "up")
}

// kill -9 of a lease gives back what it held. Its command is not killed: it goes on, with nothing reserved for it.
func TestLeaseKillFreesTheReservationAndLeavesTheCommand(t *testing.T) {
	leaseBox(t)
	holder := startLease(t, "--mem", "8GiB", "--", "sh", "-c", "echo $$; exec cat >/dev/null")
	child, err := strconv.Atoi(holder.says(holder.out, ""))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { syscall.Kill(child, syscall.SIGKILL) })
	next := startLease(t, "--mem", "8GiB", "--", "sh", "-c", held)
	next.says(next.errs, "localci lease: waiting:")

	holder.cmd.Process.Kill()
	holder.cmd.Wait()
	next.says(next.out, "up")
	if err := syscall.Kill(child, 0); err != nil {
		t.Errorf("the command of the killed lease is gone: %v", err)
	}
}

func TestLeaseExitIsTheCommandsOwn(t *testing.T) {
	account := leaseBox(t)
	if _, errs, code := localci("lease", "--", "sh", "-c", "exit 7"); code != 7 {
		t.Errorf("exit %d, want the command's 7: %s", code, errs)
	}
	if _, errs, code := localci("lease", "--", "acme-no-such-command"); code != 127 {
		t.Errorf("a command that is not there: exit %d, want 127: %s", code, errs)
	}
	if left := reservations(t, account); len(left) != 0 {
		t.Errorf("reservations left: %v", left)
	}
}

// What is piped into lease is the command's.
func TestLeaseExitPipedInputReachesTheCommand(t *testing.T) {
	leaseBox(t)
	p := startLease(t, "--", "sh", "-c", `read x; echo "got $x"`)
	fmt.Fprintln(p.stdin, "this")
	p.says(p.out, "got this")
}

func TestLeaseExitOnWrongUsageIsTwoAndRunsNothing(t *testing.T) {
	leaseBox(t)
	ran := filepath.Join(t.TempDir(), "ran")
	for name, args := range map[string][]string{
		"nothing":           {},
		"no command":        {"--"},
		"no --":             {"touch", ran},
		"flags but no --":   {"--cpus", "1", "touch", ran},
		"a size":            {"--mem", "lots", "--", "touch", ran},
		"a docker size":     {"--docker-mem", "-1GiB", "--", "touch", ran},
		"negative CPUs":     {"--cpus", "-1", "--", "touch", ran},
		"a negative wait":   {"--timeout", "-1s", "--", "touch", ran},
		"an unknown flag":   {"--memory", "1GiB", "--", "touch", ran},
		"a config to apply": {"--config", ran + ".yaml", "--", "touch", ran},
	} {
		if _, errs, code := localci(append([]string{"lease"}, args...)...); code != exitUsage {
			t.Errorf("%s: exit %d, want 2: %s", name, code, errs)
		}
	}
	if _, err := os.Stat(ran); err == nil {
		t.Error("a command ran")
	}
}

// Without a place to write its reservation lease runs nothing.
func TestLeaseExitWithNoAccountIsThree(t *testing.T) {
	account := leaseBox(t)
	ran := filepath.Join(t.TempDir(), "ran")
	file := filepath.Join(account, "a-file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(state.EnvDir, filepath.Join(file, "under-a-file"))
	_, errs, code := localci("lease", "--", "touch", ran)
	if code != exitInfra || !strings.Contains(errs, "cannot reserve") {
		t.Errorf("exit %d, want 3: %s", code, errs)
	}
	if _, err := os.Stat(ran); err == nil {
		t.Error("the command ran with no reservation")
	}
}

// The account can stop taking writes while a lease waits, and then the line lets it start: it still must not run.
func TestLeaseExitWhenTheAccountBreaksDuringTheWaitIsThree(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root writes to a read-only directory")
	}
	account := leaseBox(t)
	other := hold(t, account, "other", 8<<30)
	next := startLease(t, "--mem", "8GiB", "--", "sh", "-c", held)
	next.says(next.errs, "localci lease: waiting:")
	if err := os.Chmod(account, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(account, 0o700) })
	other.Release()
	next.says(next.errs, "localci lease: cannot reserve:")
	if st := next.ended(); st.ExitStatus() != exitInfra {
		t.Errorf("exit %d, want 3", st.ExitStatus())
	}
	next.silent()
}

func TestLeaseExitOnTimeoutIsFourAndSaysWhoHeld(t *testing.T) {
	account := leaseBox(t)
	// A label is written by another process: what it says must not reach the terminal as it is.
	hold(t, account, "acme\x1b[31m\u202e", 8<<30)
	ran := filepath.Join(t.TempDir(), "ran")
	_, errs, code := localci("lease", "--mem", "1GiB", "--timeout", "500ms", "--", "touch", ran)
	if code != exitTimeout {
		t.Fatalf("exit %d, want 4: %s", code, errs)
	}
	if !strings.Contains(errs, "held by acme[31m") || strings.ContainsAny(errs, "\x1b\u202e") {
		t.Errorf("who holds, printable: %q", errs)
	}
	if _, err := os.Stat(ran); err == nil {
		t.Error("the command ran")
	}
	if left := reservations(t, account); len(left) != 1 {
		t.Errorf("reservations: %v, want only the other's", left)
	}
}

func TestLeaseExitPassesSignalsThrough(t *testing.T) {
	leaseBox(t)
	t.Run("to the command", func(t *testing.T) {
		// "up" comes from a child of the trapping shell: the signal then finds both, whichever shell this is.
		p := startLease(t, "--", "sh", "-c", `trap 'exit 5' TERM; sh -c 'echo up; exec cat >/dev/null'; true`)
		p.says(p.out, "up")
		p.cmd.Process.Signal(syscall.SIGTERM)
		if st := p.ended(); st.ExitStatus() != 5 {
			t.Errorf("ended %v, want the exit 5 of the command's trap", st)
		}
	})
	t.Run("from the command", func(t *testing.T) {
		p := startLease(t, "--", "sh", "-c", "kill -TERM $$")
		if st := p.ended(); !st.Signaled() || st.Signal() != syscall.SIGTERM {
			t.Errorf("ended %v (exit %d), want lease killed by the same signal", st, st.ExitStatus())
		}
		u := startLease(t, "--", "sh", "-c", "kill -USR1 $$")
		if st := u.ended(); st.ExitStatus() != 128+int(syscall.SIGUSR1) {
			t.Errorf("ended %v (exit %d), want 128+USR1", st, st.ExitStatus())
		}
	})
}

// A lease interrupted while it waits leaves the line and ends by that signal.
func TestLeaseExitOnASignalWhileWaiting(t *testing.T) {
	account := leaseBox(t)
	hold(t, account, "other", 8<<30)
	p := startLease(t, "--mem", "1GiB", "--", "sh", "-c", held)
	p.says(p.errs, "localci lease: waiting:")
	p.cmd.Process.Signal(syscall.SIGINT)
	if st := p.ended(); !st.Signaled() || st.Signal() != syscall.SIGINT {
		t.Errorf("ended %v (exit %d), want killed by SIGINT", st, st.ExitStatus())
	}
	p.silent()
	if places, _ := filepath.Glob(filepath.Join(account, "t-*")); len(places) != 0 {
		t.Errorf("places left in line: %v", places)
	}
}

// A lease inside a lease takes nothing: waiting for what the outer one holds would never end.
func TestLeaseNestedTakesNothingNew(t *testing.T) {
	account := leaseBox(t)
	p := startLease(t, "--mem", "8GiB", "--", os.Args[0], "lease", "--mem", "8GiB", "--", "sh", "-c", "echo $LOCALCI_LEASE; exec cat >/dev/null")
	id := p.says(p.out, "")
	if got := reservations(t, account); len(got) != 1 || got[0] != id {
		t.Errorf("reservations %v, want the one the inner command is told of: %q", got, id)
	}
	p.stdin.Close()
	if st := p.ended(); st.ExitStatus() != 0 {
		t.Errorf("exit %d", st.ExitStatus())
	}
}

func TestLeaseNestedInADeadOneIsAnError(t *testing.T) {
	leaseBox(t)
	t.Setenv(envLease, "r-1-0123456789abcdef")
	ran := filepath.Join(t.TempDir(), "ran")
	data := t.TempDir()
	if err := worker.SaveConfig(data, worker.Config{URL: "https://127.0.0.1:1", Fingerprint: "f", Name: "n", Credential: "c"}); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"lease", "--", "touch", ran},
		{"serve", "--data-dir", t.TempDir()},
		{"worker", "run", "--data-dir", data},
	} {
		if _, errs, code := localci(args...); code != exitInfra || !strings.Contains(errs, "names no lease that is held") {
			t.Errorf("%s: exit %d, want 3: %s", args[0], code, errs)
		}
	}
	if _, err := os.Stat(ran); err == nil {
		t.Error("the command ran")
	}
}

// A serve started inside a lease that holds the whole machine still runs suites: it works within what the lease
// holds. Were it to wait in the account like any other, its first run would wait for its own lease for ever.
func TestLeaseNestedServeRunsWithinTheLease(t *testing.T) {
	leaseBox(t)
	home, err := os.MkdirTemp("", "lc") // short: the socket lives under it
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(home) })
	t.Setenv("XDG_DATA_HOME", home)
	t.Setenv("LOCALCI_SOCKET", "")
	src := filepath.Join(home, "app")
	for _, args := range [][]string{
		{"init", "-q", "-b", "main", src},
		{"-C", src, "remote", "add", "origin", "https://github.com/acme/app.git"},
		{"-C", src, "-c", "user.name=t", "-c", "user.email=t@localhost", "commit", "-q", "--allow-empty", "-m", "start"},
	} {
		if out, err := osexec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	cfg := writeConfig(t, fmt.Sprintf(`repos: [{name: acme/app, path: %q, checks: false}]
capacity: {gate: on}
notify: {on: []}
suites:
  app: {repos: [acme/app], test: {repo: acme/app, run: "true"}}
`, src))
	data := filepath.Join(home, "localci")

	p := startLease(t, "--cpus", "4", "--mem", "8GiB", "--", os.Args[0], "serve", "--data-dir", data, "--config", cfg,
		"--server-port", freePort(t), "--server-worker-port", freePort(t))
	waitUntil(t, "serve to answer", func() bool { return answers(data) })
	sock, err := server.FindSocket(data)
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(src)
	workers, errs, code := localci("workers", "--socket", sock)
	if code != exitOK || !strings.Contains(workers, "0/4 cpus busy · 0 B/8 GiB memory") {
		t.Errorf("serve's capacity is not what the lease holds: %s%s", workers, errs)
	}
	out, errs, code := localci("run", "--socket", sock, "--suite", "app")
	if code != exitOK {
		t.Fatalf("run: exit %d\n%s%s", code, out, errs)
	}
	id, _, _ := strings.Cut(strings.TrimPrefix(out, "#"), " ")
	out, errs, code = localci("wait", "--socket", sock, "--timeout", "30s", id)
	if code == exitTimeout {
		queue, _, _ := localci("queue", "--socket", sock)
		t.Errorf("the run never started: %s%s%s", out, errs, queue)
	}
	p.cmd.Process.Signal(syscall.SIGTERM)
	p.ended()
}
