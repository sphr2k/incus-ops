import assert from "node:assert/strict";
import { test } from "node:test";

import { cliPlatform, devVersion, lastJSONLine, needsSnapshotRefresh } from "./run-cloud.mjs";

test("the dev version joins the last release tag and the short revision", () => {
  assert.equal(devVersion("v0.47.4", "8ed2311429c1bb64eaf0b593789b9f7e0934e6d0"), "v0.47.4-dev.8ed2311");
  assert.throws(() => devVersion("v0.47.4", "8ed2311"), /not a commit SHA/);
  assert.throws(() => devVersion("v0.47.4-rc.1", "a".repeat(40)), /not a release tag/);
});

test("the CLI is built for the workstation platform", () => {
  assert.deepEqual(cliPlatform("darwin", "arm64"), { os: "darwin", arch: "arm64" });
  assert.deepEqual(cliPlatform("linux", "x64"), { os: "linux", arch: "amd64" });
  assert.throws(() => cliPlatform("win32", "x64"), /no dev CLI/);
});

test("the sandbox result is the last stdout line", () => {
  assert.deepEqual(lastJSONLine('noise\n{"digest":"sha256:abc"}\n'), { digest: "sha256:abc" });
  assert.throws(() => lastJSONLine("go: downloading\n"), /expected a JSON result line/);
});

test("only a cold build refreshes the cache snapshot", () => {
  assert.equal(needsSnapshotRefresh(16), false);
  assert.equal(needsSnapshotRefresh(61), true);
});
