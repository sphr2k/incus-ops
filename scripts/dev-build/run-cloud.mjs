// Build the dev-queue checkout in the current directory on Run Cloud and print
// the queue artifact. Started by scripts/dev-build-run-cloud.
import { execFileSync } from "node:child_process";
import { mkdir, readFile, rename, writeFile } from "node:fs/promises";
import { homedir } from "node:os";
import { dirname, join } from "node:path";
import { pathToFileURL } from "node:url";
import { gunzipSync, gzipSync } from "node:zlib";

const REGISTRY = "ghcr.io/sphr2k/incus-ops";
const REPOSITORY = "sphr2k/incus-ops";
// A warm cache builds in about a quarter of a minute. A slower Go build means the
// snapshot no longer covers the dependencies or the toolchain.
const COLD_BUILD_SECONDS = 40;

export function devVersion(lastTag, revision) {
  if (!/^[0-9a-f]{40}$/.test(revision)) throw new Error(`not a commit SHA: ${revision}`);
  if (!/^v\d+\.\d+\.\d+$/.test(lastTag)) throw new Error(`not a release tag: ${lastTag}`);
  return `${lastTag}-dev.${revision.slice(0, 7)}`;
}

export function cliPlatform(platform, arch) {
  const os = { darwin: "darwin", linux: "linux" }[platform];
  const goArch = { arm64: "arm64", x64: "amd64" }[arch];
  if (!os || !goArch) throw new Error(`no dev CLI for ${platform}/${arch}`);
  return { os, arch: goArch };
}

export function lastJSONLine(output) {
  const line = output.trim().split("\n").at(-1);
  try {
    return JSON.parse(line);
  } catch {
    throw new Error(`expected a JSON result line, got: ${String(line).slice(0, 200)}`);
  }
}

export function needsSnapshotRefresh(buildSeconds) {
  return buildSeconds > COLD_BUILD_SECONDS;
}

// A server error or a failed connection is worth another attempt; a request the
// API rejected is not.
export function transient(error) {
  if (error?.retryable === true) return true;
  if (typeof error?.status === "number") return error.status >= 500;
  return error instanceof TypeError;
}

export async function retried(operation, { delays, sleep, report }) {
  for (let attempt = 0; ; attempt++) {
    try {
      return await operation();
    } catch (error) {
      if (attempt >= delays.length || !transient(error)) throw error;
      report(`${error.message}; retrying in ${delays[attempt]}s`);
      await sleep(delays[attempt] * 1000);
    }
  }
}

function log(message) {
  process.stderr.write(`${new Date().toISOString().slice(11, 19)} ${message}\n`);
}

function git(...args) {
  return execFileSync("git", args, { encoding: "utf8", maxBuffer: 256 * 1024 * 1024 }).trim();
}

function gh(...args) {
  return execFileSync("gh", args, { encoding: "utf8" }).trim();
}

async function registryToken() {
  const credential = Buffer.from(`${gh("api", "user", "--jq", ".login")}:${gh("auth", "token")}`).toString("base64");
  const query = new URLSearchParams({ service: "ghcr.io", scope: `repository:${REPOSITORY}:pull,push` });
  const response = await fetch(`https://ghcr.io/token?${query}`, {
    headers: { Authorization: `Basic ${credential}` },
    signal: AbortSignal.timeout(15000),
  });
  if (!response.ok) throw new Error(`registry token request returned ${response.status}`);
  return (await response.json()).token;
}

// testSummary reads the package lines of `go test` output: "ok", "FAIL" and
// "?" (no test files). A run without a package line did not compile or start.
export function testSummary(output) {
  let packages = 0;
  const failed = [];
  for (const line of output.split("\n")) {
    const match = /^(ok|FAIL|\?)\s+(\S+)/.exec(line);
    if (!match || match[2] === "") continue;
    packages++;
    if (match[1] === "FAIL") failed.push(match[2]);
  }
  return { passed: packages > 0 && failed.length === 0, packages, failed };
}

