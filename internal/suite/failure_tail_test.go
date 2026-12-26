package suite

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nesolva/localci/internal/store"
)

// The reason of a failed step is its error, not the stack below it.
func TestFailureTailStartsAtTheErrorAndLeavesOutTheStack(t *testing.T) {
	log := filepath.Join(t.TempDir(), "list.log")
	lines := []string{"> npx playwright test --list", "Error: Cannot find module 'left-pad'", "Require stack:", "- /work/web/a.ts"}
	for range 12 {
		lines = append(lines, "    at Module.require (node:internal/modules/cjs/loader:1527:12)")
	}
	if err := os.WriteFile(log, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, want := failureTail(log), strings.Join(lines[1:4], "\n"); got != want {
		t.Errorf("got %q\nwant %q", got, want)
	}
	long := []string{"optional dependency fsevents not found, skipping"}
	for range 40 {
		long = append(long, "added a package")
	}
	os.WriteFile(log, []byte(strings.Join(append(long, "Error: Cannot connect to registry"), "\n")), 0o644)
	if got := failureTail(log); !strings.HasSuffix(got, "Error: Cannot connect to registry") || strings.Count(got, "\n") != 8 {
		t.Errorf("a harmless line hides the error: %q", got)
	}
	os.WriteFile(log, []byte("one\ntwo\n"), 0o644)
	if got := failureTail(log); got != "one\ntwo" {
		t.Errorf("with no error in it: %q", got)
	}
}

// A run records what it was narrowed to, and a conflict's rerun leaves a serial shard whose log can be read.
func TestRunRecordsItsFilterAndAReadableSerialLog(t *testing.T) {
	g := newRig(t, fakeSuite(""), []string{"flaky1", "ok1"}, 4)
	run := g.run(Request{Suite: "e2e", Heads: mainHead()})
	g.mustPass(run)
	shards, err := g.st.Shards(t.Context(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, sh := range shards {
		if sh.N == 0 {
			found = true
		}
		if _, err := os.Stat(sh.LogPath); err != nil {
			t.Errorf("shard %d: %v", sh.N, err)
		}
	}
	if !found {
		t.Error("the rerun left no serial shard")
	}
	tests, err := g.st.RunTests(t.Context(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, ts := range tests {
		if ts.Status == store.TestQueued || ts.Started == 0 {
			t.Errorf("test %s ended as %q, started %d", ts.ID, ts.Status, ts.Started)
		}
	}
}
