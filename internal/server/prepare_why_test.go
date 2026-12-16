package server

import (
	"encoding/json"
	"testing"

	"github.com/nesolva/localci/internal/store"
)

// A run's detail carries what each prepare step did and, for one that ran, why; a run from before the reason existed
// still reads.
func TestRunDetailSaysWhyAPrepareStepRan(t *testing.T) {
	srv, st := newServer(t)
	ctx := t.Context()
	if err := st.PutRun(ctx, store.Run{ID: "9", Suite: "e2e", Kind: store.KindSuite, State: store.StatePassed}); err != nil {
		t.Fatal(err)
	}
	for _, data := range []map[string]any{
		{"repo": "acme/app", "run": "make build", "skipped": false, "reason": "no keep"},
		{"repo": "acme/app", "run": "make deps", "skipped": true},
		{"repo": "acme/app", "run": "make old", "skipped": false}, // an event from before `reason`
	} {
		raw, _ := json.Marshal(data)
		if _, err := st.AppendEvent(ctx, store.Event{Run: "9", Kind: "prepare", Data: raw}); err != nil {
			t.Fatal(err)
		}
	}

	var d RunDetail
	getJSON(t, srv.URL+"/api/runs/9", &d)
	want := []PrepareInfo{
		{Repo: "acme/app", Run: "make build", Reason: "no keep"},
		{Repo: "acme/app", Run: "make deps", Skipped: true},
		{Repo: "acme/app", Run: "make old"},
	}
	if len(d.Prepare) != len(want) {
		t.Fatalf("prepare = %+v, want %+v", d.Prepare, want)
	}
	for i := range want {
		if d.Prepare[i] != want[i] {
			t.Errorf("prepare[%d] = %+v, want %+v", i, d.Prepare[i], want[i])
		}
	}
}
