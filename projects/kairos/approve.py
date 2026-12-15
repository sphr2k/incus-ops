# /// script
# requires-python = ">=3.10"
# dependencies = ["iterfzf==1.9.0.67.0"]
# ///

import argparse
import json
import os
import re
import subprocess
import sys

REPO = "sphr2k/incus-ops"
OWNER = REPO.split("/")[0]
IMAGES = {"xps": "kairos", "ingress": "kairos-ingress"}
DIGEST = re.compile(r"sha256:[0-9a-f]{64}")
CANDIDATE = re.compile(r"candidate-(\d+)-(\d+)")
PREDICATE = "https://github.com/sphr2k/ci/blob/main/docs/evidence.md#kairos-deployment-approval-v1"
SIGNER_REVISION = "cf03332027602f07ffc397a3436e947c1f5ff45b"


def gh(*args, **kwargs):
    env = os.environ.copy()
    env["GH_HOST"] = "github.com"
    env.pop("GH_TOKEN", None)
    env.pop("GITHUB_TOKEN", None)
    return subprocess.run(["gh", *args], check=True, text=True, env=env, **kwargs)


def api(path, *args, **kwargs):
    response = gh("api", path, *args, stdout=subprocess.PIPE, **kwargs)
    return json.loads(response.stdout)


def candidates(image_name):
    """Map (run, attempt) to the digest published as candidate-RUN-ATTEMPT."""
    versions = api(
        f"users/{OWNER}/packages/container/incus-ops%2F{image_name}/versions?per_page=100",
        "--paginate", "--slurp",
    )
    found = {}
    for version in (item for page in versions for item in page):
        if not DIGEST.fullmatch(version["name"]):
            continue
        for tag in version["metadata"]["container"]["tags"]:
            match = CANDIDATE.fullmatch(tag)
            if match:
                key = (int(match[1]), int(match[2]))
                found[key] = (version["name"], version["created_at"])
    return found


def release_pairs():
    """Release runs whose XPS and Ingress candidates were both published, newest first."""
    xps = candidates(IMAGES["xps"])
    ingress = candidates(IMAGES["ingress"])
    pairs = [
        {"run": run, "attempt": attempt, "xps": xps[(run, attempt)][0],
         "ingress": ingress[(run, attempt)][0], "created": xps[(run, attempt)][1]}
        for (run, attempt) in xps if (run, attempt) in ingress
    ]
    return sorted(pairs, key=lambda pair: (pair["created"], pair["run"], pair["attempt"]), reverse=True)


def select_pair(pairs):
    from iterfzf import iterfzf

    if not sys.stdin.isatty():
        raise SystemExit("Pass a release run ID when running without a terminal.")
    rows = {
        f"{pair['created']}  run {pair['run']}/{pair['attempt']}  "
        f"xps {pair['xps'][-12:]}  ingress {pair['ingress'][-12:]}": pair
        for pair in pairs
    }
    os.environ.pop("FZF_DEFAULT_OPTS", None)
    os.environ.pop("FZF_DEFAULT_OPTS_FILE", None)
    selected = iterfzf(
        list(rows), sort=False, prompt="Approve Kairos release > ", __extra__=("--layout=reverse",),
    )
    if selected is None:
        raise SystemExit("Selection cancelled.")
    return rows[selected]


def main():
    parser = argparse.ArgumentParser(
        description="Approve both Kairos digests of one release run with a single owner dispatch.",
    )
    parser.add_argument("run", nargs="?", type=int, help="Release run ID; omit to select one")
    args = parser.parse_args()

    login = api("user")["login"]
    if login.casefold() != OWNER:
        raise SystemExit(f"Authenticate gh on github.com as {OWNER} before approving a release.")

    pairs = release_pairs()
    if args.run is not None:
        matching = [pair for pair in pairs if pair["run"] == args.run]
        if not matching:
            raise SystemExit(f"Release run {args.run} has no XPS and Ingress candidate pair.")
        pair = matching[0]  # Newest attempt first.
    else:
        if not pairs:
            raise SystemExit("No Kairos release pairs found in GHCR.")
        pair = select_pair(pairs)

    xps_digest, ingress_digest = pair["xps"], pair["ingress"]
    dispatch = api(
        f"repos/{REPO}/actions/workflows/kairos-approve.yml/dispatches",
        "--method", "POST", "--header", "X-GitHub-Api-Version: 2026-03-10", "--input", "-",
        input=json.dumps({
            "ref": "main",
            "inputs": {"xps-digest": xps_digest, "ingress-digest": ingress_digest},
            "return_run_details": True,
        }),
    )
    run_id = dispatch["workflow_run_id"]
    run_url = f"https://github.com/{REPO}/actions/runs/{run_id}"
    print(f"Waiting for approval of release run {pair['run']}/{pair['attempt']}\n{run_url}", flush=True)
    gh("run", "watch", str(run_id), "--repo", f"github.com/{REPO}", "--exit-status")

    for image_name, digest in ((IMAGES["xps"], xps_digest), (IMAGES["ingress"], ingress_digest)):
        image = f"ghcr.io/{REPO}/{image_name}"
        verified = json.loads(gh(
            "attestation", "verify", f"oci://{image}@{digest}",
            "--bundle-from-oci", "--repo", REPO,
            "--source-ref", "refs/heads/main", "--predicate-type", PREDICATE,
            "--signer-workflow", "sphr2k/ci/.github/workflows/kairos-approve.yml",
            "--signer-digest", SIGNER_REVISION,
            "--cert-oidc-issuer", "https://token.actions.githubusercontent.com",
            "--deny-self-hosted-runners", "--format", "json", stdout=subprocess.PIPE,
        ).stdout)
        if not any(
            entry["verificationResult"]["statement"]["predicate"].get("approvalRun") == run_url
            for entry in verified
        ):
            raise SystemExit(f"No published approval attestation for {image}@{digest} from {run_url}.")
        print(f"Approval published and verified for {image}@{digest}.")


if __name__ == "__main__":
    try:
        main()
    except KeyboardInterrupt:
        sys.exit("Interrupted.")
    except subprocess.CalledProcessError as error:
        sys.exit(error.returncode)
