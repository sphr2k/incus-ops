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


class IncusProductRoutingTest(unittest.TestCase):
    def test_require_the_product_check_for_its_inputs(self):
        for path in (*gate["INCUS_INPUTS"], "projects/incus-ops/cmd/incus-ops/main.go"):
            with self.subTest(path=path):
                self.assertIn(gate["INCUS"], gate["required_workflows"]({path}))

    def test_retired_incus_workflows_are_not_required(self):
        for path in (".github/workflows/incus-ops.yml", ".github/workflows/broker-control-rpc.yml"):
            self.assertEqual(gate["required_workflows"]({path}), {gate["RENOVATE"]})


if __name__ == "__main__":
    unittest.main()
