"""Verify applicable workflow results on the exact pull request head."""

import json
import re
import subprocess

INCUS = ".github/workflows/incus-ops-pr.yml"
INCUS_INPUTS = {
    INCUS,
    ".github/workflows/incus-ops-release.yml",
    ".github/workflows/release-installer-proof.yml",
    "docs/architecture/MANIFESTS.md",
    "LICENSE",
}
KVM = ".github/workflows/image-import-kvm.yml"
RENOVATE = ".github/workflows/renovate-config.yml"
SKILL = ".github/workflows/verify-oci-skill.yml"
SKILL_INPUTS = {SKILL, "scripts/sync-oci-skill.sh"}
KAIROS_MEDIA = ".github/workflows/kairos-install-media.yml"
KAIROS_INGRESS = ".github/workflows/kairos-ingress-release.yml"
KAIROS_RELEASE = ".github/workflows/kairos-release.yml"
KAIROS_APPROVE = ".github/workflows/kairos-approve.yml"
KAIROS_INGRESS_INPUTS = {"projects/kairos/Dockerfile", "projects/kairos/docker-bake.hcl"}
PROJECT_WORKFLOWS = {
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
    skill_paths = {path for path in paths if path.startswith(".agents/skills/incus-ops-autopilot/") or path in SKILL_INPUTS}
    if skill_paths == paths:
        return {SKILL}
    if all(path.endswith(".md") and not path.startswith("projects/") for path in paths):
        # The manifest contract is an actual build input despite being Markdown.
        if "docs/architecture/MANIFESTS.md" not in paths:
            return {SKILL} if skill_paths else set()
    workflows = {RENOVATE}
    if skill_paths:
        workflows.add(SKILL)
    for path in paths:
        if path.startswith("projects/incus-ops/") or path in INCUS_INPUTS:
            workflows.add(INCUS)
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
