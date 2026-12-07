"""Publish source evidence from a workflow checked out at the protected revision."""

import hashlib
import json
import os
from pathlib import Path
import re
from runpy import run_path
import subprocess
import sys

api = run_path(str(Path(__file__).with_name("protected-integration.py")))["api"]


def compact(value):
    return json.dumps(value, ensure_ascii=False, separators=(",", ":"))


def digest(value):
    return hashlib.sha256(value.encode()).hexdigest()


def pull_files(repo, pull):
    endpoint = f"repos/{repo}/pulls/{pull['number']}/files?per_page=100"
    files = [entry for page in api(endpoint, paginate=True) for entry in page]
    if not files or len(files) != pull["changed_files"]:
        raise ValueError("The complete PR file list is required.")
    return [entry[key] for entry in files for key in ("filename", "previous_filename") if key in entry]


def on_main(repo, ancestor, main):
    result = api(f"repos/{repo}/compare/{ancestor}...{main}")
    return result["merge_base_commit"]["sha"] == ancestor


def documentation_only(paths):
    return all(
        path.startswith("docs/")
        and path.endswith(".md")
        and path != "docs/architecture/MANIFESTS.md"
        for path in paths
    )


def native_merge_proof(repo, repository, merge, value):
    if re.fullmatch(r"[1-9][0-9]*", value) is None:
        raise ValueError("Code acceptance requires a native Incus run ID.")
    run_endpoint = f"repos/{repo}/actions/runs/{value}"
    run = api(run_endpoint)
    identity = {
        "id": int(value),
        "path": ".github/workflows/broker-control-rpc.yml",
        "event": "push",
        "head_branch": "main",
        "head_sha": merge,
        "status": "completed",
        "conclusion": "success",
    }
    attempt = run["run_attempt"]
    if (
        any(run.get(key) != expected for key, expected in identity.items())
        or run["head_repository"]["id"] != repository
        or type(attempt) is not int
        or attempt < 1
    ):
        raise ValueError("Native Incus proof must be a successful run on the exact protected merge.")

    # GitHub keeps successful jobs from older attempts after a partial rerun.
    # Select each job's latest observed result rather than its latest success.
    pages = api(f"{run_endpoint}/jobs?filter=all&per_page=100", paginate=True)
    jobs = [job for page in pages for job in page["jobs"]]
    if not pages or any(page["total_count"] != len(jobs) for page in pages):
        raise ValueError("The complete native Incus job list is required.")
    required = ("artifact-comparison", "broker-rpc (fresh)", "broker-rpc (status)", "broker-rpc (upgrade)")
    latest = {}
    seen = set()
    for job in jobs:
        name = job["name"]
        if name not in required:
            continue
        job_attempt = job.get("run_attempt")
        if (
            job.get("run_id") != int(value)
            or job.get("head_sha") != merge
            or type(job_attempt) is not int
            or not 1 <= job_attempt <= attempt
            or (name, job_attempt) in seen
        ):
            raise ValueError(f"Native Incus proof contains ambiguous or unrelated {name} evidence.")
        seen.add((name, job_attempt))
        if name not in latest or job_attempt > latest[name]["run_attempt"]:
            latest[name] = job
    for name in required:
        job = latest.get(name, {})
        if job.get("status") != "completed" or job.get("conclusion") != "success":
            raise ValueError(f"Native Incus proof requires a successful {name} job.")

    current = api(run_endpoint)
    if (
        any(current.get(key) != expected for key, expected in identity.items())
        or current["head_repository"]["id"] != repository
        or current["run_attempt"] != attempt
    ):
        raise ValueError("Native Incus proof changed while checking job evidence.")
    return f"https://github.com/{repo}/actions/runs/{value}/attempts/{attempt}"


