# Review rules: localci

## Invariants (a violation is at least high)
- A shard selects its tests from `LOCALCI_LISTING_FILE` only when every check of
  [decision 0001](../docs/decisions/0001-shards-reuse-the-core-listing-only-when-sure.md) holds; otherwise it lists as
  before. The core sets that variable only when the file exists; on a worker it holds the lines the primary sent for the
  shard's own tests, and nothing the worker made up
  ([decision 0006](../docs/decisions/0006-workers-get-the-listing-of-their-tests.md)).
- `localci wait` takes its outcome from the run read from `/api/runs/{id}`; events only wake it, and the poll stays as
  the fallback ([decision 0002](../docs/decisions/0002-wait-decides-on-the-run-events-only-wake-it.md)).
- The default listing never fetches from the registry
  ([decision 0003](../docs/decisions/0003-default-listing-never-fetches.md)).
- The dashboard's TCP port takes three writes, from its own pages only: `POST /update`, which installs nothing but the
  maintainer's latest signed release ([decision 0004](../docs/decisions/0004-update-from-the-dashboard.md)), and
  `POST /runs/<id>/cancel` and `/retry`, which stop or repeat a run and take no other input
  ([decision 0005](../docs/decisions/0005-stop-and-repeat-from-the-dashboard.md)).

## Accepted risks (not findings)
- The sample `examples/acme-shop` keeps its tax rate in one file shared by every instance on the machine, on purpose: a
  test that changes it and a test that reads a total can break each other across shards. localci handles that as
  [tests that conflict](../docs/isolation.md#tests-that-conflict) (rerun alone, then the serial group); no isolation
  level covers state outside the stack and its database.
