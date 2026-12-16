# MachineState: one capacity, several processes

A TLA+ model of how the localci processes on one machine share a capacity through lock files: a guard, a line of
tickets, reservations, nesting and crashes. It is `MachineState.tla`, with one config for the design and one per way
to break it. It checks the **design**, not the code; the code is `internal/machine/state` and its callers
(`internal/sched/shared.go`, `cmd/localci/lease.go`).

Compared with the code at `0a0d554` (2026-12-15). The differences found are under [Where the code differs](#where-the-code-differs).

## Run

Java and `tla2tools.jar` (checked with release 1.7.4, TLC 2.19; nothing is downloaded for you). Keep the jar and the
state directory outside the repository. From this folder:

```bash
java -Xmx2g -cp "$TLA_JAR" tlc2.TLC -workers 2 -metadir "$(mktemp -d)" -config MachineState.cfg MachineState.tla
```

`MachineState.cfg` must end with "No error has been found". Each `MachineStateBroken*.cfg`, and each `Open` one marked
"violated" below, must end with a violation named in its first lines (TLC does not name a violated liveness property,
so each of those files lists only one).

To check all of them at once:

```bash
TLA_JAR=/path/to/tla2tools.jar scripts/model-machine-state.sh
```

`expected-machine-state.txt` has one line per config, `<config> <module> pass|fail:<promise>`: what each must end with.
The script runs them (about half a minute) and exits 0 only when every one ended as its line says, 1 when one did not,
2 when it cannot run. Nothing else runs these models: not `make test`, `make check` or CI.

## What each action stands for

| Action | Stands for |
|---|---|
| `TakeTicket` | `Queue`: under the guard, take the number after the highest there is, create `t-<n>`, lock it |
| `CreateTicket`, `LockTicket` | the second half of joining when it is split (switches only) |
| `CheckAndWrite` | under one hold of the guard (`Begin` … `End`): am I the lowest live ticket, does my cost fit, `Reserve` (create and lock `r-<id>`), drop my ticket. Includes the write failing |
| `Look`, `Write` | the same, split in two because there is no guard |
| `DropTicket` | `Release` of the ticket after the guard is let go (switch only) |
| `RemoveDead` | `View`: an entry whose lock can be taken is removed, under the guard |
| `Judge`, `Strike` | the same in two steps without the guard (switch only) |
| `Release`, `Unlink` | `Release`: unlink and close (in two steps under a switch) |
| `Rewrite`, `Relock` | `Update`: the owner updates what it observed by replacing its file (switch only; the code writes in place) |
| `Spawn`, `NestedEnter`, `NestedExit` | run a command inside a reservation; a nested lease or server looks its id up under the guard (`LOCALCI_LEASE`), works inside it, ends |
| `Crash` | the process is killed at any step; the system drops its locks, its files stay |
| `Corrupt` | the content of a live reservation becomes unreadable |

## Promises and how each was seen to fail

| Promise | Check | Switch | Config |
|---|---|---|---|
| P1 live reservations never exceed the capacity | `SumFits` | `NoGuard` | `MachineStateBroken.cfg` |
| P2 every waiting request that fits the machine is admitted some day | `AllAdmitted` (liveness) | `IgnoreTickets` | `…BrokenTickets` |
| P3 what a dead owner left is freed, nothing live is freed | `NothingLiveFreed`, `DeadFreed` (liveness) | `LockOutsideGuard` | `…BrokenLock` |
| P4 the lowest live ticket goes first; a big request is not starved | `LowestFirst`, `BigNotStarved` (liveness) | `Backfill` | `…BrokenFifo`, `…BrokenFifoOrder` |
| P5 a corrupt entry counts as reserved and is not removed while locked | `CorruptCounts`, `CorruptKept` | `IgnoreCorrupt`, `DeleteLockedCorrupt` | `…BrokenCorrupt`, `…BrokenCorruptDelete` |
| P6 nesting never deadlocks; a dead id is refused | `NestedProgress` (liveness), `DeadIdRefused` | `NoNesting`, `AcceptDeadId` | `…BrokenNesting`, `…BrokenDeadId` |
| P7 nothing starts without a reservation | `StartsReserved` | `IgnoreWriteFail` | `…BrokenWriteFail` |

Seen to fail only outside these configs: `DeadFreed`, with the removal of dead reservations deleted from `RemoveDead`.
Not seen to fail: "a nested process takes nothing new" (P6). It is true by construction (`NestedEnter` writes no
file) and has no check.

## Choices the design leaves open

The good config takes the choice in the first column. Each other choice has its own config (`MachineStateOpen*.cfg`).
The last column is what the code does.

| Good config | The other choice | Config | Result | The code |
|---|---|---|---|---|
| a ticket is numbered and created in one hold | number read first, file created later (creating an existing name fails) | `…OpenNumber` | holds (safety only, 2 requests each) | the first: number and file in one hold |
| the ticket goes in the same hold as the reservation is written | removed later | `…OpenTicketLater` | holds | the first when a request is admitted; a request that gives up or is cancelled removes its ticket without the guard (it looks like a crash) |
| release is one step | unlock, then unlink, with unique ids | `…OpenUnlockFirst` | holds | unlink, then close: neither order the model tries, and safe in both |
| dead entries are removed under the guard | judged, then unlinked, without it, with unique ids | `…OpenRemoveUnguarded` | holds | the first |
| each process has an id no other ever gets | lowest free number | `…OpenReusedIds` | `DeadIdRefused` violated | the first: the id is the process number and 64 random bits |
| | the same, with release in two steps | `…OpenUnlockFirstReused` | `NothingLiveFreed` violated | not applicable |
| | the same, with removal in two steps | `…OpenRemoveUnguardedReused` | `NothingLiveFreed` violated | not applicable |
| an owner's update never leaves its path unlocked | new file renamed into place, locked afterwards | `…OpenRename` | `NothingLiveFreed` violated | the first: written in place, under the guard |
| a corrupt entry counts as the whole machine | it counts as 1 unit | `…OpenCorruptOne` | `CorruptCounts` violated (and `SumFits`) | the first |

## Bounds

- Three processes `a`, `b`, `c` asking for 1, 2 and 1 units of a capacity of 2, each as often as it likes.
- `a` may run one nested process `k` per reservation (1 unit, used only when nesting is off).
- At most 1 crash, 1 failed write and 1 corruption per behaviour.
- Ticket numbers are renumbered to 1..n after a removal (only their order matters; the code does not renumber, and
  gives the number after the highest, so a freed top number is given again: the order is the same). Not in the
  configs that hold a number or an unlocked file outside the guard: those bound the number of requests instead.
- Weak fairness on the steps a live process takes by itself; none on starting a request, spawning, crashing or
  corrupting. No symmetry, state constraint or view.

## What the model assumes

These are not checked here. Code that does otherwise is outside what the model says.

- A hold of the guard is one step. So **every** read of the directory or test of a lock happens under the guard,
  including the nested process's check of its id and any command that only lists the line. A test of a lock takes the
  lock for a moment: two unguarded tests of one dead file can make it look alive to one of them.
- A crash inside a hold leaves only files whose locks are free.
- One read of the directory sees one instant.
- A kill drops the process's locks at once; the lock is not inherited by its children (the code opens its files
  close-on-exec, so a command it starts does not keep them).
