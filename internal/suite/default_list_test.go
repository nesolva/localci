package suite

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nesolva/localci/internal/exec"
)

// runDefaultList runs DefaultList in a test repository whose PATH starts with a fake `npx` that records its
// arguments and a fake bin that records that it ran. withBin says whether node_modules/.bin has the bin.
func runDefaultList(t *testing.T, withBin bool) (npxArgs, binArgs string) {
	t.Helper()
	repo, tools := t.TempDir(), t.TempDir()
	npxLog, binLog := filepath.Join(tools, "npx.log"), filepath.Join(tools, "bin.log")
	script := func(path, log string) {
		body := "#!/bin/sh\necho \"$*\" > " + log + "\n"
		if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	script(filepath.Join(tools, "npx"), npxLog)
	if withBin {
		dir := filepath.Join(repo, "node_modules", ".bin")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		script(filepath.Join(dir, "localci-playwright"), binLog)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := exec.Run(ctx, exec.Spec{
		Cmd: DefaultList, Dir: repo, LogPath: filepath.Join(tools, "out.log"),
		Env: []string{"PATH=" + tools + string(os.PathListSeparator) + os.Getenv("PATH")},
	})
	if err != nil || res.ExitCode != 0 {
		out, _ := os.ReadFile(filepath.Join(tools, "out.log"))
		t.Fatalf("default list: err=%v exit=%d output=%s", err, res.ExitCode, out)
	}
	read := func(p string) string { b, _ := os.ReadFile(p); return strings.TrimSpace(string(b)) }
	return read(npxLog), read(binLog)
}

func TestDefaultListRunsTheBin(t *testing.T) {
	npx, bin := runDefaultList(t, true)
	if npx != "" {
		t.Errorf("npx was started (%q) although the repository has the bin", npx)
	}
	if bin != "list" {
		t.Errorf("bin args = %q, want %q", bin, "list")
	}
}

func TestDefaultListFallsBackToNpx(t *testing.T) {
	npx, bin := runDefaultList(t, false)
	if want := "--no-install --offline localci-playwright list"; npx != want {
		t.Errorf("npx args = %q, want %q", npx, want)
	}
	if bin != "" {
		t.Errorf("a bin that is not there ran: %q", bin)
	}
}
