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
IMAGE_NAMES = {"xps": "kairos", "ingress": "kairos-ingress"}
DIGEST = re.compile(r"sha256:[0-9a-f]{64}")
PREDICATE = "https://github.com/sphr2k/ci/blob/main/docs/evidence.md#kairos-deployment-approval-v1"


def gh(*args, **kwargs):
    env = os.environ.copy()
    env["GH_HOST"] = "github.com"
    env.pop("GH_TOKEN", None)
    env.pop("GITHUB_TOKEN", None)
    return subprocess.run(["gh", *args], check=True, text=True, env=env, **kwargs)


def api(path, *args, **kwargs):
    response = gh("api", path, *args, stdout=subprocess.PIPE, **kwargs)
    return json.loads(response.stdout)


def select_digest(image_name):
    from iterfzf import iterfzf

    if not sys.stdin.isatty():
        raise SystemExit("Pass a SHA-256 digest when running without a terminal.")

    versions = api(
        f"users/{OWNER}/packages/container/incus-ops%2F{image_name}/versions?per_page=100",
        "--paginate", "--slurp",
    )
    candidates = []
    for version in (item for page in versions for item in page):
        tags = version["metadata"]["container"]["tags"]
        candidate_tags = sorted(tag for tag in tags if re.fullmatch(r"candidate-\d+-\d+", tag))
        if candidate_tags and DIGEST.fullmatch(version["name"]):
            candidates.append((version["created_at"], version["name"], ", ".join(candidate_tags)))

    if not candidates:
        raise SystemExit("No Kairos candidates found in GHCR.")
    rows = (f"{date}  {digest}  {tags}" for date, digest, tags in sorted(candidates, reverse=True))
    os.environ.pop("FZF_DEFAULT_OPTS", None)
    os.environ.pop("FZF_DEFAULT_OPTS_FILE", None)
    selected = iterfzf(
        rows, sort=False, prompt="Approve Kairos digest > ", __extra__=("--layout=reverse",),
    )
    if selected is None:
        raise SystemExit("Selection cancelled.")
    return selected.split()[1]


def main():
    parser = argparse.ArgumentParser(description="Publish an owner approval for a Kairos digest.")
    parser.add_argument("digest", nargs="?", help="Exact SHA-256 OCI digest")
    parser.add_argument("--image", choices=IMAGE_NAMES, default="xps", help="Kairos image variant")
    args = parser.parse_args()
    if args.digest is not None and not DIGEST.fullmatch(args.digest):
        parser.error("expected sha256: followed by 64 lowercase hexadecimal digits")

    login = api("user")["login"]
    if login.casefold() != OWNER:
        raise SystemExit(f"Authenticate gh on github.com as {OWNER} before approving a release.")

    image_name = IMAGE_NAMES[args.image]
    image = f"ghcr.io/{REPO}/{image_name}"
    digest = args.digest if args.digest is not None else select_digest(image_name)
    dispatch = api(
        f"repos/{REPO}/actions/workflows/kairos-approve.yml/dispatches",
        "--method", "POST", "--header", "X-GitHub-Api-Version: 2026-03-10", "--input", "-",
        input=json.dumps({
            "ref": "main", "inputs": {"digest": digest, "image": args.image}, "return_run_details": True,
        }),
    )
    run_id = dispatch["workflow_run_id"]
    run_url = f"https://github.com/{REPO}/actions/runs/{run_id}"
    print(f"Waiting for approval of {digest}\n{run_url}", flush=True)
    gh("run", "watch", str(run_id), "--repo", f"github.com/{REPO}", "--exit-status")

    verified = json.loads(gh(
        "attestation", "verify", f"oci://{image}@{digest}",
        "--bundle-from-oci", "--repo", REPO,
        "--source-ref", "refs/heads/main", "--predicate-type", PREDICATE,
        "--signer-workflow", "sphr2k/ci/.github/workflows/kairos-approve.yml",
        "--signer-digest", "cf03332027602f07ffc397a3436e947c1f5ff45b",
        "--cert-oidc-issuer", "https://token.actions.githubusercontent.com",
        "--deny-self-hosted-runners", "--format", "json", stdout=subprocess.PIPE,
    ).stdout)
    if not any(
        entry["verificationResult"]["statement"]["predicate"].get("approvalRun") == run_url
        for entry in verified
    ):
        raise SystemExit(f"No published approval attestation for {run_url}.")
    print(f"Approval published and verified for {image}@{digest}.")


if __name__ == "__main__":
    try:
        main()
    except KeyboardInterrupt:
        sys.exit("Interrupted.")
    except subprocess.CalledProcessError as error:
        sys.exit(error.returncode)
