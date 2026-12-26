package event

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

// A reader can ask for one run, and for what happens around tests without what happens inside them.
func TestSSEFilters(t *testing.T) {
	st, bus, log := newLog(t)
	srv := httptest.NewServer(SSE(st, bus))
	defer srv.Close()
	for _, e := range []Event{{Run: "1", Kind: "test.begin"}, {Run: "1", Kind: "step.begin"}, {Run: "2", Kind: "test.end"},
		{Kind: "update.state"}, {Run: "1", Kind: "last"}} {
		if _, err := log.Append(t.Context(), e); err != nil {
			t.Fatal(err)
		}
	}
	for query, want := range map[string][]string{
		"":               {"test.begin", "step.begin", "test.end", "update.state", "last"},
		"?run=1":         {"test.begin", "step.begin", "update.state", "last"},
		"?brief=1":       {"test.begin", "test.end", "update.state", "last"},
		"?run=1&brief=1": {"test.begin", "update.state", "last"},
	} {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+query, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for sc := bufio.NewScanner(resp.Body); sc.Scan(); {
			if kind, ok := strings.CutPrefix(sc.Text(), "event: "); ok {
				if got = append(got, kind); kind == "last" {
					break
				}
			}
		}
		resp.Body.Close()
		cancel()
		if !slices.Equal(got, want) {
			t.Errorf("%q: %v, want %v", query, got, want)
		}
	}
}
