package server

import (
	"encoding/json"
	"testing"

	"github.com/nesolva/localci/internal/store"
)

// A run carries its lanes as the last lanes.changed event left them, only while it has not ended.
func TestQueueCarriesTheLastLanesOfARunThatHasNotEnded(t *testing.T) {
	r := newRig(t)
	putRuns(t, r, map[string]string{"7": store.StateRunning, "8": store.StateRunning, "9": store.StatePassed})
	for _, e := range []store.Event{
		{Run: "7", Kind: "run.planned", Data: json.RawMessage(`{"tests":40,"shards":6,"mode":"fast","max":16}`)}, // lanes that move say a maximum
		{Run: "7", Kind: "lanes.changed", Data: json.RawMessage(`{"lanes":6,"max":16,"why":""}`)},
		{Run: "7", Kind: "lanes.changed", Data: json.RawMessage(`{"lanes":2,"max":16,"why":"load 19.0 is over 18.0"}`)},
		{Run: "7", Kind: "test.end", Data: json.RawMessage(`{}`)},
		{Run: "9", Kind: "lanes.changed", Data: json.RawMessage(`{"lanes":2,"max":16,"why":""}`)},
	} {
		if _, err := r.st.AppendEvent(t.Context(), e); err != nil {
			t.Fatal(err)
		}
	}

	q := getQueue(t, r)
	want := Lanes{Lanes: 2, Max: 16, Why: "load 19.0 is over 18.0"}
	if l := runByID(q, "7").Lanes; l == nil || *l != want {
		t.Errorf("lanes of run 7 = %+v, want %+v", l, want)
	}
	if l := runByID(q, "8").Lanes; l != nil {
		t.Errorf("a run without the event has lanes %+v", l)
	}
	var ended RunDetail
	if err := json.NewDecoder(do(t, "GET", r.tcp.URL+"/api/runs/9", "", "").Body).Decode(&ended); err != nil {
		t.Fatal(err)
	}
	if ended.ID != "9" || ended.Lanes != nil {
		t.Errorf("an ended run = %q with lanes %+v, want none", ended.ID, ended.Lanes)
	}
}
