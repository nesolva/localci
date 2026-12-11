package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/nesolva/localci/internal/server"
)

func waitingFixture(detail string) map[string]any {
	queued := queuedRun()
	queued.Waiting = &server.Waiting{Why: "load", Detail: detail}
	running := queuedRun()
	running.ID, running.State = "41", "running"
	running.Waiting = nil
	q := server.Queue{Runs: []server.Run{running, queued}, Waiting: 1,
		Gate: &server.Gate{State: "closed", Reason: detail}}
	return map[string]any{
		"GET /api/queue":         q,
		"GET /api/runs?limit=12": server.RunList{Runs: q.Runs, Total: 2},
		"GET /api/workers":       server.Workers{Workers: []server.Worker{{Name: "this machine", CPUs: 10, UsedCPUs: 4}}},
	}
}

func lineOf(out, id string) string {
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, "#"+id+" ") {
			return l
		}
	}
	return ""
}

// A queued run says what it waits for in the queue and in status; a running one says nothing of the kind.
func TestQueueAndStatusSayWhyARunWaits(t *testing.T) {
	url := fake(t, waitingFixture("load 40.0 is over 15.0"))
	for _, cmd := range []string{"queue", "status"} {
		out, _, code := cli(t, url, cmd)
		if code != 0 {
			t.Fatalf("%s: exit %d", cmd, code)
		}
		if l := lineOf(out, "42"); !strings.Contains(l, " · waiting: load 40.0 is over 15.0 · localci wait 42") {
			t.Errorf("%s: queued line = %q", cmd, l)
		}
		if l := lineOf(out, "41"); l == "" || strings.Contains(l, "waiting") {
			t.Errorf("%s: running line = %q", cmd, l)
		}
	}
}

// A run that has prepared and waits for its shards' grant is in state preparing and says why like a queued one.
func TestQueueSaysWhyAPreparingRunWaits(t *testing.T) {
	f := waitingFixture("load 40.0 is over 15.0")
	q := f["GET /api/queue"].(server.Queue)
	prep := q.Runs[1]
	prep.ID, prep.State = "43", "preparing"
	q.Runs = append(q.Runs, prep)
	f["GET /api/queue"] = q
	out, _, _ := cli(t, fake(t, f), "queue")
	if l := lineOf(out, "43"); !strings.Contains(l, "preparing") || !strings.Contains(l, " · waiting: load 40.0 is over 15.0 · ") {
		t.Errorf("preparing line = %q", l)
	}
}

// --json carries the same reason on the queued run only, and status carries the gate.
func TestQueueAndStatusJSONCarryTheReason(t *testing.T) {
	url := fake(t, waitingFixture("load 40.0 is over 15.0"))
	for _, cmd := range []string{"queue", "status"} {
		out, _, _ := cli(t, url, cmd, "--json")
		seen := map[string]bool{}
		for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
			var m map[string]any
			if err := json.Unmarshal([]byte(line), &m); err != nil {
				t.Fatal(err)
			}
			switch m["type"] {
			case "run":
				_, has := m["waiting"]
				if has != (m["id"] == "42") {
					t.Errorf("%s: run %v has waiting=%v", cmd, m["id"], has)
				}
				seen[m["id"].(string)] = true
			case "status":
				if g, _ := m["gate"].(map[string]any); g["state"] != "closed" {
					t.Errorf("status gate = %v", m["gate"])
				}
			}
		}
		if !seen["42"] || !seen["41"] {
			t.Errorf("%s: runs seen %v", cmd, seen)
		}
	}
}

// What the machine reported reaches the terminal only after it is cleaned: no escape sequence, no line break.
func TestWaitingLabelHasNoControlCharacters(t *testing.T) {
	url := fake(t, waitingFixture("probe: \x1b[31mred\x1b[0m\nsecond \x07line"))
	out, _, _ := cli(t, url, "queue")
	l := lineOf(out, "42")
	if !strings.Contains(l, "waiting: ") {
		t.Fatalf("line = %q", l)
	}
	for _, r := range out {
		if r < 0x20 && r != '\n' || r == 0x7f {
			t.Fatalf("control character %q in %q", r, out)
		}
	}
	if strings.Contains(l, "\x1b") || strings.Contains(out, "second") && !strings.Contains(l, "second") {
		t.Fatalf("line = %q", l)
	}
}
