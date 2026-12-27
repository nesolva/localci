package config

import (
	"fmt"
	"strings"
)

//go:generate go run ./gen ../../docs/config.md

// Markdown renders docs/config.md from the schema. `go generate ./...`
// writes it and a test fails when the committed file is stale.
func Markdown() string {
	var b strings.Builder
	b.WriteString("<!-- Generated from internal/config by `go generate ./...`. Do not edit by hand. -->\n\n")
	b.WriteString("# Configuration\n\n")
	b.WriteString("localci reads `~/.config/localci/config.yaml` (`$XDG_CONFIG_HOME/localci/config.yaml` when set). " +
		"Every setting is optional except `repos`. Later layers win: defaults, the file, `LOCALCI_*` environment variables, then flags. " +
		"Run `localci config` to see the effective value of each setting and where it came from " +
		"(`default`, `auto`, `file`, `env` or `flag`).\n\n")
	b.WriteString("Point at another file with `--config path` or `LOCALCI_CONFIG`.\n\n")
	b.WriteString("## Example\n\n```yaml\n")
	b.WriteString(example)
	b.WriteString("```\n\n## Settings\n\n")
	b.WriteString("| Key | Default | Env var | Flag | Description |\n|---|---|---|---|---|\n")
	for _, f := range Fields {
		env, flg := "n/a", "n/a"
		if !f.noEnv {
			env = "`" + EnvName(f.Key) + "`"
			flg = "`--" + FlagName(f.Key) + "`"
		}
		def := f.Default
		if def == "" {
			def = "-"
		}
		fmt.Fprintf(&b, "| `%s` | `%s` | %s | %s | %s |\n", f.Key, def, env, flg, f.Doc)
	}
	b.WriteString("\n`auto` settings are worked out from the machine when localci starts " +
		"and show the source `auto` in `localci config`. Setting `capacity.cpus` or `capacity.memory` by hand " +
		"also changes the slots that `auto` picks.\n\n")
	b.WriteString("## What changed for memory and the gate\n\n" +
		"- `capacity.memory: auto` used to be the memory free when localci started, so it changed with whatever else was running. " +
		"It is now the machine's total memory minus `capacity.reserve`, the same on every start. " +
		"A value you set by hand keeps meaning an upper limit; with `capacity.gate: on`, what the machine has free right now still applies on top of it.\n" +
		"- If the machine's total memory cannot be read, `auto` memory stays unset (`localci config` shows `unknown`) and localci runs one check at a time. " +
		"With `capacity.gate: on`, unknown is never treated as unlimited; with `off` the capacity is used as configured. A memory you set by hand is used as given.\n" +
		"- `capacity.reserve`, `capacity.max_load` and `capacity.gate` are new. `gate: off` is how localci behaved before them; the default, `gate: warn`, only logs what would have waited. " +
		"No setting was removed or renamed, and a config file written before them loads unchanged.\n" +
		"- `capacity.check_slots` and `capacity.job_slots` are informative today: `localci doctor` and the settings page show them, " +
		"and they do not limit what runs.\n")
	return b.String()
}

const example = `version: 1
repos:
  - name: acme/api
    workflows:
      skip: [release.yml]
  - name: acme/web
    checks: true      # false: suites only, no workflow checks
  - name: acme/local  # lives only on this machine, no origin needed
    path: ~/code/local
    checks: false     # nothing to poll on GitHub
watch:
  poll: 60s
  max_age: 24h
  drafts: false
  forks: label        # never | label | always
capacity:
  cpus: auto
  memory: auto        # total memory minus reserve
  reserve: auto       # a sixth of the memory, 1-2 GiB
  docker_memory: auto
  check_slots: auto
  job_slots: auto
  max_load: 1.5       # times the CPUs
  gate: warn          # on | warn | off
  max_shards: 0       # 0: no limit
fidelity:
  merge_ref: true
  path_filters: true
  toolchains: auto    # mise if installed, else containers
  docker_cache: true
notify:
  on: [failed, passed, slow]
server:
  port: 7357
`
