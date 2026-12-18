#!/usr/bin/env node
import { listFlows, listTests } from "./list";

// `list` also prints `project`, `titles` and `tags`, so a shard can select from this listing without listing again
// (see config.ts). A Map, so `constructor` is not a command.
const commands = new Map<string, (args: string[]) => object[]>([["list", listTests], ["flows", listFlows]]);

const [cmd, ...rest] = process.argv.slice(2);
const run = commands.get(cmd);
if (!run) {
  process.stderr.write("usage: localci-playwright list|flows [playwright args, e.g. -c playwright.config.ts]\n");
  process.exit(2);
}
try {
  for (const row of run(rest)) process.stdout.write(JSON.stringify(row) + "\n");
} catch (e) {
  process.stderr.write(`localci-playwright: ${(e as Error).message}\n`);
  process.exit(2);
}
