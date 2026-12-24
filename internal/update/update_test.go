package update

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestNewer(t *testing.T) {
	for _, c := range []struct {
		release, current string
		want             bool
	}{
		{"0.2.3", "0.2.2", true}, {"0.10.0", "0.9.9", true}, {"1.0.0", "0.9.9", true},
		{"0.2.2", "0.2.2", false}, {"0.2.1", "0.2.2", false},
		{"0.3.0", "0.3.0-rc1", true}, {"0.2.9", "0.3.0-rc1", false}, {"0.3.0-rc2", "0.3.0-rc1", false},
		{"0.2.3", "dev", false}, {"0.2.3", "0.2.2-next", false}, {"", "0.2.2", false},
	} {
		if got := Newer(c.release, c.current); got != c.want {
			t.Errorf("Newer(%q, %q) = %v", c.release, c.current, got)
		}
	}
	for v, want := range map[string]bool{"0.2.2": true, "0.3.0-rc1": true, "dev": false, "a1b2c3d": false, "0.2.2-next": false} {
		if Released(v) != want {
			t.Errorf("Released(%q) = %v", v, !want)
		}
	}
}

// The key in the binary is the maintainer's, and it verifies what cosign really published.
func TestTheSignatureOfARealRelease(t *testing.T) {
	pem, err := os.ReadFile("../../cosign.pub")
	if err != nil {
		t.Fatal(err)
	}
	body := strings.Join(strings.Split(strings.TrimSpace(string(pem)), "\n")[1:], "")
	if body, _, _ = strings.Cut(body, "-----"); body != releaseKey {
		t.Errorf("releaseKey is not cosign.pub")
	}
	sums, sig := read(t, "testdata/checksums.txt"), read(t, "testdata/checksums.txt.sig")
	if err := verify(sums, sig); err != nil {
		t.Fatal(err)
	}
	if err := verify(append(sums, "0000  localci_9.9.9_linux_amd64.tar.gz\n"...), sig); err == nil {
		t.Error("changed checksums pass")
	}
	for _, bad := range []string{"", "{}", "not json"} {
		if verify(sums, []byte(bad)) == nil {
			t.Errorf("signature %q passes", bad)
		}
	}
}

func read(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func script(says string) string { return "#!/bin/sh\necho 'localci " + says + "'\n" }

// publish serves a release signed with a key of the test and points the package at it.
func publish(t *testing.T, version, binary string) (files map[string][]byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	var archive bytes.Buffer
	gz := gzip.NewWriter(&archive)
	tw := tar.NewWriter(gz)
	for name, body := range map[string]string{"README.md": "hi", "localci": binary} {
		tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(body)), Typeflag: tar.TypeReg})
		tw.Write([]byte(body))
	}
	tw.Close()
	gz.Close()
	name := fmt.Sprintf("localci_%s_%s_%s.tar.gz", version, runtime.GOOS, runtime.GOARCH)
	sums := fmt.Appendf(nil, "%x  %s\n", sha256.Sum256(archive.Bytes()), name)
	digest := sha256.Sum256(sums)
	sig, _ := ecdsa.SignASN1(rand.Reader, key, digest[:])
	bundle, _ := json.Marshal(map[string]any{"messageSignature": map[string]any{"signature": sig}})
	base := "/v" + version + "/"
	files = map[string][]byte{
		"/latest":   fmt.Appendf(nil, `{"tag_name":"v%s","html_url":"https://github.com/nesolva/localci/releases/tag/v%s"}`, version, version),
		base + name: archive.Bytes(), base + "checksums.txt": sums, base + "checksums.txt.sig": bundle,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if b, ok := files[r.URL.Path]; ok {
			w.Write(b)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	der, _ := x509.MarshalPKIXPublicKey(&key.PublicKey)
	oldLatest, oldDownload, oldKey := latestURL, downloadURL, releaseKey
	latestURL, downloadURL, releaseKey = srv.URL+"/latest", srv.URL, base64.StdEncoding.EncodeToString(der)
	t.Cleanup(func() { latestURL, downloadURL, releaseKey = oldLatest, oldDownload, oldKey })
	return files
}

func installed(t *testing.T) string {
	t.Helper()
	exe := filepath.Join(t.TempDir(), "localci")
	if err := os.WriteFile(exe, []byte(script("0.2.2")), 0o755); err != nil {
		t.Fatal(err)
	}
	return exe
}

func waitPhase(t *testing.T, u *Updater, phase string) Status {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if s := u.Status(); s.Phase == phase {
			return s
		}
	}
	t.Fatalf("status = %+v, never %q", u.Status(), phase)
	return Status{}
}

