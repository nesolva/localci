# Model checks

TLA+ models of two protocols of localci: the scheduler with a live reading of the machine (`SchedLive.tla`) and the shard
handed to a worker on another machine (`WorkerShard.tla`). A model checker tries every order of what the actors can do,
within small bounds, and shows the shortest order that breaks a promise.

## Run them

You need Java and `tla2tools.jar` (checked with release 1.7.4, TLC 2.19). Nothing is downloaded for you.

```bash
TLA_JAR=/path/to/tla2tools.jar make model
```

`make model` runs the configs marked `quick`. `make model-nightly` runs all of them, including the two that take minutes
(`SchedLiveShrink`, `SchedLiveServed`; millions of states). Nothing else runs the models: not `make test`, `make check`,
`make ci` or CI.

| Variable | Default | What it does |
| --- | --- | --- |
| `TLA_JAR` | none, required | Path to `tla2tools.jar` |
| `TLC_WORKERS` | `2` | TLC worker threads |
| `TLC_HEAP` | `2g` | Java heap |
| `MODEL_EXPECTED` | `specs/expected.txt` | Another expectations file |

`expected.txt` has one line per config, `<config> <module> pass|fail:<promise> quick|nightly`, and a run is checked
against it. A `Broken` config removes one rule from the model and must break that rule's promise: if it starts to pass,
or breaks another promise, the model no longer proves anything and the run fails. A config that is not listed does not
run.

`scripts/model.sh` exits 0 when every config ended as its line says, 1 when one did not (a parse error and a run that did
not finish included) and 2 when it cannot run. Through `make`, both failures show as `make`'s own exit 2.

To run them every night, schedule it on your own machine; the script installs nothing. For example, as a crontab line:

```
0 3 * * * cd "$HOME/localci" && TLA_JAR="$HOME/tla/tla2tools.jar" make model-nightly > "$HOME/model-nightly.log" 2>&1
```

To read the order that breaks a promise, run that config by hand from this folder, with a temporary folder for TLC's
state:

```bash
java -Xmx2g -cp "$TLA_JAR" tlc2.TLC -workers 2 -metadir "$(mktemp -d)" -config SchedLiveFindingShrink.cfg SchedLive.tla
```

## Scheduler with a live reading (`SchedLive.tla`)

Compared with the code at b5be221.

Shared state: the scheduler's line and grants, the last reading of the machine and what each grant has reported
(`internal/sched/sched.go`, `live.go`). Actors: callers (`AdmitGrant`, `Release`, cancel), the loop, a reading made
without the lock (`refresh`, `beginRead`), running work that reports its memory (`Grant.Observe`) and other programs on
the machine. A bad order admits work that does not fit (the machine swaps) or leaves a request waiting for ever. Memory
only; CPUs, Docker, the gate's signals and `warn` are left out.

