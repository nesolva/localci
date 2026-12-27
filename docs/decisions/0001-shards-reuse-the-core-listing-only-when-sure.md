# 0001. A shard reuses the core's listing only when it is sure it answers for every test it must run

- Date: 2026-12-15
- Status: accepted
- Applies to: localci (core and `packages/playwright`)
- Changed by: [0006](0006-workers-get-the-listing-of-their-tests.md), which sends a worker the lines of its own tests

## Context
The core lists a suite's tests once to plan the shards, and every shard's Playwright listed them again to pick its own,
about a second per shard. The core already keeps what `list` printed, so a shard can select from it instead.

## Decision
The core names its listing file in `LOCALCI_LISTING_FILE`, only when that file exists (never on a worker machine).
`packages/playwright` selects from it only when every wanted id is in it with `project`, `titles` and `tags`, no line is
broken, the process has no `-c`, `--config` or `--project`, and the config sets no top-level `tag`. In every other case it
lists as before. A package that cannot use the file must behave exactly as without it.

## Options considered
- Always list in the shard: correct, but about a second per shard on every run.
- Trust the file without the checks: breaks a custom `list`, an older package with a newer core, and worker machines.

## Consequences
One listing per run in the common case. Known limit, accepted: the listing is made without the suite's `env`, so a test
whose own `tag` is computed from the environment would not match and would not run (documented in the package README).
The pytest package filters while collecting and is unchanged.

## Enforcement
- Invariant in `.claude/review.md`.
- `packages/playwright/test/listing-reuse.test.mjs` (`reuse:` and `fallback:` cases), `TestShardsGetTheListing`.
