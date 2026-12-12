import json
import os
import subprocess
import tempfile
import unittest
from pathlib import Path

CLI = Path(__file__).with_name("dev-queue").resolve()
REVISION = "a" * 40
IMAGE = "ghcr.io/example/runtime@sha256:" + "b" * 64


class RolloutWaitTest(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        root = Path(temporary.name)
        config = root / "config" / "dev-queue"
        config.mkdir(parents=True)
        (config / "sample.json").write_text(
            json.dumps(
                {
                    "schema_version": 1,
                    "primary": "sample",
                    "repositories": {"sample": {"url": "https://example.test/sample"}},
                }
            )
        )
        state = root / "state" / "dev-queue"
        state.mkdir(parents=True)
        self.state_file = state / "sample.json"
        self.env = {
            **os.environ,
            "XDG_CONFIG_HOME": str(config.parent),
            "XDG_STATE_HOME": str(state.parent),
        }
        self.change = {"issue": "1", "repo": "sample", "revision": REVISION}
        artifact = {"sourceRevision": REVISION, "version": "v0.1.0", "image": IMAGE}
        self.rollout = {
            "id": "test-rollout",
            "build_id": "test-build",
            "owner": "coordinator",
            "artifact": artifact,
        }
        self.build = {
            "id": "test-build",
            "owner": "coordinator",
            "phase": "succeeded",
            "requests": [{**self.change, "owner": "dependent"}],
            "artifact": artifact,
            "checkout": str(root),
        }
        self.state_file.write_text(
            json.dumps(
                {
                    "active_rollout": self.rollout,
                    "history": [self.build],
                }
            )
        )

    def cli(self, *args):
        return subprocess.run(
            [CLI, *args],
            check=False,
            env=self.env,
            text=True,
            capture_output=True,
            timeout=15,
        )

    def result(self, outcome):
        return {
            "gitops_pr": "https://example.test/sample/pull/1",
            "observed_image": IMAGE,
            "readback": "Exact deployment checked",
            "outcomes": [
                {**self.change, "result": outcome, "evidence": "Live readback"}
            ],
        }

    def test_timeout_returns_current_rollout_without_changing_claim(self):
        original = self.state_file.read_bytes()
        response = self.cli("rollout-wait", "sample", "test-rollout", "--timeout", "0")
        self.assertEqual(response.returncode, 124, response.stderr)
        self.assertIsNone(json.loads(response.stdout)["result"])
        self.assertEqual(self.state_file.read_bytes(), original)

    def test_wait_observes_coordinator_finishing_the_claim(self):
        with subprocess.Popen(
            [CLI, "rollout-wait", "sample", "test-rollout", "--timeout", "10"],
            env=self.env,
            text=True,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
        ) as waiter:
            try:
                with self.assertRaises(subprocess.TimeoutExpired):
                    waiter.communicate(timeout=0.25)
                result_file = self.state_file.with_name("result.json")
                result_file.write_text(json.dumps(self.result("passed")))
                finish = self.cli(
                    "rollout-finish",
                    "sample",
                    "test-rollout",
                    "--owner",
                    "coordinator",
                    "--result",
                    str(result_file),
                )
                self.assertEqual(finish.returncode, 0, finish.stderr)
                stdout, stderr = waiter.communicate(timeout=12)
                self.assertEqual(waiter.returncode, 0, stderr)
                self.assertEqual(json.loads(stdout), json.loads(finish.stdout))
            finally:
                if waiter.poll() is None:
                    waiter.kill()
                    waiter.communicate()

    def test_finished_rollout_reports_passed_failed_and_blocked_outcomes(self):
        for outcome, exit_code in (("passed", 0), ("failed", 1), ("blocked", 1)):
            with self.subTest(outcome=outcome):
                result = self.result(outcome)
                self.state_file.write_text(
                    json.dumps(
                        {
                            "rollout_history": [
                                {
                                    **self.rollout,
                                    "finished_at": "2026-01-01T00:00:00Z",
                                    "result": result,
                                }
                            ]
                        }
                    )
                )
                response = self.cli(
                    "rollout-wait", "sample", "test-rollout", "--timeout", "0"
                )
                self.assertEqual(response.returncode, exit_code, response.stderr)
                self.assertEqual(json.loads(response.stdout)["result"], result)

    def test_unknown_rollout_errors_and_build_wait_remains_available(self):
        unknown = self.cli("rollout-wait", "sample", "test-build", "--timeout", "0")
        self.assertEqual(unknown.returncode, 1)
        self.assertIn("unknown rollout test-build", unknown.stderr)
        self.assertEqual(unknown.stdout, "")
        build = self.cli("wait", "sample", "test-build", "--timeout", "0")
        self.assertEqual(build.returncode, 0, build.stderr)
        self.assertEqual(json.loads(build.stdout)["artifact"]["image"], IMAGE)


if __name__ == "__main__":
    unittest.main()
