package shard

import (
	"os"
	"testing"

	"github.com/nesolva/localci/internal/machine/state"
)

// TestMain keeps the tests away from the real account of whoever runs them, and outside any lease or run that started
// them.
func TestMain(m *testing.M) {
	// The helper processes (see helperProcess) inherit what is set below, and one is killed by its test: a folder made
	// here would stay behind.
	if os.Getenv("LOCALCI_TEST_STATE") != "" || os.Getenv("LOCALCI_TEST_PG") != "" {
		os.Exit(m.Run())
	}
	dir, err := os.MkdirTemp("", "machine")
	if err != nil {
		panic(err)
	}
	os.Setenv(state.EnvDir, dir)
	os.Unsetenv("LOCALCI_LEASE")
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}