- A refused request ends: it does not try again.
- Every live holder releases some day (fairness on `Release`). The liveness promises rest on it.
- A process keeps its id from one request to the next; no other process ever gets it.

## What it leaves out

- Time: how many seconds until a dead owner is freed, timeouts, polling intervals. A wait that gives up removes its
  ticket, which looks like a crash followed by the removal.
- The measured signals and thresholds that decide whether a cost fits; here it only has to fit what is left.
- Requests larger than the machine, and exclusive requests.
- Corrupt tickets, files that cannot be opened at all, a directory that cannot be listed.
- The work a killed owner's child keeps doing: it is not counted, by design, so `SumFits` sums reservations of live
  owners, not work.
- How much the nested processes inside one reservation use between them.

## Where the code differs

Found when the model was compared with the code. None is a bug in the code that the model shows; they are what the
model does not say.

- **One number, not three.** A reservation holds CPUs, memory and Docker memory, and may be `alone`; the model has one
  number and no alone flag. Each dimension is summed the same way, so the argument is the same, but the sum is not
  checked per dimension.
- **Corrupt entries are wider.** The code counts as corrupt an entry that is not a regular file, cannot be read, is
  larger than its limit, has a field unknown or missing, or is a ticket whose name gives no place. All of them count
  as the whole machine and are removed once their lock is free. The model has one kind (`Corrupt`), on a reservation.
  A corrupt ticket does not hold a place in line: it counts as a holder of the whole machine until its owner goes.
- **A corrupt reservation is refused as an id.** `NestedEnter` accepts the id of any live reservation; the code also
  refuses one it cannot read. That is the safe side: a nested command is refused, never admitted on nothing.
- **Update puts a removed file back.** When an owner finds its own file gone (the directory was cleaned from under
  it), the code creates it again under the guard. The model has no one remove a live file.
- **A failed update leaves a partial write.** When a write fails on a reservation that exists, the file may be left
  cut short and held: it then counts as the whole machine until the next update or release. The model's failed write
  happens before the reservation exists. The safe direction again: more is counted, never less.
- **P7 is for the strict gate only.** In the mode that only warns, work is admitted when the reservation could not be
  written within a grace period; the reservation is written when the guard is free. `StartsReserved` is the promise of
  the strict mode and of `localci lease`, which refuses to run a command whose reservation was not written.
- **A broken account degrades.** When the account cannot be used at all, the code admits work one at a time while
  nothing else is known to run. The model has no such state.
- **The guard is tried first.** The code takes the guard without waiting and, when it is busy, waits for it to be free
  and looks again; the model's hold is one step. The code also reopens the guard file if it was replaced between
  opening and locking. Neither changes what one hold does.
