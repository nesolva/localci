# Leases: a place in the machine's line for any command

```bash
localci lease --cpus 4 --mem 8GiB -- npm test
```

`lease` waits until what you asked for fits the machine, runs the command and gives it back when the command ends. It
needs no `localci serve`. It counts what every localci of your user has reserved on the machine (other leases,
`serve`, workers) and waits in one first-in, first-out line with them.

While it waits, it says why and who holds the machine:

```text
localci lease: waiting: needs 8.0 GiB, localci holds 8.0 GiB of the 14.0 GiB it may use
localci lease: held by npm (pid 4211): 4 CPUs, 8 GiB of memory
```

The `--` is required. Everything after it is the command and its arguments, started as they are, with no shell.

| Flag | Default | Meaning |
|---|---|---|
| `--cpus` | `1` | CPUs the command needs |
| `--mem` | `0` | memory it needs, such as `2GiB` |
| `--docker-mem` | `0` | memory of the Docker VM its containers need |
| `--label` | the command's name | what others see while they wait behind it |
| `--timeout` | `0` (none) | give up waiting after this long; it does not limit the command |
| `--config` | | [config file](config.md) to take the capacity settings from |

## What a lease is, and is not

- **It reserves only what you say.** It does not measure the command or limit it. While it runs, others count the whole
  reservation as memory still to be used, so ask for what the command needs, not more.
- **It always waits**, whatever `capacity.gate` is. The other [capacity settings](config.md) apply: `cpus`, `memory`,
  `reserve` and `max_load`, and so does a machine that is short of memory or swapping.
- **localci's own runs wait for leases only with `capacity.gate: on`.** With `warn`, the default, `serve` and workers
  log what they would have held back and start anyway. A lease still counts what they hold, so it can wait for as long as
  they keep the machine full. With `off` they neither write what they hold nor read what others do, so a
  lease does not see them.
- A request larger than the machine runs alone, when nothing else holds anything.

## Exit codes

| Code | Meaning |
|---|---|
| the command's | the command ran |
| `2` | wrong usage or configuration |
| `3` | cannot reserve: nothing was run |
| `4` | `--timeout` passed while waiting: nothing was run |
| `126`, `127` | the command cannot be run, or is not found |
| `128+n` | signal `n` ended the command (or the wait) |

An interrupt, a termination or a hang-up that ends the command ends `lease` by the same signal.

## Signals, the terminal and what is left behind

- The command runs in a process group of its own. `lease` passes it the interrupt, termination, hang-up, quit and user
  signals it receives.
- When the input and the output of `lease` are both your terminal, the command gets the terminal, and Ctrl-Z does
  nothing. When the output is piped or redirected, the command cannot read from the terminal: input that
  was the terminal is empty for it.
- **Processes the command leaves running are not stopped** and nothing stays reserved for them.
- **Killing `lease` with `kill -9` frees the reservation but does not stop the command**, which goes on with nothing
  reserved for it.

## A lease inside a lease

The command gets `LOCALCI_LEASE`, which names the reservation it runs inside.

## A lease inside a run

What a run starts gets `LOCALCI_LEASE` too, naming what the run itself holds: a suite's prepare, seed, database, list,
service and test commands, the exploring agent, and the steps of a check that runs on the host. So a `lease` or a
`localci serve` in any of them works as inside a lease, below, instead of waiting for its own run.

- A check whose steps run in a container gets nothing: a container cannot see what the machine has reserved.
- With `capacity.gate: off`, or when the reservation cannot be written, the variable is not set by localci. With `warn` a
  run waits a tenth of a second at most for another localci that is busy with the shared account, then starts without it.
- When it is set, it replaces a `LOCALCI_LEASE` written in the suite's or the check's `env`.
- A `serve` started there is cut to the CPUs and memory the run holds, which can be as little as one shard or one check.
- It names the run's reservation only while the run holds it. A process that outlives the run, or the preparation it was
  started in, is refused (exit 3).
- Shards that run on a worker get nothing. A `lease --mem` there can wait for the memory of its own shard.

In all of them:

- A `lease` inside it takes nothing more, whatever it asks for: waiting for what the outer one holds would never end.
- A `localci serve` or worker started inside it does not join the line. It works within the reservation's CPUs and
  memory. Stop it before the reservation ends: what it does afterwards is reserved by nobody.
- When the reservation it names is no longer held, `lease`, `serve` and `worker` refuse to start (exit 3). Unset the variable
  to run outside a lease.

## What not to wrap

A lease around something that waits for localci can wait for itself:

- `localci lease -- localci run --wait`: the run is done by `serve`, which may be waiting for your lease.

## Who holds the machine

`localci queue` and `localci status` list, after the server's own runs, what every other localci of your user holds or
waits for, on lines that start with `other localci`.

## The shared account, and its limits

What is reserved is written in a directory of your user's cache directory, `localci/machine`; `LOCALCI_MACHINE_DIR`
names another one, which is made private to your user. It has to be the same for everything that shares the machine, and
on a local disk: several machines that use one home directory would count each other's reservations. Each reservation is
a file that its owner keeps locked, so nothing is left behind when a process ends, however it ends.

- **A worker reserves the memory of the shard it runs, not its CPUs.**
- **A localci that cannot write there starts one thing at a time, and only while it sees no other holding anything.**
  The others do not see what it started. (This is with `capacity.gate: on`; `lease` refuses with exit 3, and `warn`
  starts as always.)
- **Removing the directory while localci runs** is repaired within a few seconds. Until then two of them can start work
  that does not fit together, and a `lease` or a `serve` inside a run can be refused.
- **A localci that is suspended** keeps its reservation, or its place in line with everyone behind it waiting. Suspended
  at the instant it writes to the account, it keeps the others from using it until it goes on or ends.
- **A directory that does not answer**, as on a network disk that is gone, holds up every localci that reads it,
  `localci queue` included.
- **Two versions side by side:** an entry that one of them cannot read counts as the whole machine until it is gone.
