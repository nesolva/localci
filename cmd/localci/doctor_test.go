package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nesolva/localci/internal/capacity"
	"github.com/nesolva/localci/internal/config"
)

// A reserve that leaves nothing of the machine loads while the gate is not on; doctor is where the user hears of it.
func TestDoctorSaysAReserveTooLarge(t *testing.T) {
	file := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(file, []byte("capacity:\n  reserve: 64GiB\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	eff, err := config.Load(config.Options{Path: file, Env: func(string) string { return "" },
		Machine: capacity.Machine{CPUs: 8, TotalMemory: 24 << 30}})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	doctorCapacity(&out, eff)
	want := "\nreserve   " + file + ":2: capacity.reserve: 64 GiB is not less than the machine's memory (24 GiB)"
	if !strings.Contains(out.String(), want) {
		t.Errorf("doctor says:\n%s\nwant it to contain:%s", out.String(), want)
	}
}

// A prepare step with a cache_key and nothing to keep runs every time; doctor says so, once per such step.
func TestDoctorSaysAPrepareThatIsNeverSkipped(t *testing.T) {
	const suiteOf = `
suites:
  e2e:
    repos: [acme/app]
    test: {repo: acme/app, run: "true"}
    prepare:
`
	say := func(t *testing.T, prepare string) string {
		t.Helper()
		file := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(file, []byte(suiteOf+prepare), 0o644); err != nil {
			t.Fatal(err)
		}
		eff, err := config.Load(config.Options{Path: file, Env: func(string) string { return "" },
			Machine: capacity.Machine{CPUs: 8, TotalMemory: 24 << 30}})
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		doctorPrepare(&out, eff)
		return out.String()
	}

	want := "prepare step 2 (acme/app): cache_key without keep, so it runs every time: the checkout removes what it builds. Add keep: [paths].\n\n"
	got := say(t, `      - {repo: acme/app, run: "make deps", cache_key: [lock.txt], keep: [node_modules]}
      - {repo: acme/app, run: "make build", cache_key: [lock.txt]}
      - {repo: acme/app, run: "make seed"}
`)
	if got != want {
		t.Errorf("doctor says:\n%q\nwant:\n%q", got, want)
	}
	if got := say(t, `      - {repo: acme/app, run: "make deps", cache_key: [lock.txt], keep: [node_modules]}
`); got != "" {
		t.Errorf("a step with both keys: doctor says %q, want nothing", got)
	}
}
