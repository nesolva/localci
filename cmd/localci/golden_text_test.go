package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/nesolva/localci/internal/explore"
	"github.com/nesolva/localci/internal/server"
	"github.com/nesolva/localci/internal/store"
)

// findingTime is the local time a finding prints; the golden holds a placeholder so it does not depend on the zone.
var findingTime = regexp.MustCompile(`, [A-Z][a-z]{2} \d{1,2} \d\d:\d\d\)`)

func noEstimateRun() server.Run {
	r := queuedRun()
	r.ID, r.State, r.ETAMS = "44", "running", 0
	return r
}

func queuedAs(id string) server.Run {
	r := queuedRun()
	r.ID = id
	return r
}

func findingsFixture(n int) explore.List {
	l := explore.List{Total: n, Cursor: int64(n)}
	for i := n; i >= 1; i-- {
		l.Findings = append(l.Findings, store.Finding{ID: int64(i), Run: "7", Suite: "e2e", Goal: "buy something", Severity: "high",
			Title: "pay button stays disabled", Steps: []string{"open cart", `click "Pay"`}, Screenshot: "/data/runs/7/shot.png",
			Test: "/data/runs/7/draft.spec.ts", TS: 1_700_000_000_000 + int64(i)*60_000})
	}
	return l
}

// The commands that print lists and one-liners keep their text and their NDJSON.
func TestGoldenFindingsEtaExplore(t *testing.T) {
	few, many := findingsFixture(2), findingsFixture(12)
	url := fake(t, map[string]any{
		"GET /api/findings?limit=11":                 many,
		"GET /api/findings?limit=500":                many,
		"GET /api/findings?limit=11&since=12h":       few,
		"GET /api/runs/42":                           server.RunDetail{Run: failedRun()},
		"GET /api/runs/43":                           server.RunDetail{Run: queuedAs("43")},
		"GET /api/runs/44":                           server.RunDetail{Run: noEstimateRun()},
		"POST /api/explore":                          server.ExploreStarted{Run: "9"},
		"GET /api/findings?limit=11&run=7":           explore.List{},
		"GET /api/findings?limit=11&run=7&since=12h": explore.List{},
	})
	for _, c := range []struct {
		name string
		args []string
	}{
		{"findings.txt", []string{"findings"}},
		{"findings_full.txt", []string{"findings", "--full", "--since", "12h"}},
		{"findings_all.txt", []string{"findings", "--all"}},
		{"findings_none.txt", []string{"findings", "--run", "7"}},
		{"findings.json", []string{"findings", "--json"}},
		{"eta.txt", []string{"eta", "42", "43", "44"}},
		{"eta.json", []string{"eta", "42", "43", "44", "--json"}},
		{"explore.txt", []string{"explore"}},
		{"explore.json", []string{"explore", "--json"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			out, errb, code := cli(t, url, c.args...)
			if code != 0 {
				t.Errorf("exit %d (stderr: %s)", code, errb)
			}
			golden(t, c.name, findingTime.ReplaceAllString(out, ", <time>)"))
		})
	}
}

// plan lists the checks a pull request would run and the jobs it skips, cut after ten of each unless --all.
func TestGoldenPlan(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("needs git")
	}
	repo := t.TempDir()
	sh := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	wf := filepath.Join(repo, ".github", "workflows")
	if err := os.MkdirAll(wf, 0o755); err != nil {
		t.Fatal(err)
	}
	jobs := "jobs:\n"
	for _, n := range []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k", "l"} {
		jobs += "  job-" + n + ":\n    runs-on: ubuntu-latest\n    steps:\n      - run: echo " + n + "\n"
	}
	os.WriteFile(filepath.Join(wf, "ci.yml"), []byte("name: CI\non: pull_request\n"+jobs), 0o644)
	os.WriteFile(filepath.Join(wf, "release.yml"), []byte("name: Release\non:\n  push:\n    tags: ['v*']\njobs:\n  ship:\n    runs-on: ubuntu-latest\n    steps:\n      - run: echo ship\n"), 0o644)
	sh("init", "-q", "-b", "main")
	sh("add", ".")
	sh("commit", "-q", "-m", "ci")
	sh("remote", "add", "origin", "https://github.com/acme/web.git")

	for _, c := range []struct {
		name string
		args []string
		code int
	}{
		{"plan.txt", []string{"plan", repo, "--base", "main"}, 0},
		{"plan_all.txt", []string{"plan", repo, "--base", "main", "--all"}, 0},
		{"plan.json", []string{"plan", repo, "--base", "main", "--json"}, 0},
		{"plan_push.txt", []string{"plan", repo, "--base", "main", "--event", "push"}, 0},
		{"plan_event.txt", []string{"plan", repo, "--event", "tag"}, 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			var out, errb bytes.Buffer
			if code := run(c.args, &out, &errb); code != c.code {
				t.Errorf("exit %d, want %d (stderr: %s)", code, c.code, errb.String())
			}
			golden(t, c.name, out.String()+errb.String())
		})
	}
}

// pinned is a config file and flags that leave nothing to what the machine reports, so the text is the same everywhere.
func pinned(t *testing.T, extra ...string) (file string, args []string) {
	t.Helper()
	file = writeConfig(t, `repos: [{name: acme/shop, checks: false}, {name: acme/web}]
suites:
  shop: {repos: [acme/shop], test: {repo: acme/shop, run: make e2e}}
explore:
  schedule: "0 2 * * *"
  suite: shop
  base_url: http://127.0.0.1:4310
  goals: [buy something]
  agent: {minutes: 10, env: [AWS_REGION]}
watch:
  poll: 5m
`)
	args = append([]string{"--config", file, "--capacity-cpus", "8", "--capacity-memory", "16GiB", "--capacity-reserve", "2GiB",
		"--capacity-docker-memory", "8GiB", "--capacity-check-slots", "3", "--capacity-job-slots", "1", "--fidelity-toolchains", "containers"}, extra...)
	return file, args
}

// config prints every key with its source, and what the explore section resolves to; doctor opens with the capacity.
func TestGoldenConfigAndDoctorCapacity(t *testing.T) {
	file, args := pinned(t)
	var out, errb bytes.Buffer
	if code := run(append([]string{"config"}, args...), &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	golden(t, "config.txt", strings.ReplaceAll(out.String(), file, "<config>"))

	out.Reset()
	if code := run(append([]string{"config", "--json"}, args...), &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	golden(t, "config.json", strings.ReplaceAll(out.String(), file, "<config>"))

	eff, _, code := load("doctor", args, &errb, nil)
	if eff == nil {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	out.Reset()
	doctorCapacity(&out, eff)
	golden(t, "doctor_capacity.txt", out.String())
}
