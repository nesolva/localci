<!-- Generated from internal/config by `go generate ./...`. Do not edit by hand. -->

# Configuration

localci reads `~/.config/localci/config.yaml` (`$XDG_CONFIG_HOME/localci/config.yaml` when set). Every setting is optional except `repos`. Later layers win: defaults, the file, `LOCALCI_*` environment variables, then flags. Run `localci config` to see the effective value of each setting and where it came from (`default`, `auto`, `file`, `env` or `flag`).

Point at another file with `--config path` or `LOCALCI_CONFIG`.

## Example

```yaml
version: 1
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
```

## Settings

| Key | Default | Env var | Flag | Description |
|---|---|---|---|---|
| `version` | `1` | n/a | n/a | Schema version. Only 1 exists. |
| `repos` | `(none)` | `LOCALCI_REPOS` | `--repos` | Repositories to watch, as `owner/name` entries; each may set `workflows.skip` (workflow files to ignore) and `checks: false` (watch it for suites only, run none of its workflow checks). `path` maps a repository to its checkout on this machine (`~` allowed, must exist): `localci run` from that directory tests it as this repository whatever `origin` says, so a repository with no `origin` works (suites clone it from that directory, not from GitHub); a repository with `path` and `checks: false` is not polled for pull requests, so set both for one that lives only here. Required to run checks. Env and flag take a comma-separated list of names, which replaces the whole list (so `path` is set in the file only). |
| `watch.poll` | `60s` | `LOCALCI_WATCH_POLL` | `--watch-poll` | How often to look for new or updated pull requests (at least 10s). |
| `watch.max_age` | `24h` | `LOCALCI_WATCH_MAX_AGE` | `--watch-max-age` | Pull request heads older than this only run when submitted by hand. |
| `watch.drafts` | `false` | `LOCALCI_WATCH_DRAFTS` | `--watch-drafts` | Also run checks on draft pull requests. |
| `watch.forks` | `label` | `LOCALCI_WATCH_FORKS` | `--watch-forks` | Pull requests from forks: `never` runs none, `label` runs one while it has the `ok-to-test` label and someone with write access has approved its latest commit in a review (each new push needs a new approval; removing the label stops it) or its author has write access and the pull request comes from the author's own fork (GitHub does not let authors approve their own pull request; a pull request from someone else's fork always needs the approval). Remaining risk: anyone the author added as a collaborator on their own fork can push to it, and those pushes run without a review. `always` runs all. |
| `capacity.cpus` | `auto` | `LOCALCI_CAPACITY_CPUS` | `--capacity-cpus` | CPUs localci may use. `auto` is the machine's logical CPUs. |
| `capacity.memory` | `auto` | `LOCALCI_CAPACITY_MEMORY` | `--capacity-memory` | Memory localci may use, such as `8GiB`. `auto` is the machine's total memory minus `capacity.reserve`, so it does not change with what happens to be free. A value you set is an upper limit; with `capacity.gate: on`, what the machine has free right now still applies too. If the machine's memory cannot be read, `auto` stays unset and, with `capacity.gate: on`, checks run one at a time. `0` set by hand means no memory limit, as before. |
| `capacity.reserve` | `auto` | `LOCALCI_CAPACITY_RESERVE` | `--capacity-reserve` | Memory kept for everything else on the machine, such as `2GiB`. `auto` is a sixth of the machine's memory, between 1 GiB and 2 GiB and never more than half of it (without `capacity.gate: on`, `capacity.memory: auto` still leaves at least 1 GiB out). With `capacity.gate: on`, a size set by hand that is not less than the machine's memory is a configuration error. |
| `capacity.docker_memory` | `auto` | `LOCALCI_CAPACITY_DOCKER_MEMORY` | `--capacity-docker-memory` | Memory available to Docker, such as `6GiB`. `auto` asks `docker info`; 0 when Docker is not running. |
| `capacity.check_slots` | `auto` | `LOCALCI_CAPACITY_CHECK_SLOTS` | `--capacity-check-slots` | Checks running at once. `auto` follows CPUs, memory and Docker memory. |
| `capacity.job_slots` | `auto` | `LOCALCI_CAPACITY_JOB_SLOTS` | `--capacity-job-slots` | Pull request runs in progress at once. `auto` is half the check slots, at least 1. |
| `capacity.max_load` | `1.5` | `LOCALCI_CAPACITY_MAX_LOAD` | `--capacity-max-load` | How busy the machine may be before localci starts no new check, as a factor of its CPUs: with 8 CPUs, `1.5` is a load of 12. |
| `capacity.gate` | `warn` | `LOCALCI_CAPACITY_GATE` | `--capacity-gate` | Whether localci holds back new work when the machine is short of memory or busy: `on` holds it, `warn` only logs what it would have held back (to tune the settings above), `off` never does, as before. `warn` is the default until the thresholds are calibrated on a calm machine. |
| `capacity.max_shards` | `0` | `LOCALCI_CAPACITY_MAX_SHARDS` | `--capacity-max-shards` | The most shards (parallel test processes) one run of a suite may have, workers' included; `0` is no limit. A suite's own `max_shards` and `localci run --max-shards` can lower it, never raise it. With a suite's `shards: N` the lower of the two is used. |
| `fidelity.merge_ref` | `true` | `LOCALCI_FIDELITY_MERGE_REF` | `--fidelity-merge-ref` | Test the pull request's merge result (`refs/pull/N/merge`) instead of its head. |
| `fidelity.path_filters` | `true` | `LOCALCI_FIDELITY_PATH_FILTERS` | `--fidelity-path-filters` | Honour a workflow's `paths` and `paths-ignore`. |
| `fidelity.toolchains` | `auto` | `LOCALCI_FIDELITY_TOOLCHAINS` | `--fidelity-toolchains` | How `setup-*` tool versions are provided. `auto` uses `mise` when installed, else containers. |
| `fidelity.docker_cache` | `true` | `LOCALCI_FIDELITY_DOCKER_CACHE` | `--fidelity-docker-cache` | Give the `docker run` lines of a check a cache volume that survives from one run to the next. |
| `suites` | `{}` | n/a | n/a | E2E suites, each a mapping under its name (lowercase letters, digits and `-`): `repos`, `trigger`, `prepare`, `database`, `stack`, `test`, `shards` (a number or `auto`), `max_shards`, `mode` (`fast` or `slow`), `isolation`, `timeout`. See docs/suites.md. |
| `explore` | `(off)` | n/a | n/a | The nightly exploratory agent: `schedule` (cron, five fields), `suite` (the suite whose stack it explores), `base_url` (where the app listens), `goals` (what it tries, in your words), `agent.command`, `agent.minutes` and `agent.env`. Off when the section is absent; when present it needs all of `schedule`, `suite`, `base_url` and at least one goal. See docs/explore.md. |
| `notify.on` | `failed, passed, slow` | `LOCALCI_NOTIFY_ON` | `--notify-on` | Which outcomes of a run you started by hand (`localci run`, a retry) raise a desktop notification: any of `failed`, `passed`, and `slow` for one that is still going well past its usual time. Cancelled runs never do. Env and flag take a comma-separated list. |
| `server.port` | `7357` | `LOCALCI_SERVER_PORT` | `--server-port` | Port of the dashboard (127.0.0.1 only). The CLI uses the API socket in the data directory, not this port. |
| `server.listen` | `local` | `LOCALCI_SERVER_LISTEN` | `--server-listen` | Where the worker listener binds: `local` is 127.0.0.1 only, `lan` is every network interface so another machine can join as a worker. The dashboard and the API socket never leave this machine. |
| `server.worker_port` | `7358` | `LOCALCI_SERVER_WORKER_PORT` | `--server-worker-port` | Port of the worker listener (TLS, worker credentials only). |
| `workers.forks` | `false` | `LOCALCI_WORKERS_FORKS` | `--workers-forks` | Let runs of pull requests from forks use workers. Off by default: a fork's code would run on another machine. |
| `update.check` | `true` | `LOCALCI_UPDATE_CHECK` | `--update-check` | Ask GitHub for a newer release of localci when `serve` starts and every six hours, and offer it on the dashboard. The question carries nothing about this machine. Nothing is installed until you press the button or run `localci update`. |

`auto` settings are worked out from the machine when localci starts and show the source `auto` in `localci config`. Setting `capacity.cpus` or `capacity.memory` by hand also changes the slots that `auto` picks.

## What changed for memory and the gate

- `capacity.memory: auto` used to be the memory free when localci started, so it changed with whatever else was running. It is now the machine's total memory minus `capacity.reserve`, the same on every start. A value you set by hand keeps meaning an upper limit; with `capacity.gate: on`, what the machine has free right now still applies on top of it.
- If the machine's total memory cannot be read, `auto` memory stays unset (`localci config` shows `unknown`) and localci runs one check at a time. With `capacity.gate: on`, unknown is never treated as unlimited; with `off` the capacity is used as configured. A memory you set by hand is used as given.
- `capacity.reserve`, `capacity.max_load` and `capacity.gate` are new. `gate: off` is how localci behaved before them; the default, `gate: warn`, only logs what would have waited. No setting was removed or renamed, and a config file written before them loads unchanged.
- `capacity.check_slots` and `capacity.job_slots` are informative today: `localci doctor` and the settings page show them, and they do not limit what runs.