// Pressing the button installs at once and restarts only when no run would be cut short.
func TestApplyInstallsAndRestartsOnceNoRunIsActive(t *testing.T) {
	publish(t, "0.3.0", script("0.3.0"))
	exe, data := installed(t), t.TempDir()
	var active, changes, held atomic.Int64
	active.Store(2)
	restarted := make(chan string, 1)
	u := New(Options{Version: "0.2.2", Exe: exe, DataDir: data, Changed: func() { changes.Add(1) },
		Hold: func(bool) { held.Add(1) },
		Active: func(context.Context) (int, int, error) {
			if held.Load() != 1 {
				t.Error("counts the runs while new ones may still start")
			}
			return int(active.Load()), 0, nil
		},
		Restart: func(p string) { restarted <- p }})
	if err := u.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	if s := u.Status(); s.Phase != Available || s.Latest != "0.3.0" || s.Notes == "" || s.Command != "" {
		t.Fatalf("status = %+v", s)
	}
	if err := u.Apply(t.Context()); err != nil {
		t.Fatal(err)
	}
	if s := waitPhase(t, u, Waiting); s.Runs != 2 {
		t.Errorf("status = %+v, want it to wait for 2 runs", s)
	}
	if string(read(t, exe)) != script("0.3.0") || string(read(t, filepath.Join(data, "localci.previous"))) != script("0.2.2") {
		t.Error("the new binary is not in place, or the old one was not kept")
	}
	select {
	case <-restarted:
		t.Fatal("restarted with runs going")
	default:
	}
	active.Store(0)
	select {
	case p := <-restarted:
		if want, _ := filepath.EvalSymlinks(exe); p != want {
			t.Errorf("restarts %s, want %s", p, want)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("never restarted")
	}
	if changes.Load() < 4 {
		t.Errorf("%d changes were announced", changes.Load())
	}
}

// The button installs what is the latest release when it is pressed, not when the server last looked.
func TestApplyInstallsTheLatestReleaseOfNow(t *testing.T) {
	publish(t, "0.3.0", script("0.3.0"))
	exe := installed(t)
	restarted := make(chan string, 1)
	u := New(Options{Version: "0.2.2", Exe: exe, Restart: func(p string) { restarted <- p },
		Active: func(context.Context) (int, int, error) { return 0, 0, nil }})
	if err := u.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	publish(t, "0.2.2", script("0.2.2")) // 0.3.0 was withdrawn
	if err := u.Apply(t.Context()); !errors.Is(err, ErrNone) || u.Status().Latest != "" {
		t.Fatalf("Apply = %v, status %+v; want nothing to install", err, u.Status())
	}
	publish(t, "0.3.1", script("0.3.1"))
	if err := u.Apply(t.Context()); err != nil {
		t.Fatal(err)
	}
	<-restarted
	if string(read(t, exe)) != script("0.3.1") {
		t.Errorf("installed %s", read(t, exe))
	}
}

// A server that is told to stop while the restart waits stops.
func TestAServerToldToStopDoesNotRestart(t *testing.T) {
	publish(t, "0.3.0", script("0.3.0"))
	done := make(chan struct{})
	var active atomic.Int64
	active.Store(1)
	counted := make(chan struct{}, 100)
	u := New(Options{Version: "0.2.2", Exe: installed(t), Done: done, Restart: func(string) { t.Error("restarted") },
		Active: func(context.Context) (int, int, error) { counted <- struct{}{}; return int(active.Load()), 0, nil }})
	if err := u.Apply(t.Context()); err != nil {
		t.Fatal(err)
	}
	waitPhase(t, u, Waiting)
	close(done)
	active.Store(0) // the stop cancels what runs
	time.Sleep(idleEvery + 200*time.Millisecond)
	if s := u.Status(); s.Phase != Waiting {
		t.Errorf("status = %+v", s)
	}
}

// Checks cannot be held, and a machine may always have one: the suites are let go now and then, and the restart still
// happens with them held.
func TestChecksDoNotHoldTheSuitesBackForEver(t *testing.T) {
	publish(t, "0.3.0", script("0.3.0"))
	oldHold, oldRest := holdFor, restFor
	holdFor, restFor = 0, 0
	t.Cleanup(func() { holdFor, restFor = oldHold, oldRest })
	var held atomic.Bool
	var checks atomic.Int64
	checks.Store(1)
	turns := make(chan bool, 100)
	restarted := make(chan bool, 1)
	u := New(Options{Version: "0.2.2", Exe: installed(t), Restart: func(string) { restarted <- held.Load() },
		Hold:   func(on bool) { held.Store(on); turns <- on },
		Active: func(context.Context) (int, int, error) { return 0, int(checks.Load()), nil }})
	if err := u.Apply(t.Context()); err != nil {
		t.Fatal(err)
	}
	for i, want := range []bool{true, false, true, false} {
		if got := <-turns; got != want {
			t.Fatalf("turn %d: held = %v", i, got)
		}
	}
	checks.Store(0)
	if !<-restarted {
		t.Error("restarted while a suite could start")
	}
}

// Whatever is wrong with a release, the binary that works stays, and the dashboard can say why and offer to try again.
func TestAReleaseThatDoesNotHoldIsNotInstalled(t *testing.T) {
	for name, spoil := range map[string]func(map[string][]byte){
		"another archive": func(f map[string][]byte) {
			for k := range f {
				if strings.HasSuffix(k, ".tar.gz") {
					f[k] = append(bytes.Clone(f[k]), 0)
				}
			}
		},
		"other checksums": func(f map[string][]byte) { f["/v0.3.0/checksums.txt"] = []byte("00  x\n") },
		"no signature":    func(f map[string][]byte) { delete(f, "/v0.3.0/checksums.txt.sig") },
	} {
		t.Run(name, func(t *testing.T) {
			spoil(publish(t, "0.3.0", script("0.3.0")))
			staysPut(t)
		})
	}
	t.Run("a binary that is another version", func(t *testing.T) { publish(t, "0.3.0", script("0.1.0")); staysPut(t) })
	t.Run("a binary that does not start", func(t *testing.T) { publish(t, "0.3.0", "#!/bin/sh\nexit 1\n"); staysPut(t) })
}

func staysPut(t *testing.T) {
	t.Helper()
	exe := installed(t)
	u := New(Options{Version: "0.2.2", Exe: exe, Restart: func(string) { t.Error("restarted") },
		Active: func(context.Context) (int, int, error) { return 0, 0, nil }})
	if err := u.Apply(t.Context()); err != nil {
		t.Fatal(err)
	}
	if s := waitPhase(t, u, Failed); s.Error == "" || s.Latest != "0.3.0" {
		t.Errorf("status = %+v", s)
	}
	if string(read(t, exe)) != script("0.2.2") {
		t.Error("the installed binary changed")
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(exe), ".localci-update-*")); len(left) > 0 {
		t.Errorf("left behind: %v", left)
	}
}

