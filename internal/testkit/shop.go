package testkit

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// ShopRoot returns the repository root for a test of the sample suite, the Playwright package driving the example
// shop. It skips the test when `npm install` at the root or `npm run build -w packages/playwright` has not been run,
// or Node is missing; extra names further files (relative to the root) the test needs. CI sets
// LOCALCI_TEST_SAMPLE=require where it has installed all of it, and there a skip is a failure.
func ShopRoot(t *testing.T, extra ...string) string {
	t.Helper()
	wd, _ := os.Getwd()
	root := filepath.Join(wd, "..", "..")
	for _, need := range append([]string{"node_modules/.bin/localci-playwright", "packages/playwright/dist/cli.js", "examples/acme-shop/package.json"}, extra...) {
		if _, err := os.Stat(filepath.Join(root, need)); err != nil {
			skipSample(t, fmt.Sprintf("%s (npm install; npm run build -w packages/playwright): %v", need, err))
		}
	}
	if _, err := exec.LookPath("node"); err != nil {
		skipSample(t, "Node")
	}
	return root
}

func skipSample(t *testing.T, need string) {
	t.Helper()
	if os.Getenv("LOCALCI_TEST_SAMPLE") == "require" {
		t.Fatal("LOCALCI_TEST_SAMPLE=require: the sample needs " + need)
	}
	t.Skip("the sample needs " + need)
}

// CopyShop copies the example shop into a new git repository (its dependencies left out), writes the overlay files
// (path relative to the shop, content) over it, commits, and returns the repository's directory.
func CopyShop(t *testing.T, root string, overlay map[string]string) string {
	t.Helper()
	src, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.CopyFS(src, os.DirFS(filepath.Join(root, "examples", "acme-shop"))); err != nil {
		t.Fatal(err)
	}
	os.RemoveAll(filepath.Join(src, "node_modules"))
	for name, body := range overlay {
		if err := os.WriteFile(filepath.Join(src, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	Git(t, src, "init", "-q", "-b", "main")
	Git(t, src, "add", "-A")
	Git(t, src, "commit", "-q", "-m", "sample")
	return src
}

// ShopSuiteYAML is the sample suite's configuration: the shop's port and database in the test environment, plus
// env; snapshot adds the database's snapshot command; tail is the suite's remaining lines (indented four spaces).
func ShopSuiteYAML(root string, env map[string]string, snapshot bool, tail string) string {
	all := map[string]string{"PORT": `{{port "web"}}`, "DB_PATH": "{{db.url}}"}
	maps.Copy(all, env)
	var envYAML strings.Builder
	for _, k := range slices.Sorted(maps.Keys(all)) {
		b, _ := json.Marshal(all[k])
		fmt.Fprintf(&envYAML, "        %s: %s\n", k, b)
	}
	snap := ""
	if snapshot {
		snap = "      snapshot: \"cp {{template}} {{name}}\"\n"
	}
	return fmt.Sprintf(`suites:
  shop:
    repos: [acme/shop]
    prepare:
      - repo: acme/shop
        run: 'ln -sfn %s/node_modules node_modules'
        cache_key: [package.json]
        keep: [node_modules]
    database:
      driver: command
      template: {seed: "echo '{\"tenants\":{}}' > {{db.url}}"}
      create: "cp {{template}} {{name}}"
      drop: "rm -f {{name}}"
%s    test:
      repo: acme/shop
      run: npx playwright test
      env:
%s%s`, root, snap, envYAML.String(), tail)
}
