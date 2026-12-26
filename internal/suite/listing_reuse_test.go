package suite

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nesolva/localci/internal/shard"
)

// shardListing builds the invocation of a shard of a run whose log directory holds list.log only when withList.
func shardListing(t *testing.T, withList bool) (env []string, list string) {
	t.Helper()
	logDir := t.TempDir()
	list = filepath.Join(logDir, "list.log")
	if withList {
		if err := os.WriteFile(list, []byte("{\"test\":\"a\"}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ex := &execution{r: &Runner{}, id: "r1", logDir: logDir, dirs: map[string]string{"web": t.TempDir()},
		suite: &Suite{Test: Test{Repo: "web", Run: "true"}}}
	e := &shardEnv{ex: ex, n: 1, ports: map[string]int{}}
	is, err := e.buildInvoke([]shard.TestID{"a"}, "")
	if err != nil {
		t.Fatal(err)
	}
	return is.spec.Env, list
}

func TestShardsGetTheListing(t *testing.T) {
	t.Run("set when the run left list.log", func(t *testing.T) {
		env, list := shardListing(t, true)
		if !hasEnv(env, "LOCALCI_LISTING_FILE="+list) {
			t.Fatalf("env %v lacks LOCALCI_LISTING_FILE=%s", env, list)
		}
	})
	t.Run("not set without list.log", func(t *testing.T) {
		env, _ := shardListing(t, false)
		for _, kv := range env {
			if strings.HasPrefix(kv, "LOCALCI_LISTING_FILE=") {
				t.Fatalf("worker env has %s", kv)
			}
		}
	})
}

func hasEnv(env []string, want string) bool {
	for _, kv := range env {
		if kv == want {
			return true
		}
	}
	return false
}

// A worker's shard gets what the primary's list command printed for its own tests, word for word, under the same name.
func TestAWorkerGetsTheListingOfItsTests(t *testing.T) {
	dir := t.TempDir()
	log := "listing {acme}\n" +
		`{"test":"a","file":"a.spec.ts","titles":["pays"],"tags":[]}` + "\n{broken\n" +
		`{"test":"b","file":"b.spec.ts","titles":["refunds"]}` + "\n" +
		`{"test":"a","file":"other.spec.ts"}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, listLog), []byte(log), 0o644); err != nil {
		t.Fatal(err)
	}
	sent := (&execution{logDir: dir}).listingOf([]shard.TestID{"a", "gone"})
	want := `{"test":"a","file":"a.spec.ts","titles":["pays"],"tags":[]}`
	if len(sent) != 1 || sent[0] != want {
		t.Fatalf("the job carries %q, want only %q", sent, want)
	}

	for _, listing := range [][]string{sent, nil} {
		seen := filepath.Join(t.TempDir(), "seen")
		runWorkerShard(t, t.Context(), RemoteJob{Tests: []string{"a"}, Listing: listing}, map[string]any{"repos": []any{"acme/web"},
			"test": map[string]any{"repo": "acme/web", "list": "true", "run": "cat \"${LOCALCI_LISTING_FILE:-/dev/null}\" > '" + seen + "'"}})
		got, err := os.ReadFile(seen)
		if err != nil {
			t.Fatal(err)
		}
		if strings.TrimSpace(string(got)) != strings.Join(listing, "\n") {
			t.Errorf("the worker's shard read %q, want %q", got, listing)
		}
	}
}