func TestInstallWithoutAServer(t *testing.T) {
	publish(t, "0.3.0", script("0.3.0"))
	exe := installed(t)
	if v, err := Install(t.Context(), "0.2.2", exe); err != nil || v != "0.3.0" {
		t.Fatalf("Install = %q, %v", v, err)
	}
	if _, err := Install(t.Context(), "0.3.0", exe); !errors.Is(err, ErrNone) {
		t.Errorf("a second time: %v, want ErrNone", err)
	}
	if _, err := Install(t.Context(), "dev", exe); err == nil {
		t.Error("a build that is not a release updated itself")
	}
}

func TestTargetOf(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	keg := filepath.Join(root, "Cellar", "localci", "0.2.2", "bin")
	os.MkdirAll(keg, 0o755)
	os.MkdirAll(filepath.Join(root, "bin"), 0o755)
	os.WriteFile(filepath.Join(keg, "localci"), nil, 0o755)
	os.Symlink(filepath.Join(keg, "localci"), filepath.Join(root, "bin", "localci"))
	got, err := targetOf(filepath.Join(root, "bin", "localci"))
	if err != nil || got.brew != filepath.Join(root, "bin", "brew") || got.formula != "localci" ||
		got.restart != filepath.Join(root, "opt", "localci", "bin", "localci") || got.manual != "" {
		t.Errorf("under Homebrew: %+v, %v", got, err)
	}
	if os.Getuid() == 0 {
		t.Skip("root may write anywhere")
	}
	exe := installed(t)
	dir := filepath.Dir(exe)
	os.Chmod(dir, 0o555)
	t.Cleanup(func() { os.Chmod(dir, 0o755) })
	if got, err := targetOf(exe); err != nil || !strings.Contains(got.manual, "sudo") {
		t.Errorf("in a folder of someone else: %+v, %v", got, err)
	}
}

func TestANilUpdaterHasNothingToOffer(t *testing.T) {
	u := New(Options{Version: "dev"})
	if u != nil || u.Status() != (Status{}) {
		t.Errorf("a checkout's build offers %+v", u.Status())
	}
	if u.Apply(t.Context()) == nil {
		t.Error("Apply on it does something")
	}
}
