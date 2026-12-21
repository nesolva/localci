package suite

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/nesolva/localci/internal/sched"
)

// plannedOf is the run.planned event of a run.
func plannedOf(t *testing.T, g *rig, run string) map[string]any {
	t.Helper()
	events, err := g.st.EventsAfter(context.Background(), 0, 10_000)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range events {
		if e.Run == run && e.Kind == "run.planned" {
			var d map[string]any
			if err := json.Unmarshal(e.Data, &d); err != nil {
				t.Fatal(err)
			}
			return d
		}
	}
	t.Fatalf("run %s has no run.planned", run)
	return nil
}

// The lowest of the configuration's limit, the suite's and the run's wins, a fixed count gives way to it and says so.
func TestLimitsTheLowestWins(t *testing.T) {
	for _, c := range []struct {
		name       string
		shards     string // the suite's `shards:` line
		capacity   int
		suiteMax   int
		flag       int
		wantShards float64
		wantBy     string
	}{
		{"flag lowest", "shards: 16", 8, 6, 4, 4, "max_shards"},
		{"no flag", "shards: 16", 8, 6, 0, 6, "max_shards"},
		{"configuration lowest", "shards: 16", 3, 6, 4, 3, "max_shards"},
		{"fixed count below the limit", "shards: 2", 8, 6, 0, 2, ""},
		{"automatic count", "shards: auto", 0, 0, 2, 2, "max_shards"},
	} {
		t.Run(c.name, func(t *testing.T) {
			extra := ""
			if c.suiteMax > 0 {
				extra = "    max_shards: " + strconv.Itoa(c.suiteMax) + "\n"
			}
			yaml := strings.Replace(fakeSuite(extra), "shards: 2", c.shards, 1)
			g := newRig(t, yaml, numbered("pass", 16), 16)
			g.r.d.MaxShards = c.capacity
			run := g.run(Request{Suite: "e2e", Heads: mainHead(), MaxShards: c.flag})
			g.mustPass(run)
			p := plannedOf(t, g, run.ID)
			if p["shards"] != c.wantShards {
				t.Errorf("run.planned shards = %v, want %v", p["shards"], c.wantShards)
			}
			if by, _ := p["limited_by"].(string); by != c.wantBy {
				t.Errorf("run.planned limited_by = %q, want %q", by, c.wantBy)
			}
		})
	}
}

// A slow run's stack processes are nicer than a fast run's, which are as nice as the server.
func TestModeSlowRunsItsProcessesNicely(t *testing.T) {
	niceOf := func(mode string) int {
		yaml := strings.Replace(fakeSuite(""), `echo $$ >> "$FAKE_DIR/stack.pids";`, `ps -o ni= -p $$ >> "$FAKE_DIR/nice.txt"; echo $$ >> "$FAKE_DIR/stack.pids";`, 1)
		g := newRig(t, yaml, numbered("pass", 2), 4)
		g.mustPass(g.run(Request{Suite: "e2e", Heads: mainHead(), Mode: mode}))
		lines := readLines(filepath.Join(g.shared, "nice.txt"))
		if len(lines) == 0 {
			t.Skip("ps does not say the niceness here")
		}
		n, err := strconv.Atoi(strings.TrimSpace(lines[0]))
		if err != nil {
			t.Skipf("ps said %q", lines[0])
		}
		return n
	}
	fast, slow := niceOf("fast"), niceOf("slow")
	if slow != min(fast+10, 19) {
		t.Errorf("a slow run's stack has niceness %d, a fast run's %d: want the slow one 10 more", slow, fast)
	}
}

// slow starts with one lane and never has more than a quarter of the CPUs, however open the gate.
func TestLanesModeSlowNeverPassesAQuarterOfTheCPUs(t *testing.T) {
	g := newLaneRun(t, 40, 12, sched.ModeOn, "    mode: slow\n")
	id := mustSubmit(t, g.rig, Request{Suite: "e2e", Heads: mainHead()})
	g.lanes(1)
	for want := 2; want <= 3; want++ {
		g.window()
		g.lanes(want)
	}
	for range 4 { // the gate stays open and the machine is calm: still no fourth lane
		g.window()
	}
	if shards, _ := g.invocations(); len(shards) != 3 {
		t.Errorf("%d lanes are running, want 3 (a quarter of 12 CPUs)", len(shards))
	}
	g.release()
	run := g.wait(id)
	g.mustPass(run)
	p := plannedOf(t, g.rig, run.ID)
	if p["mode"] != "slow" || p["max"] != float64(3) {
		t.Errorf("run.planned said mode %v, max %v, want slow and 3", p["mode"], p["max"])
	}
}

