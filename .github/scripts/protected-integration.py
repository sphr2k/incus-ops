"""Verify applicable workflow results on the exact pull request head."""

import json
import os
from pathlib import Path
import re
import subprocess
import time

INCUS = ".github/workflows/incus-ops.yml"
INCUS_BUILD = ".github/workflows/incus-ops-build.yml"
INSTALLER_PROOF = ".github/workflows/release-installer-proof.yml"
BROKER = ".github/workflows/broker-control-rpc.yml"
BROKER_ROUTING = ".github/scripts/native-incus-ci.py"
KVM = ".github/workflows/image-import-kvm.yml"
RENOVATE = ".github/workflows/renovate-config.yml"
KAIROS_MEDIA = ".github/workflows/kairos-install-media.yml"
KAIROS_INGRESS = ".github/workflows/kairos-ingress-release.yml"
KAIROS_RELEASE = ".github/workflows/kairos-release.yml"
KAIROS_APPROVE = ".github/workflows/kairos-approve.yml"
KAIROS_INGRESS_INPUTS = {"projects/kairos/Dockerfile", "projects/kairos/docker-bake.hcl"}
PROJECT_WORKFLOWS = {
    "asport": ".github/workflows/asport.yml",
    "ci-runner": ".github/workflows/ci-runner.yml",
    "dex": ".github/workflows/dex.yml",
    "wireproxy": ".github/workflows/wireproxy.yml",
}
CONVENTIONAL = re.compile(r"(?:feat|fix|perf|revert|refactor|deps|build|chore|ci|docs|style|test)(?:\([\w./-]+\))?!?: .+")


def api(endpoint, paginate=False):
    command = ["gh", "api", endpoint]
    if paginate:
        command.extend(["--paginate", "--slurp"])
    result = subprocess.run(command, capture_output=True, text=True, timeout=30, check=True)
    return json.loads(result.stdout)


def required_workflows(paths):
    if all(path.endswith(".md") and not path.startswith("projects/") for path in paths):
        # The manifest contract is an actual build input despite being Markdown.
        if "docs/architecture/MANIFESTS.md" not in paths:
            return set()
    workflows = {RENOVATE}
    for path in paths:
        if path.startswith("projects/incus-ops/") or path in (INCUS, INCUS_BUILD, INSTALLER_PROOF, "docs/architecture/MANIFESTS.md", "LICENSE"):
            workflows.add(INCUS)
        if path.startswith("projects/incus-ops/") or path in (BROKER, BROKER_ROUTING):
            workflows.add(BROKER)
        if path.startswith("projects/incus-ops/experiments/image-import-acceptance/") or path in (KVM, "projects/incus-ops/go.mod"):
            workflows.add(KVM)
        if path.startswith("projects/kairos/") or path in (KAIROS_MEDIA, KAIROS_RELEASE, KAIROS_APPROVE):
            workflows.add(KAIROS_MEDIA)
        if path == KAIROS_INGRESS or path in KAIROS_INGRESS_INPUTS or path.startswith("projects/kairos/upgrade/"):
            workflows.add(KAIROS_INGRESS)
        for project, workflow in PROJECT_WORKFLOWS.items():
            if path.startswith(f"projects/{project}/") or path == workflow:
                workflows.add(workflow)
    return workflows


def wait_for_workflows(repo, head, number, expected):
    until = time.monotonic() + 42 * 60
    while time.monotonic() < until:
        result = api(f"repos/{repo}/actions/runs?head_sha={head}&event=pull_request&per_page=100")
        current = {}
        for run in sorted(result["workflow_runs"], key=lambda run: (run["created_at"], run["run_number"])):
            if run["head_sha"] == head and any(pr["number"] == number for pr in run["pull_requests"]):
                current[run["path"].split("@", 1)[0]] = run
        failed = sorted(path for path in expected & current.keys()
                        if current[path]["status"] == "completed" and current[path]["conclusion"] != "success")
        if failed:
            raise ValueError(f"Unsuccessful validation: {', '.join(failed)}")
        if all(current.get(path, {}).get("conclusion") == "success" for path in expected):
            return
        time.sleep(20)
    raise ValueError("Timed out waiting for all required workflows on this PR head.")


def main():
    event = json.loads(Path(os.environ["GITHUB_EVENT_PATH"]).read_text())
    repo = os.environ["GITHUB_REPOSITORY"]
    number = int(event["number"])
    head = event["pull_request"]["head"]["sha"]
    if re.fullmatch(r"[a-f0-9]{40}", head) is None:
        raise ValueError("Invalid pull request SHA.")
    pr = api(f"repos/{repo}/pulls/{number}")
    if pr["head"]["sha"] != head or pr["base"]["ref"] != "main":
        raise ValueError("The pull request head or base changed.")
    if CONVENTIONAL.fullmatch(pr["title"]) is None:
        raise ValueError("Use a Conventional Commit pull request title.")
    pages = api(f"repos/{repo}/pulls/{number}/files?per_page=100", paginate=True)
    files = [file for page in pages for file in page]
    if len(files) != pr["changed_files"] or not files:
        raise ValueError("Could not verify the entire pull request file list.")
    paths = {file[key] for file in files for key in ("filename", "previous_filename") if key in file}
    expected = required_workflows(paths)
    if expected:
        wait_for_workflows(repo, head, number, expected)
    current = api(f"repos/{repo}/pulls/{number}")
    if current["head"]["sha"] != head or current["base"]["ref"] != "main":
        raise ValueError("The pull request head or base changed during verification.")
    print("All applicable workflows passed for this PR head." if expected else "Documentation-only change verified.")


if __name__ == "__main__":
    main()
