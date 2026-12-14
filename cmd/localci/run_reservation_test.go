package main

import (
	"fmt"
	"os"
	osexec "os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// takesLease is what every command of the run below does: a `localci lease` of its own, then a line saying who it was,
// whether it was told of a reservation and how the lease ended. A lease that waits gives up, so a red run ends.
const takesLease = `if "$LOCALCI_TEST_BIN" lease --timeout 5s --cpus 1 -- true; then r=ok; else r="exit $?"; fi
echo "$1 ${LOCALCI_LEASE:+told} $r" >>"$LOCALCI_TEST_LOG"
`

const oneTestReport = `{"v":1,"t":"begin","ts":1,"shard":1,"total":1}
{"v":1,"t":"test.begin","ts":2,"test":"a","file":"a","title":"a","line":1,"retry":0}
{"v":1,"t":"test.end","ts":3,"test":"a","status":"passed","ms":1,"retry":0}
{"v":1,"t":"end","ts":4,"status":"passed"}
`

// A run that fills the machine holds it in the account in every gate but off. What it starts is inside that
// reservation: a lease taken by any of its commands ends, before and after the suite's run trades the room it prepared
// in for the room its shards run in.
func TestRunReservationCoversWhatARunStarts(t *testing.T) {
	for _, gate := range []string{"on", "warn", "off"} {
		t.Run("gate "+gate, func(t *testing.T) {
			leaseBox(t)
			t.Setenv("LOCALCI_CAPACITY_CPUS", "1")
			home, err := os.MkdirTemp("", "lc") // short: the socket lives under it
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.RemoveAll(home) })
			// No token, so that this serve asks no forge about acme/app.
			bin := filepath.Join(home, "bin")
			log := filepath.Join(home, "leases")
			for name, value := range map[string]string{
				"XDG_DATA_HOME": home, "LOCALCI_SOCKET": "", "GITHUB_TOKEN": "", "PATH": bin + string(os.PathListSeparator) + os.Getenv("PATH"),
				"LOCALCI_TEST_BIN": os.Args[0], "LOCALCI_TEST_LOG": log,
			} {
				t.Setenv(name, value)
			}
			use, rep := filepath.Join(home, "use.sh"), filepath.Join(home, "report")
			// A variable of the same name written in the configuration loses to the run's own, as the other core ones do.
			own := ""
			if gate != "off" {
				own = "LOCALCI_LEASE: r-0-mine"
			}
			src := filepath.Join(home, "app")
			write := func(path, body string, mode os.FileMode) {
				t.Helper()
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(body), mode); err != nil {
					t.Fatal(err)
				}
			}
			write(filepath.Join(bin, "gh"), "#!/bin/sh\nexit 1\n", 0o755)
			write(use, takesLease, 0o644)
			write(rep, oneTestReport, 0o644)
			write(filepath.Join(src, ".github", "workflows", "ci.yml"), fmt.Sprintf(`on: pull_request
jobs:
  t:
    runs-on: ubuntu-latest
    steps:
      - run: sh '%s' step
        env: {%s}
`, use, own), 0o644)
			for _, args := range [][]string{
				{"init", "-q", "-b", "main", src},
				{"-C", src, "remote", "add", "origin", "https://github.com/acme/app.git"},
				{"-C", src, "add", "-A"},
				{"-C", src, "-c", "user.name=t", "-c", "user.email=t@localhost", "commit", "-q", "-m", "start"},
			} {
				if out, err := osexec.Command("git", args...).CombinedOutput(); err != nil {
					t.Fatalf("git %v: %v\n%s", args, err, out)
				}
			}
			cfg := writeConfig(t, fmt.Sprintf(`repos: [{name: acme/app, path: %[1]q, checks: false}]
capacity: {gate: "%[2]s"}
notify: {on: []}
suites:
  app:
    repos: [acme/app]
    prepare: [{repo: acme/app, run: "sh '%[3]s' prepare"}]
    database:
      driver: command
      template: {seed: "sh '%[3]s' seed; : > '{{db.url}}'"}
      create: "sh '%[3]s' create; : > {{name}}"
      drop: "sh '%[3]s' drop; rm -f {{name}}"
    stack:
      - {name: api, repo: acme/app, run: "sh '%[3]s' service; echo up; exec sleep 60", ready: {log: up}}
    test:
      repo: acme/app
      list: "sh '%[3]s' list >&2; echo '{\"test\":\"a\",\"file\":\"a\",\"title\":\"a\",\"line\":1}'"
      run: "sh '%[3]s' test; cat '%[4]s' >>\"$LOCALCI_REPORT\""
      env: {%[5]s}
    shards: 1
    timeout: 2m
`, src, gate, use, rep, own))

			data := filepath.Join(home, "localci")
			serve := osexec.Command(os.Args[0], "serve", "--data-dir", data, "--config", cfg,
				"--server-port", freePort(t), "--server-worker-port", freePort(t))
			var said strings.Builder
			serve.Stdout, serve.Stderr = &said, &said
			if err := serve.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				serve.Process.Signal(syscall.SIGTERM) // it takes what its runs started with it
				stuck := time.AfterFunc(20*time.Second, func() { serve.Process.Kill() })
				defer stuck.Stop()
				serve.Wait()
				if t.Failed() {
					t.Log(said.String())
				}
			})
			waitUntil(t, "serve to answer", func() bool { return answers(data) })
			t.Chdir(src)
			t.Setenv("LOCALCI_SOCKET", "")
			for _, args := range [][]string{{"run", "--suite", "app"}, {"run", "--checks"}} {
				if out, errs, code := localci(append(args, "--wait", "--timeout", "90s")...); code != exitOK {
					t.Errorf("%v: exit %d\n%s%s", args, code, out, errs)
				}
			}

			b, err := os.ReadFile(log)
			if err != nil {
				t.Fatal(err)
			}
			told := "told"
			if gate == "off" {
				told = "" // nothing is written to the account, so there is nothing to name
			}
			var want []string
			for _, who := range []string{"prepare", "seed", "list", "create", "service", "test", "drop", "step"} {
				want = append(want, who+" "+told+" ok")
			}
			got := strings.Split(strings.TrimSpace(string(b)), "\n")
			slices.Sort(got)
			got = slices.Compact(got) // the template and the shard each drop a database
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Errorf("leases taken by the run's commands:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
		})
	}
}
