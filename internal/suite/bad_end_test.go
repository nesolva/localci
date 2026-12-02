package suite

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nesolva/localci/internal/store"
)

// fakeRunWith is a suite of the fake framework whose test command goes through a shell line of its own.
func fakeRunWith(t *testing.T, line string) string {
	t.Helper()
	const run = `'"$FAKE_BIN" __fake run'`
	y := fakeSuite("")
	if !strings.Contains(y, run) {
		t.Fatal("fakeSuite's test command changed")
	}
	return strings.Replace(y, run, `'`+line+`'`, 1)
}

// What a test command does after its last test (a global teardown, a coverage threshold) can fail with every test
// passed: the run must not read as passed. A failing test explains a bad end by itself, and one that passes alone
// later still does not fail the run.
func TestABadEndNoFailedTestExplainsFailsTheRun(t *testing.T) {
	for _, c := range []struct {
		name, line string
		tests      []string
		serial     string // a test of the serial group
		state      string
		reason     string
	}{
		{"exit 1 and every test passed", `"$FAKE_BIN" __fake run; exit 1`, manyTests(), "", store.StateFailed, "no test failed, but the test command exited with code 1"},
		{"the report ends failed", `FAKE_END=failed "$FAKE_BIN" __fake run`, manyTests(), "", store.StateFailed, "no test failed, but the test command reported its end as failed"},
		{"the report ends with a word of its own", `FAKE_END="<b>all good</b>" "$FAKE_BIN" __fake run`, manyTests(), "", store.StateFailed, "did not report its end as passed"},
		{"exit 1 of the serial group only", `"$FAKE_BIN" __fake run; test "$LOCALCI_SHARD" != 0`, manyTests(), "pass1", store.StateFailed, "serial group: no test failed, but"},
		{"exit 1 and a test that passes alone", `"$FAKE_BIN" __fake run; exit 1`, []string{"flaky1"}, "", store.StatePassed, ""},
		{"exit 1 and a failed test", `"$FAKE_BIN" __fake run; exit 1`, []string{"broken1"}, "", store.StateFailed, "1 of 1 tests failed"},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := newRig(t, fakeRunWith(t, c.line), c.tests, 4)
			if c.serial != "" {
				if err := g.st.AddSerial(t.Context(), store.SerialEntry{Suite: "e2e", Test: c.serial}); err != nil {
					t.Fatal(err)
				}
			}
			run := g.run(Request{Suite: "e2e", Heads: mainHead()})
			if run.State != c.state || !strings.Contains(run.Reason, c.reason) {
				t.Fatalf("run ended %s %q, want %s %q", run.State, run.Reason, c.state, c.reason)
			}
		})
	}
}

// A worker lost after it reported every test but before the end of its report leaves the end unknown: its tests run
// again somewhere that can say how it ends, each still as its first attempt. An end it did report counts as it is.
func TestAWorkerLostBeforeItsEndIsKnownIsNotTakenAsPassed(t *testing.T) {
	for _, c := range []struct {
		name   string
		status string // of the last test the worker ran
		end    string // the end line of its report, if any
		again  bool
		state  string
	}{
		{"no end", "passed", "", true, store.StatePassed},
		{"it ended passed", "passed", "passed", false, store.StatePassed},
		{"it ended failed", "passed", "failed", false, store.StateFailed},
		{"no end, a test failed", "failed", "", false, store.StatePassed}, // it fails here, then passes alone
	} {
		t.Run(c.name, func(t *testing.T) {
			g := newRig(t, fakeSuite(""), manyTests(), 4)
			fr := &fakeRemote{t: t, slots: 1}
			var once sync.Once
			fr.script = func(call int, job RemoteJob, sink RemoteSink) (RemoteResult, error) {
				lost := false
				once.Do(func() { lost = true })
				if !lost {
					return fr.runFake(job, sink)
				}
				now := time.Now().UnixMilli()
				var b strings.Builder
				fmt.Fprintf(&b, `{"v":1,"t":"begin","ts":%d,"shard":1,"total":%d}`+"\n", now, len(job.Tests))
				for i, id := range job.Tests {
					status := "passed"
					if i == len(job.Tests)-1 {
						status = c.status
					}
					fmt.Fprintf(&b, `{"v":1,"t":"test.begin","ts":%d,"test":%q,"file":"f","title":"t","line":1,"retry":0}`+"\n", now, id)
					fmt.Fprintf(&b, `{"v":1,"t":"test.end","ts":%d,"test":%q,"status":%q,"ms":5,"retry":0}`+"\n", now, id, status)
				}
				if c.end != "" {
					fmt.Fprintf(&b, `{"v":1,"t":"end","ts":%d,"status":%q}`+"\n", now, c.end)
				}
				sink.Report([]byte(b.String()))
				return RemoteResult{}, ErrWorkerLost
			}
			g.r.d.Remote = fr
			run := g.run(Request{Suite: "e2e", Heads: mainHead()})
			if run.State != c.state {
				t.Fatalf("run ended %s %q, want %s", run.State, run.Reason, c.state)
			}
			jobs := fr.jobsSnapshot()
			if again := len(jobs) > 1; again != c.again || again && len(jobs[1].Tests) != len(jobs[0].Tests) {
				t.Fatalf("jobs given out: %+v, want the shard again: %v", jobs, c.again)
			}
			final := last(g.attempts(run.ID))
			if len(final) != len(manyTests()) {
				t.Fatalf("tests stored: %v", final)
			}
			for id, a := range final {
				if c.status == "passed" && (a.Status != "passed" || a.Retry != 0) {
					t.Errorf("%s: %s retry %d, want passed on the first attempt", id, a.Status, a.Retry)
				}
			}
		})
	}
}
