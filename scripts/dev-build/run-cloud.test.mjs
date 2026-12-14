import assert from "node:assert/strict";
import { test } from "node:test";

import { cliPlatform, devVersion, lastJSONLine, needsSnapshotRefresh, retried, testSummary, transient } from "./run-cloud.mjs";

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

test("server errors and failed connections are transient, rejections are not", () => {
  assert.equal(transient(Object.assign(new Error("origin unavailable"), { status: 502 })), true);
  assert.equal(transient(Object.assign(new Error("busy"), { status: 409, retryable: true })), true);
  assert.equal(transient(new TypeError("fetch failed")), true);
  assert.equal(transient(Object.assign(new Error("no such snapshot"), { status: 404 })), false);
  assert.equal(transient(new Error("unexpected")), false);
});

test("a transient failure is retried with the given delays and then succeeds", async () => {
  const waits = [];
  const reports = [];
  let calls = 0;
  const result = await retried(
    async () => {
      if (++calls < 3) throw Object.assign(new Error("API 502"), { status: 502 });
      return "sandbox";
    },
    { delays: [15, 30, 60], sleep: async (ms) => waits.push(ms), report: (line) => reports.push(line) },
  );
  assert.equal(result, "sandbox");
  assert.deepEqual(waits, [15000, 30000]);
  assert.deepEqual(reports, ["API 502; retrying in 15s", "API 502; retrying in 30s"]);
});

test("a rejection fails at once and a lasting outage fails after the last delay", async () => {
  const options = { delays: [1, 2], sleep: async () => {}, report: () => {} };
  let calls = 0;
  const rejected = Object.assign(new Error("no such snapshot"), { status: 404 });
  await assert.rejects(retried(async () => { calls++; throw rejected; }, options), /no such snapshot/);
  assert.equal(calls, 1);
  calls = 0;
  const outage = Object.assign(new Error("API 503"), { status: 503 });
  await assert.rejects(retried(async () => { calls++; throw outage; }, options), /API 503/);
  assert.equal(calls, 3);
});

test("the test outcome counts package lines and names failed packages", () => {
  const output = [
    "ok  \texample/a\t0.2s",
    "?   \texample/b\t[no test files]",
    "FAIL\texample/c [build failed]",
    "FAIL\texample/d\t1.1s",
  ].join("\n");
  assert.deepEqual(testSummary(output), { passed: false, packages: 4, failed: ["example/c", "example/d"] });
  assert.deepEqual(testSummary("ok  \texample/a\t0.2s\n"), { passed: true, packages: 1, failed: [] });
  // No package line: nothing ran, which is not a pass.
  assert.deepEqual(testSummary("go: cannot find main module\n"), { passed: false, packages: 0, failed: [] });
});