def prepare():
    repo = os.environ["GITHUB_REPOSITORY"]
    repository = int(os.environ["GITHUB_REPOSITORY_ID"])
    event = json.loads(Path(os.environ["GITHUB_EVENT_PATH"]).read_text())
    protected = os.environ["GITHUB_WORKFLOW_SHA"]
    main = api(f"repos/{repo}/commits/main")["sha"]
    if main != protected or re.fullmatch(r"[a-f0-9]{40}", main) is None:
        raise ValueError("The protected base advanced. Start a fresh workflow run.")

    if os.environ["GITHUB_EVENT_NAME"] == "pull_request_target":
        number = event["pull_request"]["number"]
        head = event["pull_request"]["head"]["sha"]
        current = api(f"repos/{repo}/pulls/{number}")
        if (
            current["state"] != "open"
            or current["draft"]
            or current["head"]["sha"] != head
            or current["base"]["sha"] != main
            or current["base"]["ref"] != "main"
            or event["pull_request"]["base"]["sha"] != main
            or not on_main(repo, main, head)
        ):
            raise ValueError("The exact PR head must contain the current protected base.")
        name = "coordinator-source-verify"
        identity = ["merge", repository, number, head, main, main]
    elif os.environ["GITHUB_EVENT_NAME"] == "workflow_dispatch":
        if os.environ["GITHUB_REF"] != "refs/heads/main":
            raise ValueError("Dispatch source acceptance from main.")
        issue_number = int(event["inputs"]["issue"])
        number = int(event["inputs"]["pull_request"])
        issue = api(f"repos/{repo}/issues/{issue_number}")
        current = api(f"repos/{repo}/pulls/{number}")
        merge = current["merge_commit_sha"]
        if (
            issue["state"] != "open"
            or "pull_request" in issue
            or not current["merged"]
            or current["base"]["ref"] != "main"
            or not re.search(rf"(?im)^Refs +#{issue_number} *$", current["body"] or "")
            or not on_main(repo, merge, main)
        ):
            raise ValueError("Source acceptance requires an open issue and its linked merge on main.")
        paths = pull_files(repo, current)
        if not documentation_only(paths):
            if not any(path.startswith("projects/incus-ops/") for path in paths) or any(
                not path.startswith(("projects/incus-ops/", "docs/")) for path in paths
            ):
                raise ValueError("Native acceptance covers only incus-ops source and documentation.")
            link = native_merge_proof(repo, repository, merge, event["inputs"].get("native_run", ""))
            with Path(os.environ["GITHUB_STEP_SUMMARY"]).open("a") as summary:
                print(f"Verified native Incus source evidence: {link}", file=summary)
        head = merge
        name = "coordinator-source-acceptance"
        policy = hashlib.sha256(Path(".workflow/policy.json").read_bytes()).hexdigest()
        scope = digest(compact([issue["title"], issue["body"]]))
        identity = ["acceptance", repository, issue["id"], scope, merge, policy, merge, "", ""]
    else:
        raise ValueError("Unsupported evidence event.")

    external_id = compact(["workflow", 1, *identity])
    marker = f"workflow-proof-{digest(external_id)}"
    Path("workflow-proof.json").write_text(external_id + "\n")
    details = f"https://github.com/{repo}/actions/runs/{int(os.environ['GITHUB_RUN_ID'])}"
    payload = {
        "name": name,
        "head_sha": head,
        "external_id": external_id,
        "details_url": details,
        "status": "completed",
        "conclusion": "success",
    }
    Path("workflow-check.json").write_text(compact(payload))
    with Path(os.environ["GITHUB_OUTPUT"]).open("a") as output:
        print(f"marker={marker}", file=output)


def publish():
    repo = os.environ["GITHUB_REPOSITORY"]
    subprocess.run(
        ["gh", "api", f"repos/{repo}/check-runs", "--method", "POST", "--input", "workflow-check.json",
         "--jq", ".html_url"],
        check=True,
        timeout=30,
    )


if __name__ == "__main__":
    {"prepare": prepare, "publish": publish}[sys.argv[1]]()
