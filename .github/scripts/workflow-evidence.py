"""Publish source evidence from a workflow checked out at the protected revision."""

import hashlib
from io import BytesIO
import json
import os
from pathlib import Path
import re
from runpy import run_path
import subprocess
import sys
from zipfile import ZipFile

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


NATIVE_JOBS = ("artifact-comparison", "broker-rpc (fresh)", "broker-rpc (status)", "broker-rpc (upgrade)")
QUALIFICATION_JOBS = (*NATIVE_JOBS, "plan", "prepare-native")


def native_run(repo, repository, revision, value, *, event, required, failed=None, same_attempt=False):
    if re.fullmatch(r"[1-9][0-9]*", value) is None:
        raise ValueError("Code acceptance requires a native Incus run ID.")
    run_endpoint = f"repos/{repo}/actions/runs/{value}"
    run = api(run_endpoint)
    identity = {
        "id": int(value),
        "path": ".github/workflows/broker-control-rpc.yml",
        "event": event,
        "head_branch": "main",
        "head_sha": revision,
        "status": "completed",
        "conclusion": "failure" if failed else "success",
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
    latest = {}
    seen = set()
    for job in jobs:
        name = job["name"]
        if name not in required:
            continue
        job_attempt = job.get("run_attempt")
        if (
            job.get("run_id") != int(value)
            or job.get("head_sha") != revision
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
        expected = "failure" if name == failed else "success"
        if (
            job.get("status") != "completed"
            or job.get("conclusion") != expected
            or (same_attempt and job.get("run_attempt") != attempt)
        ):
            raise ValueError(f"Native Incus proof requires {expected} for {name}.")

    current = api(run_endpoint)
    if (
        any(current.get(key) != expected for key, expected in identity.items())
        or current["head_repository"]["id"] != repository
        or current["run_attempt"] != attempt
    ):
        raise ValueError("Native Incus proof changed while checking job evidence.")
    return attempt


def native_link(repo, value, attempt):
    return f"https://github.com/{repo}/actions/runs/{value}/attempts/{attempt}"


def native_merge_proof(repo, repository, merge, value):
    attempt = native_run(repo, repository, merge, value, event="push", required=NATIVE_JOBS)
    return native_link(repo, value, attempt)


def read_qualification_receipt(repo, repository, revision, value, attempt):
    name = f"release-qualification-{attempt}"
    result = api(f"repos/{repo}/actions/runs/{value}/artifacts?name={name}&per_page=100")
    artifacts = result["artifacts"]
    if result["total_count"] != 1 or len(artifacts) != 1:
        raise ValueError("Exactly one release qualification receipt is required.")
    artifact = artifacts[0]
    run = artifact["workflow_run"]
    if (
        artifact["name"] != name
        or artifact["expired"] is not False
        or not 0 < artifact["size_in_bytes"] <= 16384
        or type(artifact["id"]) is not int
        or artifact["id"] <= 0
        or run["id"] != int(value)
        or run["head_repository_id"] != repository
        or run["repository_id"] != repository
        or run["head_sha"] != revision
        or run["head_branch"] != "main"
    ):
        raise ValueError("Release qualification receipt is unrelated or expired.")
    blob = subprocess.check_output(
        ["gh", "api", f"repos/{repo}/actions/artifacts/{artifact['id']}/zip"], timeout=30,
    )
    if len(blob) > 16384 or artifact["digest"] != f"sha256:{hashlib.sha256(blob).hexdigest()}":
        raise ValueError("Release qualification archive digest does not match.")
    with ZipFile(BytesIO(blob)) as archive:
        files = archive.infolist()
        if len(files) != 1 or files[0].filename != "release-qualification.json" or files[0].file_size > 8192:
            raise ValueError("Invalid release qualification archive.")
        return json.loads(archive.read(files[0]))


def qualification_proof(repo, repository, merge, protected, native, qualification, receipt):
    if not on_main(repo, merge, protected) or merge == protected:
        raise ValueError("Release qualification must use reviewed fixture changes after the exact source merge.")
    original = native_run(
        repo, repository, merge, native, event="push", required=NATIVE_JOBS, failed="broker-rpc (upgrade)",
    )
    attempt = native_run(
        repo, repository, protected, qualification, event="workflow_dispatch",
        required=QUALIFICATION_JOBS, same_attempt=True,
    )
    expected = {"version": 1, "repository": repository, "run": int(qualification), "attempt": attempt,
                "revision": protected, "source": merge}
    binaries = receipt.get("binaries", {})
    sha = r"[a-f0-9]{64}"
    release = receipt.get("release", "")
    if (
        any(receipt.get(key) != value for key, value in expected.items())
        or not re.fullmatch(r"v(0|[1-9][0-9]*)([.](0|[1-9][0-9]*)){2}", release)
        or any(not re.fullmatch(f"sha256:{sha}", receipt.get(key, "")) for key in ("index", "platform"))
        or set(binaries) != {"incus-ops", "incus-ops-runtime", "incus-ops-init"}
        or any(not re.fullmatch(sha, value) for value in binaries.values())
    ):
        raise ValueError("Invalid immutable release qualification identity.")
    published = api(f"repos/{repo}/releases/tags/{release}")
    if (
        published["tag_name"] != release or published["target_commitish"] != merge
        or published["immutable"] is not True or published["draft"] is not False
        or published["prerelease"] is not False
    ):
        raise ValueError("Release qualification requires the immutable release of the original merge.")
    if attempt != native_run(
        repo, repository, protected, qualification, event="workflow_dispatch",
        required=QUALIFICATION_JOBS, same_attempt=True,
    ) or original != native_run(
        repo, repository, merge, native, event="push", required=NATIVE_JOBS, failed="broker-rpc (upgrade)",
    ):
        raise ValueError("Native evidence changed while checking the release qualification.")
    return native_link(repo, native, original), native_link(repo, qualification, attempt)


def qualification_receipt():
    repo = os.environ["GITHUB_REPOSITORY"]
    repository = int(os.environ["GITHUB_REPOSITORY_ID"])
    protected = os.environ["GITHUB_WORKFLOW_SHA"]
    event = json.loads(Path(os.environ["GITHUB_EVENT_PATH"]).read_text())
    value = event["inputs"]["qualification_run"]
    if os.environ["GITHUB_EVENT_NAME"] != "workflow_dispatch" or os.environ["GITHUB_REF"] != "refs/heads/main":
        raise ValueError("Read release qualification from a protected dispatch.")
    attempt = native_run(
        repo, repository, protected, value, event="workflow_dispatch", required=QUALIFICATION_JOBS, same_attempt=True,
    )
    receipt = read_qualification_receipt(repo, repository, protected, value, attempt)
    with Path(os.environ["GITHUB_OUTPUT"]).open("a") as output:
        print(f"receipt={compact(receipt)}", file=output)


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
        qualification = event["inputs"].get("qualification_run", "")
        if documentation_only(paths):
            if qualification:
                raise ValueError("Release qualification requires product source changes.")
        else:
            if not any(path.startswith("projects/incus-ops/") for path in paths) or any(
                not path.startswith(("projects/incus-ops/", "docs/")) for path in paths
            ):
                raise ValueError("Native acceptance covers only incus-ops source and documentation.")
            native = event["inputs"].get("native_run", "")
            links = (
                qualification_proof(repo, repository, merge, protected, native, qualification,
                                    json.loads(os.environ["QUALIFICATION_RECEIPT"]))
                if qualification else (native_merge_proof(repo, repository, merge, native),)
            )
            with Path(os.environ["GITHUB_STEP_SUMMARY"]).open("a") as summary:
                for link in links:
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
    {"prepare": prepare, "publish": publish, "qualification-receipt": qualification_receipt}[sys.argv[1]]()
