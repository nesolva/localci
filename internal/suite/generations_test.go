package suite

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/nesolva/localci/internal/shard"
)

// nameDB is a database engine that keeps the names of its databases and refuses to clone onto one that exists, as
// createdb does.
type nameDB struct {
	mu   sync.Mutex
	live map[string]bool
}

func (d *nameDB) Template(context.Context, string, shard.Seed) (string, error) { return "tpl", nil }
func (d *nameDB) Snapshot(context.Context, string, string) error               { return nil }
func (d *nameDB) Clone(_ context.Context, _, name string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.live[name] {
		return fmt.Errorf("database %q already exists", name)
	}
	d.live[name] = true
	return nil
}
func (d *nameDB) Drop(_ context.Context, name string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.live, name)
	return nil
}

// A worker that is given a shard again while it still closes the generation it had before (the primary gave that one
// up, the worker was only slow to hear it) must not meet its own database.
func TestGenerationsDoNotMeet(t *testing.T) {
	db := &nameDB{live: map[string]bool{}}
	ledger := filepath.Join(t.TempDir(), "ledger")
	ex := &execution{r: &Runner{d: Deps{DataDir: t.TempDir()}}, suite: &Suite{Name: "e2e"}, id: "r1", ctx: context.Background(),
		envOf: map[string]*shardEnv{}, db: &dbSet{drv: shard.Track(db, ledger), tpl: "tpl",
			urlFor: func(name string) (string, error) { return "db://" + name, nil }}}
	ids := []shard.TestID{"a", "b"}

	first, err := openGeneration(ex, 1, ids, 1)
	if err != nil {
		t.Fatal(err)
	}
	second, err := openGeneration(ex, 1, ids, 2)
	if err != nil {
		t.Fatalf("the second generation of the shard: %v", err)
	}
	if first.dbName == second.dbName {
		t.Fatalf("both generations have database %s", first.dbName)
	}
	first.close()
	if !db.live[second.dbName] {
		t.Fatal("closing the first generation dropped the database of the second")
	}
	second.close()
	if len(db.live) != 0 {
		t.Fatalf("databases left: %v", db.live)
	}
	if left, _ := os.ReadDir(ledger); len(left) != 0 {
		t.Fatalf("the tracker still holds %d databases", len(left))
	}
}

func openGeneration(ex *execution, n int, ids []shard.TestID, gen int) (*shardEnv, error) {
	var mem memWatch
	return ex.openEnvIn(context.Background(), n, ids, &mem, gen)
}
