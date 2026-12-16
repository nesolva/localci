package service

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// spec has the awkward characters real machines have: spaces in paths and a PATH with several entries.
var spec = Spec{
	Binary: "/opt/my tools/localci",
	Args:   []string{"serve", "--config", "/home/a b/config.yaml"},
	Path:   "/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin",
}

type call struct{ name, args string }

func recorder(calls *[]call) func(string, ...string) ([]byte, error) {
	return func(name string, args ...string) ([]byte, error) {
		*calls = append(*calls, call{name, strings.Join(args, " ")})
		return nil, nil
	}
}

func TestInstalledPlistIsValid(t *testing.T) {
	var calls []call
	m := Manager{GOOS: "darwin", Home: t.TempDir(), Dir: t.TempDir(), UID: 501, Run: recorder(&calls)}
	s := spec
	s.LogDir = t.TempDir()
	r, err := m.Install(s, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(calls) != 0 || r.Started {
		t.Errorf("start=false must not touch launchd: %v", calls)
	}
	if r.File != filepath.Join(m.Dir, Label+".plist") || r.Log != filepath.Join(s.LogDir, "serve.log") {
		t.Errorf("file %q log %q", r.File, r.Log)
	}
	plutil, err := exec.LookPath("plutil")
	if err != nil {
		t.Skip("plutil not available")
	}
	if out, err := exec.Command(plutil, "-lint", r.File).CombinedOutput(); err != nil {
		t.Fatalf("plutil -lint: %v: %s", err, out)
	}
	body, _ := os.ReadFile(r.File)
	for _, want := range []string{"/opt/my tools/localci", "/home/a b/config.yaml", s.Path} {
		if !strings.Contains(string(body), want) {
			t.Errorf("plist lacks %q", want)
		}
	}
}

func TestPlistEscapesXMLInArguments(t *testing.T) {
	s := spec
	s.Args = []string{"serve", "--token", "a&b<c>"}
	p := filepath.Join(t.TempDir(), "x.plist")
	if err := os.WriteFile(p, []byte(Plist(s)), 0o644); err != nil {
		t.Fatal(err)
	}
	if plutil, err := exec.LookPath("plutil"); err == nil {
		if out, err := exec.Command(plutil, "-lint", p).CombinedOutput(); err != nil {
			t.Fatalf("plutil -lint: %v: %s", err, out)
		}
	}
	if strings.Contains(Plist(s), "a&b<c>") {
		t.Error("raw & and < in a plist make it invalid")
	}
}

func TestInstalledUnitIsValid(t *testing.T) {
	var calls []call
	m := Manager{GOOS: "linux", Home: t.TempDir(), Dir: t.TempDir(), Run: recorder(&calls)}
	r, err := m.Install(spec, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(calls) != 0 {
		t.Errorf("start=false must not touch systemd: %v", calls)
	}
	body, _ := os.ReadFile(r.File)
	if !strings.Contains(string(body), `ExecStart="/opt/my tools/localci" serve --config "/home/a b/config.yaml"`) {
		t.Errorf("ExecStart must quote words with spaces:\n%s", body)
	}
	if !strings.Contains(string(body), "Environment=PATH=") && !strings.Contains(string(body), `Environment="PATH=`) {
		t.Errorf("the unit must carry the PATH:\n%s", body)
	}
	analyze, err := exec.LookPath("systemd-analyze")
	if err != nil {
		t.Skip("systemd-analyze not available")
	}
	// A unit whose binary does not exist makes verify complain about that alone; syntax errors say more.
	out, _ := exec.Command(analyze, "verify", "--user", r.File).CombinedOutput()
	for _, line := range strings.Split(string(out), "\n") {
		if strings.Contains(line, r.File) && !strings.Contains(line, "Executable") && !strings.Contains(line, "not executable") {
			t.Errorf("systemd-analyze verify: %s", line)
		}
	}
}

// exitErr is a command's exit status, the way *exec.ExitError reports it.
type exitErr int

func (e exitErr) Error() string { return fmt.Sprintf("exit status %d", int(e)) }
func (e exitErr) ExitCode() int { return int(e) }

// fakeLaunchd behaves like launchd for one label: bootout returns at once, but the label stays loaded while the old
// serve exits (lingers more calls); bootstrap of a label that is still loaded fails with exit status 5, as does
// bootstrap while flaky > 0.
type fakeLaunchd struct {
	loaded, unloading bool
	lingers, flaky    int
	calls             []string
}

func (f *fakeLaunchd) run(name string, args ...string) ([]byte, error) {
	f.calls = append(f.calls, name+" "+strings.Join(args, " "))
	if f.unloading { // each call is time passing
		if f.lingers == 0 {
			f.loaded, f.unloading = false, false
		} else if f.lingers > 0 {
			f.lingers--
		}
	}
	switch args[0] {
	case "bootout":
		if !f.loaded {
			return []byte("Boot-out failed: 3: No such process"), exitErr(3)
		}
		f.unloading = true
	case "print":
		if !f.loaded {
			return []byte("Could not find service"), exitErr(113)
		}
		return []byte("state = running"), nil
	case "bootstrap":
		if f.loaded || f.flaky > 0 {
			f.flaky--
			return []byte("Bootstrap failed: 5: Input/output error"), exitErr(5)
		}
		f.loaded = true
	}
	return nil, nil
}

func (f *fakeLaunchd) manager(t *testing.T, slept *time.Duration) Manager {
	return Manager{GOOS: "darwin", Home: t.TempDir(), Dir: t.TempDir(), UID: 501, Run: f.run,
		Sleep: func(d time.Duration) { *slept += d }}
}

// install runs Install with start=true on a Mac backed by f and returns how long it slept.
func (f *fakeLaunchd) install(t *testing.T) (r Result, slept time.Duration, err error) {
	s := spec
	s.LogDir = t.TempDir()
	r, err = f.manager(t, &slept).Install(s, true)
	return
}

func TestStartLoadsThenKickstartsOnMac(t *testing.T) {
	f := &fakeLaunchd{}
	r, slept, err := f.install(t)
	if err != nil || !r.Started || !f.loaded {
		t.Fatalf("Install: %+v %v\n%s", r, err, strings.Join(f.calls, "\n"))
	}
	if last := f.calls[len(f.calls)-1]; last != "launchctl kickstart -k gui/501/"+Label {
		t.Errorf("the service must be kickstarted last, got %q", last)
	}
	if slept != 0 {
		t.Errorf("nothing was loaded, nothing to wait for: slept %v", slept)
	}
}

// Reinstalling over a running service: bootout is asynchronous, so a bootstrap sent at once fails with
// "Bootstrap failed: 5" and leaves the service installed but not loaded.
func TestReinstallWaitsForTheOldServiceToUnload(t *testing.T) {
	for _, tc := range []struct {
		name           string
		lingers, flaky int
	}{
		{"old serve takes a while to exit", 3, 0},
		{"bootstrap fails once after the label is gone", 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeLaunchd{loaded: true, lingers: tc.lingers, flaky: tc.flaky}
			r, slept, err := f.install(t)
			if err != nil || !r.Started || !f.loaded {
				t.Fatalf("Install: %+v %v\n%s", r, err, strings.Join(f.calls, "\n"))
			}
			if slept == 0 {
				t.Error("launchd needs time: the install must wait before bootstrap again")
			}
		})
	}
}

func TestReinstallGivesUpWhenTheOldServiceNeverUnloads(t *testing.T) {
	f := &fakeLaunchd{loaded: true, lingers: -1}
	_, slept, err := f.install(t)
	if err == nil || !strings.Contains(err.Error(), "still loaded") {
		t.Fatalf("want a still-loaded error, got %v", err)
	}
	if slept > 30*time.Second {
		t.Errorf("the wait must be bounded, slept %v", slept)
	}
}

func TestUninstallRemovesTheFileAndSaysWhenThereIsNone(t *testing.T) {
	var calls []call
	m := Manager{GOOS: "darwin", Home: t.TempDir(), Dir: t.TempDir(), UID: 501, Run: recorder(&calls)}
	s := spec
	s.LogDir = t.TempDir()
	r, _ := m.Install(s, false)
	if _, err := m.Uninstall(true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(r.File); !os.IsNotExist(err) {
		t.Errorf("the plist must be gone: %v", err)
	}
	if len(calls) != 1 || !strings.HasPrefix(calls[0].args, "bootout") {
		t.Errorf("uninstall must stop the agent first: %v", calls)
	}
	if _, err := m.Uninstall(true); err == nil || !strings.Contains(err.Error(), "not installed") {
		t.Errorf("second uninstall: %v", err)
	}
}

func TestUnsupportedSystemIsRefused(t *testing.T) {
	m := Manager{GOOS: "windows", Home: t.TempDir()}
	if _, err := m.Install(spec, false); err == nil {
		t.Error("expected an error")
	}
}
