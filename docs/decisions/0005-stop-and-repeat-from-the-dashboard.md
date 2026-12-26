# 0005. The dashboard can stop and repeat a run, and a restart keeps the queue

- Date: 2026-12-23
- Status: accepted
- Applies to: localci (`serve`, the dashboard, the suite queue)

## Context
Whoever sees a run go wrong in the dashboard had to find a terminal to stop it. And an update waited for an empty queue,
which on a shared machine may never come.

## Decision
The port takes two more writes, `POST /runs/<id>/cancel` and `POST /runs/<id>/retry`, behind the origin and the page key of
[0004](0004-update-from-the-dashboard.md). They take no body: a repeat is of the request stored with the run, through the
same code as `POST /api/runs/<id>/retry`. Starting a run of something new stays on the socket.

Once a new release is installed, suites start nothing more. The ones that are going end, the ones that wait are marked as
parked with their request, and the new process puts them back in line with the same id and place, and with how often each was passed. A run that is not
parked when a server starts is a leftover, and is cancelled as before. When nothing but checks keeps the restart waiting for
ten minutes, the suites go on for ten more before the next try. A server that is told to stop meanwhile stops.

A run of what failed, of `localci watch` or with `--first` goes ahead of the ones that wait. Each waiting run can be passed three
times, so a stream of short runs cannot hold a full one back for ever. A run that is stopped or replaced before its turn
does not count.

## Options considered
- Let the dashboard start any run: a form on that port would be a way to run code; two buttons without input are not.
- Priorities with levels: one more thing to set and to argue about. Short runs first is what people want nearly always.
- Hold the checks too: their state is spread over the forge, and repeating a commit status wrong is worse than waiting.

## Consequences
Another user of the machine who can open the dashboard can stop and repeat runs, as
[the security page](../security.md#the-buttons-of-the-dashboard) says. The order is only within a suite: suites still share the machine by load and memory.

## Enforcement
- `internal/server/dashboard_test.go` (who may press them, and that a repeat is of the same tests), `internal/suite/hold_test.go`
  (the line, and that it survives a restart), `internal/server/restart_test.go` (what is a leftover).