| Promise | Verdict | Bounds, shortest order or why |
| --- | --- | --- |
| S1. What localci holds never passes the RAM less the reserve | held | 2 requests, trees grow and shrink, readings may fail: 4,652,188 states (`SchedLiveShrink.cfg`). Broken without the ceiling in 18 steps (`…BrokenCeiling`) |
| S2. A request starts only if it, all running work at full cost and foreign memory fit, with the reserve free: **trees only grow** | held | 2 requests: 440,188 states (`SchedLive.cfg`). Broken in 18 steps when an observation counts at the end of a reading (`…BrokenPending`), in 10 when reserved and unused memory is not held back (`…BrokenUnused`) |
| S2 with **trees that shrink**, as real ones do | **broken** | 19 steps (`SchedLiveFindingShrink.cfg`): a grant reports 1 unit → frees it → a reading begins before its next sample (`beginRead` keeps the old figure as pending) → the probe sees that memory free → the reading credits it as used → the next request is admitted with it counted twice. Bounded by what a tree frees between two samples (about 1 s) |
| S3. After a failed reading work starts one at a time | held | same runs as S1 and S2. Broken in 9 steps when a failed reading limits nothing (`…BrokenFailed`) |
| S4. A request larger than the machine runs alone | held | 3 requests, one of them with no memory cost: 17,944 states (`SchedLiveAlone.cfg`). Broken in 9 steps without the rule (`…BrokenAlone`): the request without memory joins it. With memory costs only, the ceiling alone gives S4 |
| S5. Once foreign load is gone, whoever waits starts or gives up, whatever its size | held, under one assumption | 3 requests (one oversized), foreign load up to 3 of 4 units, readings may fail: 251,016 states (`SchedLiveServed.cfg`). Assumed: a pump is not for ever too late for its own reading (a reading takes milliseconds and lives 2 s). Broken without the loop in 10 steps (`…BrokenLoop`: the reading goes stale before the dispatch, and nobody looks again). Broken in 20 steps when any request that fits may start (`…BrokenBackfill`: a later request overtakes the head for ever; the model's backfill picks any that fits, so this shows that order matters, not how a real backfill would starve) |

Two choices of the model matter for S5: a reading may go stale at any step, and foreign load must be able to make someone
wait (`MaxForeign` is 3 in the two S5 configs).

## Shard handed to a worker on another machine (`WorkerShard.tla`)

Compared with the code at b5be221.

Shared state: the hub's queue, active assignments and their outcome, the shard's sink, the worker's running shards and
its shard database (`internal/server/workerhub.go`, `workerio.go`, `internal/suite/remote.go`, `remote_worker.go`,
`internal/worker/worker.go`). Actors: the run (`runRemoteShard`), the hub (`RunShard`, `claim`, `heartbeat`, `finish`),
the worker's claim loop, heartbeat loop and uploads, and the network. A bad order counts a test twice, loses one, ends a
run as an infrastructure failure, or never ends it. The two broken promises were read in the code and not reproduced.

| Promise | Verdict | Bounds, shortest order or why |
| --- | --- | --- |
| A test's result is counted from one execution only | held | 2 workers of capacity 2, 1 shard, 1 test, 2 generations, one loss, cancel: 94,910 states (`WorkerShard.cfg`). Broken in 21 steps when the run decides before the sink is closed (`…BrokenCountedTwice`) |
| A shard that ends with results has one for every test | held | same. Broken in 6 steps when a lost worker's unreported tests are not run again (`…BrokenUnreported`) |
| Results are not kept from a command nobody saw end | held | same. Broken in 14 steps (`…BrokenExitUnknown`) |
| An end the worker was told was taken is the one the shard used | held | same. Broken in 24 steps without the compare-and-swap on the outcome (`…BrokenLateEnd`) |
| A shard back from workers runs within the run's own slots | held, small bounds | 2 shards, 1 worker, 1 generation, no loss: 670 states (`WorkerShardSlots.cfg`). Broken in 13 steps (`…BrokenSlots`). With 2 generations and the liveness property the search passed 7.7 million states and was stopped |
| Losing a worker does not end the run as an infrastructure failure | **broken** | 23 steps (`WorkerShardBrokenSameWorkerEnv.cfg`): a worker claims a shard → goes silent longer than the hub waits, its process alive → the hub requeues the shard as the next generation → the worker is back and its claim loop takes it before its heartbeat has stopped the old one → the new one clones the shard database, whose name has no generation, and `createdb` fails → the worker reports the error → the run ends failed, nothing is requeued. Needs a worker of capacity 2 or more and a suite with one database per shard (not tenant) |
| Every shard ends in a verdict | **broken** for a stopped worker | 21 steps (`WorkerShardBrokenFrozenUpload.cfg`): the worker starts sending artifacts → its process stops while its kernel keeps the connection open → the hub gives the worker up → `sink.close()` waits for the sink's mutex, which the upload holds while it reads the request body; the server sets no read deadline and `close` takes no context. The run never ends, cancel and the run's timeout included. The model's shortest order goes through cancel; the lost-worker path reaches the same `close`. With a worker whose machine is gone, the connection's keepalive ends the read after a while; that case holds (`WorkerShard.cfg`, where broken connections fail) |
| With both fixes (a database per generation, the upload read outside the mutex), all of the above | held | a stopped worker allowed: 85,908 states (`WorkerShardFixed.cfg`) |

## Not modelled

- The gate's hysteresis, `warn`, CPUs and Docker in the scheduler: one lock, no second actor in more than one step; the
  tests with the fake machine cover them.
- A worker that crashes: the model assumes its shard database stays behind. Not checked in the code.
