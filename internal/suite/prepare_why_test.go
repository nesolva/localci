package suite

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/nesolva/localci/internal/exec"
)

// prepareEvents is the data of every `prepare` event of a run, in order.
func (g *rig) prepareEvents(id string) []map[string]any {
	g.t.Helper()
	evs, err := g.st.RunEvents(context.Background(), id)
	if err != nil {
		g.t.Fatal(err)
	}
	var out []map[string]any
	for _, e := range evs {
		if e.Kind != "prepare" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal(e.Data, &m); err != nil {
			g.t.Fatal(err)
		}
		out = append(out, m)
	}
	return out
}

// A prepare step that runs says why; one that is skipped says nothing more than it always did.
func TestPrepareSaysWhy(t *testing.T) {
	const build = `run: 'mkdir -p out; echo built > out/x'`
	step := func(keys string) string {
		return "    prepare:\n      - repo: acme/web\n        " + build + "\n" + keys
	}
	runOnce := func(g *rig) []map[string]any {
		run := g.run(Request{Suite: "e2e", Heads: mainHead()})
		g.mustPass(run)
		evs := g.prepareEvents(run.ID)
		if len(evs) != 1 {
			t.Fatalf("prepare events = %v, want one", evs)
		}
		return evs
	}
	check := func(t *testing.T, ev map[string]any, skipped bool, reason string) {
		t.Helper()
		got, _ := ev["reason"].(string)
		if ev["skipped"] != skipped || got != reason {
			t.Errorf("prepare event = %v, want skipped=%v reason=%q", ev, skipped, reason)
		}
	}

	t.Run("no cache_key", func(t *testing.T) {
		g := newRig(t, fakeSuite(step("        keep: [out]\n")), []string{"pass1"}, 4)
		check(t, runOnce(g)[0], false, "no cache_key")
	})
	t.Run("no keep", func(t *testing.T) {
		g := newRig(t, fakeSuite(step("        cache_key: [lock.txt]\n")), []string{"pass1"}, 4)
		check(t, runOnce(g)[0], false, "no keep")
		check(t, runOnce(g)[0], false, "no keep") // every run, which is the point
	})
	t.Run("key changed", func(t *testing.T) {
		g := newRig(t, fakeSuite(step("        cache_key: [lock.txt]\n        keep: [out]\n")), []string{"pass1"}, 4)
		check(t, runOnce(g)[0], false, "key changed") // nothing was built before
		check(t, runOnce(g)[0], true, "")
		g.commit(map[string]string{"lock.txt": "2\n"})
		check(t, runOnce(g)[0], false, "key changed")
	})
	t.Run("kept output missing", func(t *testing.T) {
		g := newRig(t, fakeSuite(step("        cache_key: [lock.txt]\n        keep: [out]\n")), []string{"pass1"}, 4)
		runOnce(g)
		ws := exec.OpenWorkspace(filepath.Join(g.data, "workspaces"), "e2e", "acme/web")
		if err := os.RemoveAll(filepath.Join(ws.Dir, "out")); err != nil {
			t.Fatal(err)
		}
		check(t, runOnce(g)[0], false, "kept output missing")
	})
}