// With a limit set a fast run raises its lanes only up to it.
func TestLanesTheLimitStopsTheRaise(t *testing.T) {
	g := newLaneRun(t, 40, 12, sched.ModeOn, "    max_shards: 2\n")
	release := g.onlyOneLaneFits()
	id := mustSubmit(t, g.rig, Request{Suite: "e2e", Heads: mainHead()})
	g.lanes(1)
	release()
	g.window()
	g.lanes(2)
	for range 4 {
		g.window()
	}
	if shards, _ := g.invocations(); len(shards) != 2 {
		t.Errorf("%d lanes are running, want 2", len(shards))
	}
	g.release()
	run := g.wait(id)
	g.mustPass(run)
	if p := plannedOf(t, g.rig, run.ID); p["max"] != float64(2) || p["mode"] != "fast" {
		t.Errorf("run.planned said mode %v, max %v, want fast and 2", p["mode"], p["max"])
	}
}

// P8: a lane that is opening never fails the run, also when a service of its stack that was ready ends before the
// next one is up, while another lane is open.
func TestLanesAServiceThatDiesWhileTheLaneOpensDoesNotFailTheRun(t *testing.T) {
	// The second stack to start waits for a file before its second service is up; the first one does not wait.
	late := `      - name: late
        repo: acme/web
        run: 'if [ "$(wc -l < "$FAKE_DIR/stack.pids")" -ge 2 ]; then while [ ! -e "$FAKE_DIR/late.go" ]; do sleep 0.05; done; fi; echo up; exec sleep 300'
        ready: {log: "^up$"}
`
	yaml := strings.Replace(fakeSuite(""), "    shards: 2\n", "", 1)
	yaml = strings.Replace(yaml, "    test:\n", late+"    test:\n", 1)
	g := newLaneRunOf(t, yaml, 20, 4, sched.ModeOn)
	release := g.onlyOneLaneFits()
	id := mustSubmit(t, g.rig, Request{Suite: "e2e", Heads: mainHead()})
	g.lanes(1)
	release()
	g.window() // lane 2 opens: its first service is up, its second waits for late.go
	var pids []int
	waitFor(t, "the second lane's first service", func() bool { pids = pidsIn(filepath.Join(g.shared, "stack.pids")); return len(pids) == 2 })
	if err := syscall.Kill(pids[1], syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the lane to notice", func() bool {
		return strings.Contains(strings.Join(readLines(filepath.Join(g.data, "logs", id, "shard-2.log")), "\n"), "exited before the lane opened")
	})
	if err := os.WriteFile(filepath.Join(g.shared, "late.go"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	g.release()
	run := g.wait(id)
	g.mustPass(run)
	if run.Infra != "" {
		t.Errorf("the run is an infrastructure failure: %q", run.Infra)
	}
}

// A mode other than fast or slow, and a negative limit, are refused where they are written: in the suite and in a run's
// request.
func TestLimitsRefuseWhatIsNotAModeOrALimit(t *testing.T) {
	for key, want := range map[string]string{"mode: quick": "fast or slow", "max_shards: -1": "at least 0", "max_shards: many": "use a number", "mode: slow": ""} {
		_, err := ParseYAML([]byte(fakeSuite("    " + key + "\n")))
		if (want == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", key, err, want)
		}
	}
	g := newRig(t, fakeSuite(""), numbered("pass", 2), 2)
	for _, req := range []Request{{Mode: "quick"}, {MaxShards: -1}} {
		req.Suite, req.Heads = "e2e", mainHead()
		if id, err := g.r.Submit(req); err == nil {
			t.Errorf("%+v was submitted as run %s", req, id)
		}
	}
}
