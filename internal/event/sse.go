package event

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/nesolva/localci/internal/store"
)

const heartbeat = 15 * time.Second

// SSE serves the event log as server-sent events. The cursor is the Last-Event-ID header when the client
// reconnects, else ?since=<seq>, else 0 (everything). Each message is `id: <seq>`, `event: <kind>` and the event as
// JSON in `data:`. ?run=<id> leaves out the events of other runs, and ?brief=1 those inside a test (steps, flows,
// artifacts), which are most of them: a reader that only needs to know that something moved asks for that.
func SSE(st *store.Store, bus *Bus) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		since, err := cursor(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		rc := http.NewResponseController(w)
		h := w.Header()
		h.Set("Content-Type", "text/event-stream")
		h.Set("Cache-Control", "no-cache")
		h.Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "retry: 2000\n\n")
		if rc.Flush() != nil {
			return
		}

		ctx := r.Context()
		run, brief := r.URL.Query().Get("run"), r.URL.Query().Get("brief") == "1"
		evs := Subscribe(ctx, st, bus, since)
		unsent := false
		tick := time.NewTicker(heartbeat)
		defer tick.Stop()
		for {
			select {
			case e, ok := <-evs:
				if !ok {
					return
				}
				if (run == "" || e.Run == "" || e.Run == run) && !(brief && insideTest(e.Kind)) {
					if frame, ok := frameOf(e); ok {
						if _, err := w.Write(frame); err != nil {
							return
						}
						unsent = true
					}
				}
				// Flush only when the burst is over, so a replay of thousands is not one syscall each.
				if unsent && len(evs) == 0 {
					if rc.Flush() != nil {
						return
					}
					unsent = false
				}
			case <-tick.C:
				if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil || rc.Flush() != nil {
					return
				}
			case <-ctx.Done():
				return
			}
		}
	})
}

// insideTest says an event is a detail of a test that is running.
func insideTest(kind string) bool {
	switch kind {
	case "step.begin", "step.end", "flow.begin", "flow.end", "artifact", "coverage", "writes":
		return true
	}
	return false
}

// frameOf is the SSE message of one event. The kind sits on its own line, so line breaks are stripped from it
// (the store already refuses them; rows written by older versions may still hold some).
func frameOf(e Event) ([]byte, bool) {
	data, err := json.Marshal(e)
	if err != nil {
		return nil, false
	}
	kind := strings.NewReplacer("\r", "", "\n", "").Replace(e.Kind)
	return []byte(fmt.Sprintf("id: %d\nevent: %s\ndata: %s\n\n", e.Seq, kind, data)), true
}

func cursor(r *http.Request) (int64, error) {
	v := r.Header.Get("Last-Event-ID")
	if v == "" {
		v = r.URL.Query().Get("since")
	}
	if v == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("since must be a non-negative event number, got %q", v)
	}
	return n, nil
}
