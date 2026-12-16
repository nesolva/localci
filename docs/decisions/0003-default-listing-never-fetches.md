# 0003. The default listing runs the installed bin and never fetches from the registry

- Date: 2026-12-15
- Status: accepted
- Applies to: localci (`suites.<name>.test.list` default)

## Context
The default `list` went through `npx`, which starts npm before the package, about 170 ms on every run.

## Decision
When `node_modules/.bin/localci-playwright` of the test repository is an executable file, the default runs it with
`list`. Otherwise it runs `npx --no-install --offline localci-playwright list`, so a hoisted or parent `node_modules`
keeps working. Neither path may fetch from the registry. A suite with its own `test.list` is untouched.

## Consequences
A config that reads `npm_*` variables or relies on `npx`'s PATH while listing sees a difference with the bin.

## Enforcement
- Invariant in `.claude/review.md`.
- `TestDefaultListNeverFetchesFromTheRegistry`, `TestDefaultListRunsTheBin`, `TestDefaultListFallsBackToNpx`.
