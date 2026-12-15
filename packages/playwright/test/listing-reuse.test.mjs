import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import * as fs from "node:fs";
import * as path from "node:path";
import { test } from "node:test";
import { createRequire } from "node:module";
import { here, tmp } from "./helpers.mjs";

// A shard given the core's listing (`$LOCALCI_LISTING_FILE`) selects its tests from it instead of listing again, and
// lists as before whenever the file cannot be trusted. The fixture counts the times its config is loaded by a listing.
const require = createRequire(import.meta.url);
const fixture = path.join(here, "fixtures", "reuse");
const playwright = require.resolve("@playwright/test/cli", { paths: [fixture] });
const cli = path.resolve(here, "../dist/cli.js");

/** What `localci-playwright list` prints for the config, as the core leaves it in list.log. */
function listing(config) {
  const r = spawnSync(process.execPath, [cli, "list"], { cwd: fixture, encoding: "utf8", env: { ...process.env, REUSE_CONFIG: config, REUSE_COUNT: "" } });
  assert.equal(r.status, 0, r.stderr);
  return r.stdout.split("\n").filter(Boolean);
}
const parse = (lines) => lines.map((l) => JSON.parse(l));
const pick = (lines, project, title) => {
  const t = parse(lines).find((l) => l.project === project && l.title.endsWith(title));
  assert.ok(t, `listed: ${project} ${title}`);
  return t;
};

/**
 * Runs the fixture as a shard given `tests`. `listLines` is the content of the listing file (undefined: none given),
 * `file` overrides its path. Returns what the reporter reported and how many times a listing loaded the config.
 */
function runShard({ config = "base", tests, listLines, file, args = [] }) {
  const dir = tmp("reuse");
  const ids = path.join(dir, "tests.txt");
  const report = path.join(dir, "report.ndjson");
  const count = path.join(dir, "count");
  fs.writeFileSync(ids, tests.map((t) => t.test).join("\n") + "\n");
  const env = { ...process.env, CI: "", REUSE_CONFIG: config, REUSE_COUNT: count, LOCALCI_TESTS: ids, LOCALCI_REPORT: report, LOCALCI_OUTPUT_DIR: path.join(dir, "out") };
  delete env.LOCALCI_LISTING_FILE;
  if (listLines) {
    fs.writeFileSync(path.join(dir, "list.log"), listLines.join("\n") + "\n");
    env.LOCALCI_LISTING_FILE = path.join(dir, "list.log");
  }
  if (file) env.LOCALCI_LISTING_FILE = file;
  const r = spawnSync(process.execPath, [playwright, "test", ...args], { cwd: fixture, encoding: "utf8", env });
  const events = fs.existsSync(report) ? fs.readFileSync(report, "utf8").split("\n").filter(Boolean).map((l) => JSON.parse(l)) : [];
  const ran = events.filter((e) => e.t === "test.begin").map((e) => e.test).sort();
  const listed = fs.existsSync(count) ? fs.readFileSync(count, "utf8").split("\n").filter(Boolean).length : 0;
  return { ran, listed, output: r.stdout + r.stderr };
}
const ids = (tests) => tests.map((t) => t.test).sort();

/** Same tests run with and without the file; returns the run that was given it. */
function sameWithAndWithout(config, picks) {
  const lines = listing(config);
  const tests = picks.map(([project, title]) => pick(lines, project, title));
  const without = runShard({ config, tests });
  assert.deepEqual(without.ran, ids(tests), without.output.slice(-800));
  assert.ok(without.listed > 0, "without the file the shard lists");
  const withFile = runShard({ config, tests, listLines: lines });
  assert.deepEqual(withFile.ran, ids(tests), withFile.output.slice(-800));
  return withFile;
}

test("a shard given the listing does not list", () => {
  const { listed } = sameWithAndWithout("base", [["", "plain"], ["", "tagged"]]);
  assert.equal(listed, 0);
});

test("reuse: config, describe and test tags", () => {
  sameWithAndWithout("base", [["", "plain"], ["", "tagged"], ["", "refunds"], ["", "pays"]]);
});

test("reuse: a config tag selects the same tests (it lists, see fallback)", () => {
  sameWithAndWithout("tagged", [["", "plain"], ["", "tagged"], ["", "refunds"]]);
});

test("reuse: anonymous describe", () => {
  const r = sameWithAndWithout("base", [["", "inside an anonymous describe"], ["", "inside an empty title"]]);
  assert.equal(r.listed, 0);
});

test("reuse: a project with its own grep", () => {
  const r = sameWithAndWithout("grep", [["all", "plain"], ["smoke", "tagged"]]);
  assert.equal(r.listed, 0);
});

test("reuse: two projects", () => {
  const r = sameWithAndWithout("two", [["one", "plain"], ["two", "tagged"]]);
  assert.equal(r.listed, 0);
});

test("reuse: the same title in two files", () => {
  const lines = listing("base");
  const same = parse(lines).filter((l) => l.title === "same title");
  assert.equal(same.length, 2);
  const a = same.find((l) => l.file.endsWith("orders-a.spec.js"));
  const withFile = runShard({ tests: [a], listLines: lines });
  assert.deepEqual(withFile.ran, [a.test], withFile.output.slice(-800));
  assert.equal(withFile.listed, 0);
});

test("reuse: a title with regex characters", () => {
  const r = sameWithAndWithout("base", [["", "costs $5 (approx.) [a+b] ^x|y* \\ done?"]]);
  assert.equal(r.listed, 0);
});

/** Runs a shard for two tests with a listing that `damage` changed, and checks both ran and the shard listed. */
function fellBack(name, { damage, args, file, config = "base", project = "" }) {
  test(`fallback: ${name}`, () => {
    const lines = listing(config);
    const tests = [pick(lines, project, "plain"), pick(lines, project, "refunds")];
    const r = runShard({ config, tests, listLines: damage ? damage(lines, tests) : lines, args, file });
    assert.deepEqual(r.ran, ids(tests), r.output.slice(-800));
    assert.ok(r.listed > 0, "the shard listed");
  });
}

fellBack("a missing id", { damage: (lines, [first]) => lines.filter((l) => JSON.parse(l).test !== first.test) });
fellBack("an entry without the new fields", {
  damage: (lines, [first]) =>
    lines.map((l) => {
      const t = JSON.parse(l);
      return t.test === first.test ? JSON.stringify({ test: t.test, file: t.file, title: t.title, line: t.line }) : l;
    }),
});
fellBack("a broken line", { damage: (lines) => [...lines, '{"test":"abc","pro'] });
fellBack("a file that does not exist", { file: path.join(tmp("reuse-none"), "list.log") });
fellBack("-c", { args: ["-c", "playwright.config.js"] });
fellBack("--project", { config: "two", project: "one", args: ["--project=one"] });

test("fallback: a config with a top-level tag lists", () => {
  const lines = listing("tagged");
  const tests = [pick(lines, "", "plain")];
  const r = runShard({ config: "tagged", tests, listLines: lines });
  assert.deepEqual(r.ran, ids(tests), r.output.slice(-800));
  assert.ok(r.listed > 0, "the shard listed");
});
