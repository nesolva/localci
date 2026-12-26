# 0006. A worker gets the lines of the listing that are about its own tests

- Date: 2026-12-26
- Status: accepted
- Applies to: localci (core), changes one point of [0001](0001-shards-reuse-the-core-listing-only-when-sure.md)

## Context
Only the primary lists a suite. Since 0001 a shard selects its tests from that listing, and since the pytest package does
too it imports only the files that hold its tests. A worker had no listing, so each of its shards listed the suite again
(Playwright) or imported every test file (pytest): the machine that was brought in to help paid the most to start.

## Decision
The job a worker receives carries, in `listing`, the lines the primary's `list` printed for the tests of that job, word
for word. The worker writes them to a file of that shard and names it in `LOCALCI_LISTING_FILE`. The checks of 0001 stay
as they are and still decide whether a package may use the file.

## Options considered
- Send the whole listing: the same lines again with every shard, and a shard needs only its own.
- List once per run on the worker: correct, but it costs what the primary has already paid.

## Consequences
The worker checks out the same commits, so the lines are true there. A path that does not exist on the worker makes pytest
collect everything, as before. An older worker ignores the field and an older primary does not send it: both list as before.

## Enforcement
- Invariant in `.claude/review.md`.
- `TestAWorkerGetsTheListingOfItsTests` and `TestShardsGetTheListing`.
