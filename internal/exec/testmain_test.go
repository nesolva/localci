package exec

import (
	"os"
	"testing"

	"github.com/nesolva/localci/internal/machine/state"
)

// TestMain keeps the tests away from the real account of whoever runs them, and outside any lease or run that started
// them.
func TestMain(m *testing.M) {
	// TestHelperServer's process is killed by the test that starts it: a folder made here would stay behind.
	if os.Getenv("LOCALCI_HELPER") != "" {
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
