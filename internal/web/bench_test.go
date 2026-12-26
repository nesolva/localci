package web

import (
	"fmt"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/nesolva/localci/internal/store"
)

// A run of 500 tests on 8 shards renders server-side in under 200 ms.
func BenchmarkTimeline(b *testing.B) {
	f := newFixture(b)
	seedWide(b, f, "wide", 500, 8)
	h := Handler(f.st, f.bus)
	b.ResetTimer()
	var worst time.Duration
	for i := 0; i < b.N; i++ {
		start := time.Now()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", "/runs/wide", nil))
		if rec.Code != 200 {
			b.Fatalf("status %d", rec.Code)
		}
		worst = max(worst, time.Since(start))
	}
	b.ReportMetric(float64(worst.Milliseconds()), "worst-ms")
	if worst > 200*time.Millisecond {
		b.Fatalf("slowest render %v, want under 200ms", worst)
	}
}

// seedHistory fills the store to its retention: finished runs with a few tests each, and one run of 300 tests going.
func seedHistory(b *testing.B, f *fixture, runs int) {
	b.Helper()
	now := time.Now().UnixMilli()
	heads := []byte(`[{"repo":"acme/web","branch":"main","sha":"a1b2c3d4e5f6","dir":"/work/web"}]`)
	for i := range runs {
		id := fmt.Sprintf("h%04d", i)
		state := store.StatePassed
		if i%5 == 0 {
			state = store.StateFailed
		}
		at := now - int64(runs-i)*60_000
		must(b, f.st.PutRun(ctx, store.Run{ID: id, Suite: "web", Kind: store.KindSuite, State: state, Heads: heads,
			Created: at, Started: at + 500, Finished: at + 30_000}))
		for k := range 4 {
			status := "passed"
			if state == store.StateFailed && k == 0 {
				status = "failed"
			}
			must(b, f.st.PutTest(ctx, store.Test{Run: id, Shard: 1, ID: fmt.Sprintf("t%04d", k), Title: "case", Status: status, MS: 900}))
		}
	}
	must(b, f.st.PutRun(ctx, store.Run{ID: "live", Suite: "web", Kind: store.KindSuite, State: store.StateRunning, Heads: heads,
		Created: now - 60_000, Started: now - 59_000}))
	for i := range 300 {
		status := "passed"
		if i > 200 {
			status = "running"
		}
		tid := fmt.Sprintf("t%04d", i)
		must(b, f.st.PutTest(ctx, store.Test{Run: "live", Shard: i%8 + 1, ID: tid, Title: "case", Status: status, MS: 900}))
		must(b, f.st.RecordDuration(ctx, tid, 900))
	}
}

// The overview costs the same however long the history is: it reads what is active and the rows it shows.
func BenchmarkOverview(b *testing.B) {
	f := newFixture(b)
	seedHistory(b, f, 990)
	h := Handler(f.st, f.bus)
	b.ResetTimer()
	for b.Loop() {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
		if rec.Code != 200 {
			b.Fatalf("status %d", rec.Code)
		}
	}
}