async function snapshotSettings() {
  const file = join(process.env.XDG_CONFIG_HOME || join(homedir(), ".config"), "dev-queue", "incus-ops-run-cloud.json");
  return { file, config: JSON.parse(await readFile(file, "utf8")) };
}

// openSandbox restores the cache snapshot, uploads the source and the remote
// script, and returns a runner for sandbox commands. Sandbox stderr goes to
// the queue log as it arrives.
async function openSandbox(cloud, name, snapshotId, source, timeoutSeconds) {
  log(`restoring snapshot ${snapshotId}`);
  // The idempotency key keeps a retried request from creating a second sandbox.
  const sandbox = await retried(
    () =>
      cloud.snapshots.restore(snapshotId, {
        cpu: 4,
        cpuLimit: 4,
        memory: 8192,
        memoryLimit: 8192,
        name,
        idlePauseSeconds: 240,
        timeoutSeconds: timeoutSeconds + 600,
        idempotencyKey: name,
      }),
    { delays: [15, 30, 60], sleep: (ms) => new Promise((resolve) => setTimeout(resolve, ms)), report: log },
  );
  log(`sandbox ${sandbox.id} is running`);

  let destroyed = false;
  const destroy = async () => {
    if (destroyed) return;
    destroyed = true;
    await cloud.sandboxes.destroy(sandbox.id);
    log(`sandbox ${sandbox.id} destroyed`);
  };
  for (const signal of ["SIGINT", "SIGTERM"]) {
    process.once(signal, () => {
      destroy()
        .catch((error) => log(`cleanup failed: ${error.message}`))
        .finally(() => process.exit(130));
    });
  }

  // `secret` keeps a failing command's stderr out of the error message.
  const run = async (args, { env = {}, secret = false } = {}) => {
    const sink = (chunk) => process.stderr.write(chunk);
    const result = await cloud.sandboxes.exec(sandbox.id, args, {
      env,
      timeoutSeconds,
      onStderr: secret ? undefined : sink,
    });
    if (result.exitCode !== 0) throw new Error(`sandbox command ${args[2]} exited ${result.exitCode}`);
    return result.stdout;
  };

  try {
    await cloud.sandboxes.writeFile(sandbox.id, `/opt/bench/dev-source-${name}.tar.gz`, source);
    await cloud.sandboxes.writeFile(sandbox.id, "/opt/bench/dev-remote.sh", await readFile(join(import.meta.dirname, "remote.sh")));
  } catch (error) {
    await destroy().catch(() => {});
    throw error;
  }
  log(`uploaded ${Math.round(source.length / 1024)} KiB of source`);
  return { id: sandbox.id, run, destroy, cloud };
}

function inputs() {
  return readFile(process.env.DEV_QUEUE_INPUTS, "utf8").then(JSON.parse);
}

// test runs `go test` for the exact checkout and prints the test outcome.
async function test(cloud) {
  const { id, args = [] } = await inputs();
  const revision = git("rev-parse", "HEAD");
  const { config } = await snapshotSettings();
  // The whole tree: some tests read files outside the Go module.
  const source = gzipSync(execFileSync("git", ["archive", revision], { maxBuffer: 512 * 1024 * 1024 }));
  log(`testing ${revision} as queue test ${id}: go test ${args.join(" ")}`);
  const sandbox = await openSandbox(cloud, `incus-ops-test-${id}`, config.snapshotId, source, 2400);
  try {
    const outcome = testSummary(await sandbox.run(["bash", "/opt/bench/dev-remote.sh", "test", revision, `incus-ops-test-${id}`, ...args]));
    log(`${outcome.passed ? "passed" : "failed"}: ${outcome.packages} packages${outcome.failed.length ? `, failed ${outcome.failed.join(" ")}` : ""}`);
    process.stdout.write(JSON.stringify(outcome) + "\n");
  } finally {
    await sandbox.destroy().catch((error) => log(`cleanup failed: ${error.message}`));
  }
}

