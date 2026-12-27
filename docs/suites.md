# Suites

A suite is one e2e run: which repositories it tests, how to prepare them, what to start for every shard, and the test
command. Suites live under `suites:` in `~/.config/localci/config.yaml`. The names are lowercase letters, digits and
`-`; `checks` is reserved. [`examples/`](../examples) has complete ones.

The smallest useful suite needs a repository and a test command:

```yaml
version: 1
repos:
  - name: acme/todo          # the owner/name of the checkout's `origin` remote, or map it with `path`
    checks: false            # no workflow checks, suites only
suites:
  todo:
    repos: [acme/todo]
    test:
      repo: acme/todo
      run: npx playwright test
      env:
        PORT: '{{port "web"}}'   # a port of this shard's own; the Playwright config must read it
    shards: auto
```

A repository that has no `origin` (or whose `origin` does not name it) is mapped to its checkout with `path`:

```yaml
repos:
  - name: acme/todo
    path: ~/code/todo   # the checkout; `localci run` from it tests it as acme/todo
    checks: false       # nothing on GitHub to poll
```

`localci run` finds the repository by the checkout's top-level directory: when it equals a `path`, that entry's `name` is
the repository, whatever `origin` says. Runs clone the repository from that directory instead of GitHub, so keep it for
repositories without pull requests on GitHub, and set `checks: false` (a repository with `path` and `checks: false` is
never polled). `localci doctor` lists each `path` and whether it is a git checkout.

