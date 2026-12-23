package update

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// target is how the installed binary is replaced.
type target struct {
	path    string // the real file
	restart string // what to run afterwards: path, or Homebrew's link to the current version
	brew    string // the brew that owns it, "" when none does
	formula string
	manual  string // the command to type when this process may not replace it
}

// targetOf works out who owns the executable exe.
func targetOf(exe string) (target, error) {
	real, err := filepath.EvalSymlinks(exe)
	if err != nil {
		return target{}, err
	}
	t := target{path: real, restart: real}
	// <prefix>/Cellar/<formula>/<version>/bin/localci: brew keeps the books, so brew does the upgrade.
	if prefix, keg, ok := strings.Cut(real, "/Cellar/"); ok {
		if parts := strings.SplitN(keg, "/", 3); len(parts) == 3 {
			t.brew, t.formula = filepath.Join(prefix, "bin", "brew"), parts[0]
			t.restart = filepath.Join(prefix, "opt", parts[0], parts[2])
			return t, nil
		}
	}
	const writable = 2 // W_OK
	dir := filepath.Dir(real)
	if syscall.Access(dir, writable) != nil {
		prefix := filepath.Dir(dir)
		t.manual = "curl -fsSL https://github.com/nesolva/localci/releases/latest/download/install.sh | sudo env PREFIX=" + quote(prefix) + " sh"
	}
	return t, nil
}

func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// install puts version in place of the binary and keeps the old one at previous. Until the last step, a rename, the
// installed binary is untouched.
func (t target) install(ctx context.Context, version, previous string) error {
	if t.manual != "" {
		return errors.New("this user may not replace " + t.path + "; run: " + t.manual)
	}
	if t.brew != "" {
		return t.brewUpgrade(ctx, version)
	}
	tmp, err := os.CreateTemp(filepath.Dir(t.path), ".localci-update-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // gone already once renamed
	err = download(ctx, version, tmp)
	if err == nil {
		err = tmp.Chmod(0o755)
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err := says(ctx, tmp.Name(), version); err != nil {
		return err
	}
	if previous != "" {
		if err := copyFile(t.path, previous); err != nil {
			return fmt.Errorf("keep the current version: %w", err)
		}
	}
	return os.Rename(tmp.Name(), t.path)
}

func (t target) brewUpgrade(ctx context.Context, version string) error {
	for _, args := range [][]string{{"update", "--quiet"}, {"upgrade", t.formula}} {
		out, err := exec.CommandContext(ctx, t.brew, args...).CombinedOutput()
		if err != nil {
			return fmt.Errorf("brew %s: %w: %s", strings.Join(args, " "), err, lastLine(string(out)))
		}
	}
	if says(ctx, t.restart, version) != nil {
		return fmt.Errorf("the Homebrew tap does not have %s yet; try again later", version)
	}
	return nil
}

// says runs a binary and checks that it starts here and is the version it should be.
func says(ctx context.Context, bin, version string) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "version").Output()
	if err != nil {
		return fmt.Errorf("the new version does not start on this machine: %w", err)
	}
	if got := strings.TrimSpace(string(out)); got != "localci "+version {
		return fmt.Errorf("the new version calls itself %q, want %q", got, "localci "+version)
	}
	return nil
}

func copyFile(from, to string) error {
	src, err := os.Open(from)
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := os.OpenFile(to, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	_, err = io.Copy(dst, src)
	if cerr := dst.Close(); err == nil {
		err = cerr
	}
	return err
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	return s[strings.LastIndexByte(s, '\n')+1:]
}
