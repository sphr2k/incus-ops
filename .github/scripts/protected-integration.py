"""Report one trusted, exact-head integration check for the protected branch."""

import json
import os
from pathlib import Path
import re
import subprocess
import time

CHECK_NAME = "Incus Ops integration"
INCUS = ".github/workflows/incus-ops.yml"
INCUS_BUILD = ".github/workflows/incus-ops-build.yml"
BROKER = ".github/workflows/broker-control-rpc.yml"
KVM = ".github/workflows/image-import-kvm.yml"
RENOVATE = ".github/workflows/renovate-config.yml"
PROJECT_WORKFLOWS = {
    "asport": ".github/workflows/asport.yml",
    "ci-runner": ".github/workflows/ci-runner.yml",
    "dex": ".github/workflows/dex.yml",
    "kairos": ".github/workflows/kairos-install-media.yml",
}
CONVENTIONAL = re.compile(r"(?:feat|fix|perf|revert|refactor|deps|build|chore|ci|docs|style|test)(?:\([\w./-]+\))?!?: .+")


def api(endpoint, method="GET", payload=None, paginate=False):
    command = ["gh", "api", "--method", method, endpoint]
    if paginate:
        command.extend(["--paginate", "--slurp"])
    if payload is not None:
        command.extend(["--input", "-"])
    result = subprocess.run(
        command, input=json.dumps(payload) if payload is not None else None,
        capture_output=True, text=True, timeout=30, check=True,
    )
    return json.loads(result.stdout)


def required_workflows(paths):
    if all(path.endswith(".md") and not path.startswith("projects/") for path in paths):
        # The manifest contract is an actual build input despite being Markdown.
        if "docs/architecture/MANIFESTS.md" not in paths:
            return set()
    workflows = {RENOVATE}
    for path in paths:
        if path.startswith("projects/incus-ops/") or path in (INCUS, INCUS_BUILD, "docs/architecture/MANIFESTS.md", "LICENSE"):
            workflows.add(INCUS)
        if path.startswith("projects/incus-ops/") or path == BROKER:
            workflows.add(BROKER)
        if path.startswith("projects/incus-ops/experiments/image-import-acceptance/") or path in (KVM, "projects/incus-ops/go.mod"):
            workflows.add(KVM)
        for project, workflow in PROJECT_WORKFLOWS.items():
            if path.startswith(f"projects/{project}/") or path == workflow:
                workflows.add(workflow)
    return workflows


def wait_for_workflows(repo, head, number, expected):
    until = time.monotonic() + 42 * 60
    while time.monotonic() < until:
        result = api(f"repos/{repo}/actions/runs?head_sha={head}&event=pull_request&per_page=100")
        current = {}
        for run in sorted(result["workflow_runs"], key=lambda run: run["created_at"]):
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
    check = api(f"repos/{repo}/check-runs", "POST", {
        "name": CHECK_NAME, "head_sha": head, "status": "in_progress",
        "details_url": f"https://github.com/{repo}/actions/runs/{os.environ['GITHUB_RUN_ID']}",
    })
    conclusion = "failure"
    summary = "Integration check did not run to completion."
    try:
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
        if api(f"repos/{repo}/pulls/{number}")["head"]["sha"] != head:
            raise ValueError("The pull request head changed during verification.")
        conclusion = "success"
        summary = "All applicable workflows passed for this PR head." if expected else "Documentation-only change verified."
    except (ValueError, KeyError) as error:
        summary = str(error)
        raise
    finally:
        api(f"repos/{repo}/check-runs/{check['id']}", "PATCH", {
            "status": "completed", "conclusion": conclusion,
            "output": {"title": CHECK_NAME, "summary": summary},
        })


if __name__ == "__main__":
    main()
