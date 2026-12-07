"""Classify paths for native Incus scenarios and release-artifact comparison."""

import json
import os
from pathlib import Path
import re
import subprocess


MODULE = "projects/incus-ops/"
WORKFLOW = ".github/workflows/broker-control-rpc.yml"
ROUTING = ".github/scripts/native-incus-ci.py"


def checks(paths):
    native = artifacts = False
    for path in paths:
        if path in {WORKFLOW, ROUTING}:
            return True, True
        if not path.startswith(MODULE):
            continue
        relative = path.removeprefix(MODULE)
        if relative.endswith("_test.go"):
            native |= (
                relative.startswith("internal/engine/")
                or relative == "internal/observer/network_incus_test.go"
            )
            continue
        if relative.startswith("experiments/") or relative == ".ci/verify-release-installation.sh":
            continue
        native |= not relative.startswith(".ci/artifacts/")
        artifacts |= not relative.startswith(".ci/broker-control-rpc/")
    return native, artifacts


def comparison_base():
    event_name = os.environ["GITHUB_EVENT_NAME"]
    if event_name == "pull_request":
        return "HEAD^1"
    if event_name == "push":
        event = json.loads(Path(os.environ["GITHUB_EVENT_PATH"]).read_text())
        before = event["before"]
        if re.fullmatch(r"[a-f0-9]{40}", before) and subprocess.run(
            ["git", "merge-base", "--is-ancestor", before, "HEAD"], capture_output=True,
        ).returncode == 0:
            return before
    return None


def run():
    native = artifacts = True
    base = comparison_base()
    if base:
        changed = subprocess.check_output(
            ["git", "diff", "--no-renames", "--name-only", "-z", base, "HEAD"],
        )
        native, artifacts = checks(os.fsdecode(changed).split("\0"))
    print(f"native={str(native).lower()}\nartifacts={str(artifacts).lower()}")


if __name__ == "__main__":
    run()
