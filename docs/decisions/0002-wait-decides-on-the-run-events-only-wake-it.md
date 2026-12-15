# 0002. `localci wait` decides on the run's state; events only wake it

- Date: 2026-12-15
- Status: accepted
- Applies to: localci (`localci wait`, `run --wait`)

## Context
`wait` polled the run every second, so it could report up to a second after the run ended. The daemon already streams
events over its socket.

## Decision
`wait` opens the event stream from the newest event, before it reads the run, and wakes when the run's end event
arrives. The outcome (exit code, output) always comes from the run read from `/api/runs/{id}`, never from an event. The
one-second poll stays as the fallback: a stream that cannot open, ends or misses an event costs at most the old delay,
because a run can end on paths that emit nothing this client sees. The stream has no client timeout (a wait may last
30 minutes) and is closed when `wait` returns.

## Options considered
- Decide from the end event: an event missed or reordered would give a wrong exit code.
- Poll faster: costs the daemon a request per wait every few milliseconds for a gain of under a second.

## Consequences
`run --wait` returns within milliseconds of the end. Output, `--json`, `--timeout` (exit 4) and every exit code are
unchanged.

## Enforcement
- Invariant in `.claude/review.md`.
- `cmd/localci/wait_events_test.go`.
