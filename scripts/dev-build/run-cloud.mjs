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

async function main() {
  const { Client } = await import(pathToFileURL(process.env.DEV_BUILD_SDK).href);
  const cloud = new Client();

  const inputs = JSON.parse(await readFile(process.env.DEV_QUEUE_INPUTS, "utf8"));
  const id = inputs.id;
  const revision = git("rev-parse", "HEAD");
  const version = devVersion(git("describe", "--tags", "--abbrev=0", "--match", "v*", "HEAD"), revision);
  const cli = cliPlatform(process.platform, process.arch);
  const snapshotFile = join(
    process.env.XDG_CONFIG_HOME || join(homedir(), ".config"),
    "dev-queue",
    "incus-ops-run-cloud.json",
  );
  const snapshotConfig = JSON.parse(await readFile(snapshotFile, "utf8"));
  const source = gzipSync(
    execFileSync("git", ["archive", revision, "docs", "projects/incus-ops"], { maxBuffer: 256 * 1024 * 1024 }),
  );
  const remote = await readFile(join(import.meta.dirname, "remote.sh"));

  log(`building ${version} (${revision}) as queue build ${id}`);
  log(`restoring snapshot ${snapshotConfig.snapshotId}`);
  // The idempotency key keeps a retried request from creating a second sandbox.
  const sandbox = await retried(
    () =>
      cloud.snapshots.restore(snapshotConfig.snapshotId, {
        cpu: 4,
        cpuLimit: 4,
        memory: 8192,
        memoryLimit: 8192,
        name: `incus-ops-dev-${id}`,
        idlePauseSeconds: 240,
        timeoutSeconds: 1800,
        idempotencyKey: `incus-ops-dev-${id}`,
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

  // Sandbox output goes to the build log as it arrives. `secret` keeps a
  // failing command's stderr out of the error message.
  const run = async (args, { env = {}, secret = false } = {}) => {
    const sink = (chunk) => process.stderr.write(chunk);
    const result = await cloud.sandboxes.exec(sandbox.id, args, {
      env,
      timeoutSeconds: 1200,
      onStderr: secret ? undefined : sink,
    });
    if (result.exitCode !== 0) throw new Error(`sandbox command ${args[2]} exited ${result.exitCode}`);
    return result.stdout;
  };

  try {
    await cloud.sandboxes.writeFile(sandbox.id, `/opt/bench/dev-source-${id}.tar.gz`, source);
    await cloud.sandboxes.writeFile(sandbox.id, "/opt/bench/dev-remote.sh", remote);
    log(`uploaded ${Math.round(source.length / 1024)} KiB of source`);

    const built = lastJSONLine(
      await run(["bash", "/opt/bench/dev-remote.sh", "build", revision, id, version, cli.os, cli.arch]),
    );

    log("assembling and pushing the image");
    const pushed = lastJSONLine(
      await run(["bash", "/opt/bench/dev-remote.sh", "push", revision, id, version], {
        env: { DEV_BUILD_REGISTRY_TOKEN: await registryToken() },
      }),
    );
    if (!/^sha256:[0-9a-f]{64}$/.test(pushed.digest)) throw new Error("the push reported no index digest");

    const cliDir = join(homedir(), ".local/share/incus-ops-dev", version);
    const cliPath = join(cliDir, `incus-ops-${cli.os}-${cli.arch}`);
    await mkdir(cliDir, { recursive: true, mode: 0o700 });
    const binary = gunzipSync(await cloud.sandboxes.readFile(sandbox.id, `/opt/bench/build-${id}/cli.gz`));
    await writeFile(`${cliPath}.new`, binary, { mode: 0o755 });
    await rename(`${cliPath}.new`, cliPath);
    const reported = execFileSync(cliPath, ["--version"], { encoding: "utf8" }).trim();
    if (reported !== version) throw new Error(`dev CLI reports ${reported}, expected ${version}`);
    log(`installed ${cliPath}`);

    if (needsSnapshotRefresh(built.build_seconds)) {
      // The registry credential is already gone: the push removes it on exit.
      try {
        log(`go build took ${built.build_seconds}s; refreshing the cache snapshot`);
        await run(["bash", "-c", 'rm -rf "$1"', "cleanup", `/opt/bench/build-${id}`]);
        const snapshot = await cloud.sandboxes.snapshot(sandbox.id, {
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
  main().catch((error) => {
    log(`build failed: ${error.message}`);
    process.exit(1);
  });
}
