# @nesolva/localci-playwright

Makes a Playwright suite report to localci: tests, steps, artifacts and failure
reports an agent can act on (failing step, expected vs actual, accessibility-tree excerpt, console and
network errors, screenshot and trace paths).

```ts
// playwright.config.ts
import { defineConfig } from "@playwright/test";
import { withLocalci } from "@nesolva/localci-playwright";

export default withLocalci(defineConfig({ /* your config */ }));
```

```ts
// your tests
import { test, expect } from "@nesolva/localci-playwright";
```

- `npx --no-install --offline localci-playwright list` prints the suite's tests as NDJSON `{test,file,title,line,project,titles,tags}`.
- With `LOCALCI_TESTS=<file of test ids>` only those tests run.
- localci leaves what `list` printed in a file and names it in `LOCALCI_LISTING_FILE`, so a shard does not list the suite
  again. The package uses that file only when it is sure it answers for every wanted id: each id is in it with `project`,
  `titles` and `tags`, no line of it is broken, the run has no `-c`, `--config` or `--project`, and the config sets no
  top-level `tag`. In any other case (a custom `list` command, an older package, a worker machine) it lists as before.
  **Limit:** the listing is made without the suite's `env`, as before, and a test's own `tag` that is computed from the
  environment can differ between the listing and the run. Such a test would not match and would not run, so keep tags
  that depend on the environment out of the suite. A custom `list` command that leaves out `project`, `titles` and
  `tags` makes every shard list again, as before.
- Without `LOCALCI_REPORT` the reporter does nothing, so the same config works outside localci.

Requires Node 20+ and `@playwright/test` 1.49 or later. The protocol is described in
[`docs/protocol.md`](../../docs/protocol.md). MIT.

Free for personal and other noncommercial use; companies and commercial use need a paid license: see
[LICENSE](LICENSE) and [COMMERCIAL.md](https://github.com/nesolva/localci/blob/main/COMMERCIAL.md).
