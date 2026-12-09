import runpy
import unittest
from pathlib import Path


gate = runpy.run_path(Path(__file__).with_name("protected-integration.py"))
event_gate = runpy.run_path(Path(__file__).with_name("protected-integration-status.py"))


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
    def test_event_verdict_requires_all_workflows_for_the_exact_pr_head(self):
        head = "a" * 40
        required = {gate["INCUS"], gate["RENOVATE"]}
        common = dict(head_sha=head, pull_requests=[{"number": 123}], run_number=1,
                      run_attempt=1, created_at="2026-12-08T00:00:00Z",
                      status="completed", conclusion="success")
        product = dict(common, path=gate["INCUS"])
        renovate = dict(common, path=gate["RENOVATE"])
        verdict = event_gate["verdict"]
        self.assertEqual(verdict(required, [product, renovate], head, 123), "success")
        self.assertEqual(verdict(required, [product, dict(renovate, head_sha="b" * 40)], head, 123), "pending")
        self.assertEqual(verdict(required, [product, dict(renovate, pull_requests=[{"number": 124}])], head, 123), "pending")
        self.assertEqual(verdict(required, [product, renovate, dict(renovate, run_attempt=2,
                                                                  status="in_progress", conclusion=None)], head, 123), "pending")
        self.assertEqual(verdict(required, [product, dict(renovate, conclusion="failure")], head, 123), "failure")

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
        newer["run_attempt"] = older["run_attempt"] = 1
        self.assertEqual(event_gate["verdict"]({gate["INCUS"]}, [newer, older], head, 123), "success")


class IncusProductRoutingTest(unittest.TestCase):
    def test_skill_updates_require_only_skill_verification(self):
        skill = ".agents/skills/incus-ops-autopilot/SKILL.md"
        pin = ".agents/skills/incus-ops-autopilot/SOURCE.md"
        self.assertEqual(gate["required_workflows"]({skill, pin}), {gate["SKILL"]})
        self.assertEqual(gate["required_workflows"]({skill, "README.md"}), {gate["SKILL"]})
        self.assertIn(gate["INCUS"], gate["required_workflows"]({skill, "projects/incus-ops/go.mod"}))

    def test_require_the_product_check_for_its_inputs(self):
        for path in (*gate["INCUS_INPUTS"], "projects/incus-ops/cmd/incus-ops/main.go"):
            with self.subTest(path=path):
                self.assertIn(gate["INCUS"], gate["required_workflows"]({path}))

    def test_retired_incus_workflows_are_not_required(self):
        for path in (".github/workflows/incus-ops.yml", ".github/workflows/broker-control-rpc.yml"):
            self.assertEqual(gate["required_workflows"]({path}), {gate["RENOVATE"]})


if __name__ == "__main__":
    unittest.main()
