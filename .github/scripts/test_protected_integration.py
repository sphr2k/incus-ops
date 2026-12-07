import runpy
import unittest
from pathlib import Path
from unittest.mock import patch


gate = runpy.run_path(Path(__file__).with_name("protected-integration.py"))


class KairosRoutingTest(unittest.TestCase):
    def test_require_builds_with_matching_pull_request_triggers(self):
        media = gate["KAIROS_MEDIA"]
        ingress = gate["KAIROS_INGRESS"]
        cases = {
            ingress: {ingress},
            media: {media},
            gate["KAIROS_RELEASE"]: {media},
            gate["KAIROS_APPROVE"]: {media},
            "projects/kairos/Dockerfile": {media, ingress},
            "projects/kairos/docker-bake.hcl": {media, ingress},
            "projects/kairos/upgrade/kairos-upgrade.timer": {media, ingress},
            "projects/kairos/example/README.md": {media},
            "projects/dex/README.md": set(),
        }
        for path, required in cases.items():
            with self.subTest(path=path):
                actual = gate["required_workflows"]({path})
                self.assertEqual(actual & {media, ingress}, required)


class WireproxyRoutingTest(unittest.TestCase):
    def test_require_builds_with_matching_pull_request_triggers(self):
        workflow = ".github/workflows/wireproxy.yml"
        for path in (workflow, "projects/wireproxy/reverse-udp.patch"):
            with self.subTest(path=path):
                self.assertIn(workflow, gate["required_workflows"]({path}))


class RetiredWorkflowRoutingTest(unittest.TestCase):
    def test_retired_project_does_not_require_a_removed_workflow(self):
        for path in (".github/workflows/retired-example.yml", "projects/retired-example/Dockerfile"):
            with self.subTest(path=path):
                self.assertEqual(gate["required_workflows"]({path}), {gate["RENOVATE"]})


class WorkflowRunSelectionTest(unittest.TestCase):
    def test_newer_run_wins_when_creation_timestamps_match(self):
        head = "0" * 40
        common = {
            "created_at": "2026-01-01T12:00:00Z",
            "head_sha": head,
            "path": gate["INCUS"],
            "pull_requests": [{"number": 123}],
            "status": "completed",
        }
        older = dict(common, run_number=207, conclusion="cancelled")
        newer = dict(common, run_number=208, conclusion="success")
        wait_for_workflows = gate["wait_for_workflows"]
        with patch.dict(wait_for_workflows.__globals__, {
            "api": lambda _endpoint: {"workflow_runs": [newer, older]},
        }):
            wait_for_workflows("example/repo", head, 123, {gate["INCUS"]})


class NativeRoutingTest(unittest.TestCase):
    def test_require_the_native_workflow_when_the_router_changes(self):
        self.assertIn(gate["BROKER"], gate["required_workflows"]({gate["BROKER_ROUTING"]}))

    def test_separate_native_and_artifact_inputs(self):
        classify = runpy.run_path(Path(__file__).with_name("native-incus-ci.py"))["checks"]
        cases = {
            "internal/manifest/manifest_test.go": (False, False),
            "internal/engine/volume_lifecycle_incus_test.go": (True, False),
            ".ci/artifacts/compare": (False, True),
            ".ci/broker-control-rpc/lifecycle/run": (True, False),
            ".ci/verify-release-installation.sh": (False, False),
            "Dockerfile.management": (True, True),
        }
        for path, required in cases.items():
            with self.subTest(path=path):
                self.assertEqual(classify([f"projects/incus-ops/{path}"]), required)


if __name__ == "__main__":
    unittest.main()
