import { createHash } from "node:crypto";
import * as path from "node:path";
import type { TestInfo } from "@playwright/test";

/** Joins describe blocks and the test title the way every event prints them. */
export const TITLE_SEP = " › ";

/**
 * Test id = hash(project, file, title path), stable across line moves.
 * `file` is relative to the Playwright root dir with forward slashes.
 */
export function testId(project: string, file: string, titles: string[]): string {
  return createHash("sha1").update(JSON.stringify([project, file, titles])).digest("hex").slice(0, 16);
}

/** The id of the test `info` describes (the reporter derives the same id from its `TestCase`). */
export function testIdOf(info: TestInfo): string {
  return testId(info.project.name, relFile(info.config.rootDir, info.file), info.titlePath.slice(1));
}

export function relFile(rootDir: string, file: string): string {
  return path.relative(rootDir, file).split(path.sep).join("/");
}