async function build(cloud) {
  const { id } = await inputs();
  const revision = git("rev-parse", "HEAD");
  const version = devVersion(git("describe", "--tags", "--abbrev=0", "--match", "v*", "HEAD"), revision);
  const cli = cliPlatform(process.platform, process.arch);
  const { file: snapshotFile, config: snapshotConfig } = await snapshotSettings();
  const source = gzipSync(
    execFileSync("git", ["archive", revision, "docs", "projects/incus-ops"], { maxBuffer: 256 * 1024 * 1024 }),
  );

  log(`building ${version} (${revision}) as queue build ${id}`);
  const sandbox = await openSandbox(cloud, `incus-ops-dev-${id}`, snapshotConfig.snapshotId, source, 1200);
  const { run, destroy } = sandbox;

  try {
    const built = lastJSONLine(
      await run(["bash", "/opt/bench/dev-remote.sh", "build", revision, `incus-ops-dev-${id}`, version, cli.os, cli.arch]),
    );

    log("assembling and pushing the image");
    const pushed = lastJSONLine(
      await run(["bash", "/opt/bench/dev-remote.sh", "push", revision, `incus-ops-dev-${id}`, version], {
        env: { DEV_BUILD_REGISTRY_TOKEN: await registryToken() },
      }),
    );
    if (!/^sha256:[0-9a-f]{64}$/.test(pushed.digest)) throw new Error("the push reported no index digest");

    const cliDir = join(homedir(), ".local/share/incus-ops-dev", version);
    const cliPath = join(cliDir, `incus-ops-${cli.os}-${cli.arch}`);
    await mkdir(cliDir, { recursive: true, mode: 0o700 });
    const binary = gunzipSync(await sandbox.cloud.sandboxes.readFile(sandbox.id, `/opt/bench/build-incus-ops-dev-${id}/cli.gz`));
    await writeFile(`${cliPath}.new`, binary, { mode: 0o755 });
    await rename(`${cliPath}.new`, cliPath);
    const reported = execFileSync(cliPath, ["--version"], { encoding: "utf8" }).trim();
    if (reported !== version) throw new Error(`dev CLI reports ${reported}, expected ${version}`);
    log(`installed ${cliPath}`);

    if (needsSnapshotRefresh(built.build_seconds)) {
      // The registry credential is already gone: the push removes it on exit.
      try {
        log(`go build took ${built.build_seconds}s; refreshing the cache snapshot`);
        await run(["bash", "-c", 'rm -rf "$1"', "cleanup", `/opt/bench/build-incus-ops-dev-${id}`]);
        const snapshot = await sandbox.cloud.sandboxes.snapshot(sandbox.id, {
          label: `incus-ops-dev-${revision.slice(0, 7)}`,
          timeoutSeconds: 300,
        });
        const next = { ...snapshotConfig, snapshotId: snapshot.id, previousSnapshotId: snapshotConfig.snapshotId };
        await mkdir(dirname(snapshotFile), { recursive: true });
        await writeFile(`${snapshotFile}.new`, JSON.stringify(next, null, 2) + "\n", { mode: 0o600 });
        await rename(`${snapshotFile}.new`, snapshotFile);
        log(`cache snapshot is now ${snapshot.id}`);
      } catch (error) {
        log(`snapshot refresh failed, keeping ${snapshotConfig.snapshotId}: ${error.message}`);
      }
    }

    const artifact = { sourceRevision: revision, version, image: `${REGISTRY}@${pushed.digest}`, cli: cliPath };
    log(`done: ${artifact.image}`);
    process.stdout.write(JSON.stringify(artifact) + "\n");
  } finally {
    await destroy().catch((error) => log(`cleanup failed: ${error.message}`));
  }
}

if (import.meta.main) {
  const mode = process.argv[2] ?? "build";
  const { Client } = await import(pathToFileURL(process.env.DEV_BUILD_SDK).href);
  const run = { build, test }[mode];
  if (!run) {
    log(`unknown mode ${mode}`);
    process.exit(2);
  }
  run(new Client()).catch((error) => {
    log(`${mode} failed: ${error.message}`);
    process.exit(1);
  });
}
