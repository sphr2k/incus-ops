"""Publish the current integration verdict for an exact pull request head."""

import json
import os
from pathlib import Path
import re
import runpy
import subprocess


GATE = runpy.run_path(Path(__file__).with_name("protected-integration.py"))
api = GATE["api"]
CONTEXT = "integration/exact-head"


def verdict(expected, runs, head, number):
    current = {}
    for run in sorted(runs, key=lambda item: (item["created_at"], item["run_number"], item["run_attempt"])):
        if run["head_sha"] == head and any(pr["number"] == number for pr in run["pull_requests"]):
            current[run["path"].split("@", 1)[0]] = run
    if any(current[path]["status"] == "completed" and current[path]["conclusion"] != "success"
           for path in expected & current.keys()):
        return "failure"
    if all(current.get(path, {}).get("status") == "completed" and current[path]["conclusion"] == "success"
           for path in expected):
        return "success"
    return "pending"


def open_prs(repo, head):
    pages = api(f"repos/{repo}/pulls?state=open&base=main&per_page=100", paginate=True)
    return {pr["number"]: pr["title"] for page in pages for pr in page if pr["head"]["sha"] == head}


def publish(repo, head, state, description):
    subprocess.run(["gh", "api", "--method", "POST", f"repos/{repo}/statuses/{head}", "--input", "-"],
                   input=json.dumps({"context": CONTEXT, "state": state, "description": description}),
                   stdout=subprocess.DEVNULL, text=True, timeout=30, check=True)


def main():
    event = json.loads(Path(os.environ["GITHUB_EVENT_PATH"]).read_text())
    head = (event["pull_request"]["head"]["sha"] if "pull_request" in event else event["workflow_run"]["head_sha"])
    if re.fullmatch(r"[a-f0-9]{40}", head) is None:
        raise ValueError("Invalid pull request SHA.")
    repo = os.environ["GITHUB_REPOSITORY"]
    prs = open_prs(repo, head)
    if not prs:
        return
    publish(repo, head, "pending", "Evaluating the applicable workflows for this PR head.")
    runs = [run for page in api(f"repos/{repo}/actions/runs?head_sha={head}&event=pull_request&per_page=100",
                                paginate=True) for run in page["workflow_runs"]]
    results = set()
    for number, title in prs.items():
        pr = api(f"repos/{repo}/pulls/{number}")
        if pr["head"]["sha"] != head or pr["base"]["ref"] != "main" or pr["title"] != title:
            return
        if GATE["CONVENTIONAL"].fullmatch(title) is None:
            results.add("failure")
            continue
        files = [file for page in api(f"repos/{repo}/pulls/{number}/files?per_page=100", paginate=True)
                 for file in page]
        if len(files) != pr["changed_files"] or not files:
            raise ValueError("Could not verify the entire pull request file list.")
        paths = {file[key] for file in files for key in ("filename", "previous_filename") if key in file}
        results.add(verdict(GATE["required_workflows"](paths), runs, head, number))
    if open_prs(repo, head) != prs:
        return
    if "failure" in results:
        publish(repo, head, "failure", "An applicable workflow or the PR title failed validation.")
    elif results == {"success"}:
        publish(repo, head, "success", "All applicable workflows passed for this exact PR head.")


if __name__ == "__main__":
    main()
