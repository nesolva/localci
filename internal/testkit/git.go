// Package testkit holds helpers the test files of several packages share. It imports only the standard
// library, so any package's tests can use it without an import cycle.
package testkit

import (
	"os/exec"
	"strings"
	"testing"
)

// Git runs git in dir with a fixed author and returns its trimmed output. A failure ends the test.
func Git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@localhost"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}