| Key | Meaning |
|---|---|
| `repos` | Repositories the suite tests (required). `localci run` from a checkout tests that working tree, uncommitted tracked changes included; the other repositories use the same branch if it has an open pull request, else their default branch. |
| `trigger` | `push: true` runs it for every new head of a pull request; `label: <name>` when the pull request has that label. |
| `prepare` | Commands run once per run in a warm workspace: `repo`, `run`, `cache_key` (files whose content decides when to run again) and `keep` (paths that survive the next checkout, such as `node_modules`). `cache_key` needs `keep`: the checkout removes what a step built unless it is kept, so a step with a key and no `keep` runs on every run. `localci doctor` lists such steps, and `localci show` says beside each step of a run whether it ran and why (`no cache_key`, `no keep`, `key changed` or `kept output missing`). |
| `database` | Optional. Every shard gets a database cloned from a template. `driver: postgres` (with `url`, the connection URL the seed and the stack use, and optionally `container` and `user` to run the Postgres tools inside a running container) or `driver: command` (with `create`, `drop`, `snapshot`). `template.seed` fills the template and `template.key` lists the files that make it rebuild. |
| `stack` | Optional. Processes started for every shard: `name`, `repo`, `run`, `env`, and `ready` (`http`, `tcp` or `log`, with a `timeout`). |
| `test` | `repo`, `run` (the command for one shard), `env`, and `list` (how to list tests: NDJSON `{test,file,title,line}`; default: `node_modules/.bin/localci-playwright list` of the test repository when it is installed there, else `npx --no-install --offline localci-playwright list`; for pytest `python -m localci_pytest list`). |
| `shards` | A number, or `auto` (from the machine's capacity, see [how many shards](#how-many-shards)). Tests are split by measured duration; a suite with fewer tests than shards leaves some shards empty. |
| `max_shards` | Optional: the most shards a run of this suite may have; `0` or absent is no limit. See [limits and modes](#limits-and-modes). |
| `mode` | Optional: `fast` (default) or `slow`; `localci run --mode` wins. See [limits and modes](#limits-and-modes). |
| `cost` | Optional: what one shard needs, `cpus`, `memory` and `docker_memory`; see [how many shards](#how-many-shards). |
| `isolation` | `isolated` (default), `shared-db`, `tenant` or `auto`; see [isolation levels](isolation.md). |
| `timeout` | Longest a run may take, such as `10m`; 60 minutes when not set, `0` turns it off. Time spent queued behind other runs does not count. A run it stops ends failed with `timed out after <d>`, and `wait` exits 4. |
| `exclusive` | `true` stops other work while the suite runs. |
| `coverage` | Optional. How a stack service reports which of its files a test ran; see [coverage](#coverage). |

## How a run ends

A run fails when a test fails, and also when a shard's test command ends badly with no failed test to explain it: it
exits with a code that is not 0, or its report ends `failed`. A global teardown that throws and a coverage threshold
that is not reached are the usual reasons. The run's reason names the shard: `shard 1: no test failed, but the test
command exited with code 1`.

A failed test explains a bad end by itself, so a test that fails in its shard and passes alone does not fail the run.
Reruns of failed tests are not checked: a threshold meant for the whole suite does not fit a few tests alone.

## How many shards

With `shards: auto` a run gets as many shards as the machine can feed: as many as fit its CPUs, its memory and the
memory of the Docker VM, and never more than the tests. With `capacity.gate: on` (see [config](config.md)) memory counts
as it is when the count is made, not as the machine's size: what is free, less `capacity.reserve` and what localci's
running work has reserved and not used yet, and never more than `capacity.memory` less what that work holds. The Docker
VM counts the same way, and never more than `capacity.docker_memory`. So next to other work that holds the memory a run
plans fewer shards instead of waiting for that work to end; CPUs count whole, so a run may still wait for those. With
less than one shard free the run plans one shard, which waits.

What a shard needs is what the shards of the suite's last whole run that passed used. Memory is the largest shard's,
at its highest. CPU is the average of the shards, each over its busiest 20 seconds, so neither the burst in which a
test command starts nor one shard with more work leaves the machine idle; 1.1 CPUs count as 1.1. A run of some of the
tests (a filter, `localci watch`, `--affected`), a cancelled run, one that failed and the reruns do not change it.
When no whole run has passed yet, the last one that failed says it. Before that, the suite's `cost:` or one CPU a
shard does, with the memory that any run measured.

The `run.planned` event says what held the count down in `limited_by`: `cpu`, `memory`, `docker`, `tests`, or
`max_shards` or `slow` when a [limit or the mode](#limits-and-modes) did. When the machine's memory cannot be read, a
run plans one shard at a time. With `capacity.gate: warn` or `off` the count follows the capacity you configured
instead of the machine as it is now.

With [tenant isolation](isolation.md) the shards share one stack, so it is paid once. localci measures it apart from
the shards, and a run needs the stack plus one lane (a shard's test process) per shard, in CPUs and in memory: the CPUs
hold as many lanes as fit in what the stack leaves. A lane counts as at least 0.25 CPU; a shard with a stack of its own
counts as at least one CPU. `localci show` prints what the stack used on its own line. Until the suite has a run
measured this way, half of a shard's memory is taken for the stack and every shard for all of its CPUs.

A fixed `shards: N` is never changed, however little is free: the run waits until N shards fit, and `localci queue` says
what it waits for. A number the machine cannot offer while other programs hold its memory keeps the run waiting until
they give it back, and the work queued behind it waits too.

### Lanes

The test command does not get all of its shard's tests at once. It runs once per **batch**, about a minute of tests by
their durations, and a shard that finishes early takes the next one. Every batch of a shard uses the same database, so
**your test command's global setup must be safe to run again** on a database it has already set up.

With `shards: auto` and `capacity.gate: on`, the number of these test processes, called **lanes**, also moves while the
run runs:

- The run starts with one lane per planned shard, as many of them as are granted when it starts; one lane is enough to
  start.
- While tests are left to hand out it adds a lane when the machine has room and nothing else is waiting: at most one
  every 15 seconds, and never more than the whole machine can take or than there are tests.
- While the machine is over a limit (load, swapping or memory pressure, see [config](config.md)), a lane stops at the
  end of its batch and gives its room back. No test is stopped, and the last lane always stays.
- Each new lane has its own number and its own environment: its database, and its stack unless [tenant
  isolation](isolation.md) shares one. A lane that cannot start fails the run only when no other lane is open or
  starting. After one that did not start, the next tries are further and further apart, up to four minutes, until one
  does.

`localci show` lists a shard per lane, and the `lanes.changed` event says how many there are.

The number stays as planned with a fixed `shards: N`, with `capacity.gate: warn` or `off` (in `warn` the log says
`would have retired a lane` where `on` would have), when some shards run on workers, for an `exclusive` suite, and under
`shared-db`, where each shard's tests are chosen together and run in one command.

### Limits and modes

A run can be capped, or asked to leave most of the machine alone, without editing the suite.

- **Limits.** `capacity.max_shards` in the configuration, `max_shards` in a suite and `localci run --max-shards N` each
  cap the shards of a run, workers' included; the lowest one that is set wins, and `0` or none is no limit. A fixed
  `shards: 16` under a limit of 6 plans 6, and `run.planned` says `limited_by: max_shards`. Where the number of lanes
  moves, the limit is also the most lanes the run may have.
- **`--mode fast`** (the default) plans what the machine can take now and, where lanes move, raises them up to the limit.
- **`--mode slow`** is for working on the machine while the run goes: one lane to start, never more than a quarter of the
  CPUs (at least one) or than a lower limit, and its stack and test processes run at low priority (niceness 10). It
  trades time for room: the run takes longer. Checks ignore the mode. Any other value is refused with exit code 2.

`localci show` prints the mode and the limit of a run. A run that has neither says nothing.

A suite has no measured cost on its first run, so localci assumes one CPU and 1.5 GiB per shard. Say better with `cost`;
it counts until the suite has runs of its own, and from then on what was measured wins:

```yaml
suites:
  e2e:
    cost: {cpus: 1.5, memory: 2GiB, docker_memory: 1GiB}
```

| Key | |
|---|---|
| `cpus` | CPUs one shard uses, fractions allowed (`1.5`). |
| `memory` | Memory one shard uses, such as `2GiB`. |
| `docker_memory` | Memory one shard asks of the Docker VM. It always wins over what localci would assume. Without it, a suite with a `stack` asks as much as a shard's `memory`, and a suite without a `stack` asks for none. `0` asks for none. |

A `cost` with an unknown key, or a value that is not a number or a size, is refused when the suite is read, and the
message names the key.

## Coverage

localci stores, per test, which files it reached the last time that was measured. `localci run --affected` chooses
tests from it, and `localci map` shows it. It comes from two places, which add up:

- **The runner's `coverage` event** (see [the report protocol](protocol.md)). The Playwright package sends it for the
  browser code a test ran; nothing is needed here.
- **The suite's `coverage` backends**, for services of its `stack`:

```yaml
    coverage:
      - stack: api                 # a service of this suite's stack
        reset: curl -s -X POST 'localhost:{{port "api"}}/__coverage/reset'        # before every test
        dump: curl -s 'localhost:{{port "api"}}/__coverage' > "$LOCALCI_COVERAGE_FILE"   # after every test
        format: lcov               # files, lcov, jacoco-xml or v8
```

`dump` and `format` are required. The dump leaves its report in `$LOCALCI_COVERAGE_FILE`, or prints it.

Only a test that passed teaches anything, and a run of a pull request from a fork teaches nothing. A run on the default
branch replaces what was stored for a test; any other run only adds to it. A test whose files cannot all be placed in
the suite's repositories teaches nothing, and a run on the default branch drops what was stored for it. `--affected`
always runs a test that has no coverage.

A script written inside the HTML of a page belongs to no file localci can name, so a test that opens such a page is one
without coverage and always runs. Scripts loaded from files of the repository, or bundled with a source map, are placed.

Tests run on [workers](workers.md): coverage the runner reports is counted when it names files relative to a
repository (an absolute path in the worker's checkout cannot be placed). Backends are collected on the server's
machine only, so in a suite with `coverage` backends a test run on a worker is not measured, and a run on the default
branch drops what was stored for it.

`localci map [--suite s] (--file <path>... | --test <id>...) [--json]` reads the stored map and runs nothing. Paths are
relative to the repository; in a suite of several repositories `owner/name:path` names one of them, and a bare path matches that path in any of them. The tests it counts
as without coverage are those that stored runs of the suite have seen, a renamed or deleted one included until those
runs are pruned.

## Watch

`localci watch` runs the affected tests every time you save. Leave it open in a second terminal, inside the checkout:

```bash
localci watch                        # the only suite, or --suite <name>
localci watch --grep cart            # only tests whose file and title match
localci watch tests/cart.spec.ts     # only these files
localci watch --all --grep cart      # every test of the filter, affected or not
localci watch --mode slow            # leave the machine to you; --max-shards n works too
```

```
watching /work/shop · Ctrl-C stops
16:08:51 #14 started
16:09:02 #14 passed 3/3 · 11s
16:09:28 #15 started
16:09:40 #15 failed 1/3 · 12s · localci show 15
  tests/cart.spec.ts:21 updates the total: expected "$30.00", received "$20.00"
```

- It starts with a run of the tree as it is, and then one per save. It waits until the files hold still, so a
  formatter or a branch switch is one run, and saving a file without a change is none.
- A save while its run is going replaces that run: only the newest state matters.
- It runs what everything the branch and the working tree changed can affect, as `localci run --affected` does, not only
  what the last save did. It needs [coverage](#coverage) for that: without it every test runs, and it says so once.
  Until then `--grep` or a file keeps the loop short.
- Its runs go ahead of the ones that wait in the suite's queue, and they raise no notification.
- A new file counts once git knows it (`git add`); until then it says that the file is left out.
- Ctrl-C ends it and stops the run that is going. It waits for a server that restarts.

## The order of the queue

A suite has one run at a time. A run of only what failed (`--failed`), a run of `localci watch` and a run with `--first`
go ahead of the runs that wait, never of the one that runs, and no run is passed more than three times. The order is
within one suite: runs of different suites share the machine as before.

## The environment of a run

A run gets the server's environment: that of the `localci serve` process (the service's, when it was installed with
`localci service install`), not the environment of the shell that ran `localci run`. A service starts with what its
manager gives it, which is not your interactive shell's. The result is the same whether you start a run from the CLI,
from a pull request or from the dashboard, and a variable you `export` before `localci run` does not reach the tests.

To give the tests a value, put it in the suite's `env:` under `test` (as in the example above); a `stack` entry has its
own `env` for the processes it starts. Run options will be another way once they ship.

## Templates

Inside `env`, `run`, `ready` and database commands:

| Template | Value |
|---|---|
| `{{port "name"}}` | a free port, the same wherever the same name is used in one shard |
| `{{db.url}}` | this shard's database (a connection URL for Postgres, the file for the `command` driver). In a shell command, quote it (`'{{db.url}}'`): on macOS the file is under `Application Support`, which has a space |
| `{{template}}`, `{{name}}` | in the `command` driver's `create`, `drop` and `snapshot`: the template and the database being made or dropped |

`database.template.seed` and `database.url` belong to the run, not to a shard: `{{port}}` is refused there when the
configuration loads. In the seed, `{{db.url}}` is the template being filled; `database.url` cannot use it.

## In your Playwright project

- Wrap the config: `export default withLocalci(defineConfig({ ... }))` with `withLocalci` from
  `@nesolva/localci-playwright`, and import `test` and `expect` from that package in the specs.
- Read the port from the environment (`process.env.PORT`) in `baseURL` and in `webServer`, and set
  `reuseExistingServer: false` so a shard never talks to someone else's server.
- `@playwright/test` must be a devDependency too (the sample pins `1.64.0`; the package needs 1.49 or newer).

## In your pytest project

For an HTTP API suite, or any pytest suite: `pip install localci-pytest` (Python 3.9 or newer, pytest 7 or newer),
then point `test` at pytest and at the plugin's listing:

```yaml
    test:
      repo: acme/orders
      run: .venv/bin/python -m pytest -p localci_pytest
      list: .venv/bin/python -m localci_pytest list
      env:
        ORDERS_URL: 'http://127.0.0.1:{{port "orders"}}'   # the service under test, started by `stack`
```

- `list` runs without the suite's `env`: read the service URLs when a test runs, not when it is collected.
- Put `pytest.ini` (or `pyproject.toml`) at the repository's root. A test's `file` is relative to pytest's rootdir, and
  file filters and `--affected` read it as relative to the repository.
- [`examples/pytest-api`](../examples/pytest-api) is a complete suite; [the plugin](protocol.md#pytest-plugin) lists what it reports.
