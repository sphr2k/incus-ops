import json
import os
import subprocess
import sys
import tempfile
import time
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


BUILDER = """
import json, subprocess, sys, time
print("first line", file=sys.stderr, flush=True)
time.sleep(float(sys.argv[1]))
print("last line", file=sys.stderr, flush=True)
if sys.argv[2] == "fail":
    sys.exit(3)
revision = subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip()
print(json.dumps({"sourceRevision": revision, "version": "v0.1.0-dev", "image": sys.argv[3]}))
"""


class AutomaticBuildTest(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name).resolve()
        source = self.root / "source"
        source.mkdir()
        git = ["git", "-c", "user.name=t", "-c", "user.email=t@example.test"]
        subprocess.run([*git, "init", "-q", "-b", "main"], cwd=source, check=True)
        (source / "file").write_text("content\n")
        subprocess.run([*git, "add", "file"], cwd=source, check=True)
        subprocess.run([*git, "commit", "-q", "-m", "initial"], cwd=source, check=True)
        self.builder = self.root / "builder.py"
        self.builder.write_text(BUILDER)
        self.config = self.root / "config" / "dev-queue"
        self.config.mkdir(parents=True)
        self.env = {
            **os.environ,
            "XDG_CONFIG_HOME": str(self.config.parent),
            "XDG_STATE_HOME": str(self.root / "state"),
        }
        self.configure("0", "pass")
        added = self.cli(
            "add",
            "sample",
            "--repo",
            "sample",
            "--ref",
            "HEAD",
            "--owner",
            "coordinator",
            "--issue",
            "1",
        )
        self.assertEqual(added.returncode, 0, added.stderr)

    def configure(self, delay, outcome):
        (self.config / "sample.json").write_text(
            json.dumps(
                {
                    "schema_version": 1,
                    "primary": "sample",
                    "repositories": {
                        "sample": {"url": (self.root / "source").as_uri()}
                    },
                    "command": [
                        sys.executable,
                        str(self.builder),
                        delay,
                        outcome,
                        IMAGE,
                    ],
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
            timeout=30,
        )

    def test_logs_follow_a_running_build_until_it_succeeds(self):
        self.configure("1.5", "pass")
        with subprocess.Popen(
            [CLI, "build", "sample", "--owner", "coordinator"],
            env=self.env,
            text=True,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
        ) as build:
            try:
                deadline = time.monotonic() + 20
                while True:
                    state = json.loads(self.cli("list", "sample").stdout)
                    if state["active"] and state["active"]["phase"] == "running":
                        break
                    self.assertLess(time.monotonic(), deadline, "build never started")
                    time.sleep(0.1)
                # The builder is still sleeping: only its first line exists.
                snapshot = self.cli("logs", "sample")
                self.assertEqual(snapshot.returncode, 0, snapshot.stderr)
                self.assertEqual(snapshot.stdout, "first line\n")
                followed = self.cli("logs", "sample", "--follow")
                self.assertEqual(followed.returncode, 0, followed.stderr)
                self.assertEqual(followed.stdout, "first line\nlast line\n")
                stdout, stderr = build.communicate(timeout=20)
                self.assertEqual(build.returncode, 0, stderr)
                result = json.loads(stdout)
                self.assertEqual(result["phase"], "succeeded")
                self.assertEqual(result["artifact"]["image"], IMAGE)
            finally:
                if build.poll() is None:
                    build.kill()
                    build.communicate()

    def test_failed_builder_releases_the_slot_and_keeps_its_log(self):
        self.configure("0", "fail")
        build = self.cli("build", "sample", "--owner", "coordinator")
        self.assertEqual(build.returncode, 1, build.stderr)
        result = json.loads(build.stdout)
        self.assertEqual(result["phase"], "failed")
        self.assertIn("exited 3", result["detail"])
        self.assertIsNone(json.loads(self.cli("list", "sample").stdout)["active"])
        printed = self.cli("logs", "sample", result["id"])
        self.assertEqual(
            (printed.returncode, printed.stdout), (0, "first line\nlast line\n")
        )
        followed = self.cli("logs", "sample", "--follow")
        self.assertEqual(
            (followed.returncode, followed.stdout), (1, "first line\nlast line\n")
        )

    def test_logs_reject_a_build_from_a_custom_runner(self):
        claim = self.cli("claim", "sample", "--owner", "coordinator")
        build_id = json.loads(claim.stdout)["build"]["id"]
        failed = self.cli(
            "fail",
            "sample",
            build_id,
            "--owner",
            "coordinator",
            "--detail",
            "stopped",
            "--confirm-stopped",
        )
        self.assertEqual(failed.returncode, 0, failed.stderr)
        printed = self.cli("logs", "sample", build_id)
        self.assertEqual(printed.returncode, 1)
        self.assertIn("custom build runner", printed.stderr)


TESTER = """
import json, os, subprocess, sys
inputs = json.load(open(os.environ["DEV_QUEUE_INPUTS"]))
print("testing", " ".join(inputs["args"]), file=sys.stderr)
head = subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip()
if head != inputs["revision"]:
    sys.exit("checkout is not the pinned revision")
if sys.argv[1] == "crash":
    sys.exit(3)
if sys.argv[1] == "hang":
    import time
    time.sleep(60)
passed = sys.argv[1] == "pass"
print(json.dumps({"passed": passed, "packages": 2, "failed": [] if passed else ["example/pkg"]}))
"""


class TestRunTest(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name).resolve()
        self.source = self.root / "source"
        self.source.mkdir()
        self.git = ["git", "-c", "user.name=t", "-c", "user.email=t@example.test"]
        subprocess.run(
            [*self.git, "init", "-q", "-b", "main"], cwd=self.source, check=True
        )
        (self.source / "file").write_text("content\n")
        subprocess.run([*self.git, "add", "file"], cwd=self.source, check=True)
        subprocess.run(
            [*self.git, "commit", "-q", "-m", "initial"], cwd=self.source, check=True
        )
        self.revision = subprocess.check_output(
            ["git", "rev-parse", "HEAD"], cwd=self.source, text=True
        ).strip()
        self.tester = self.root / "tester.py"
        self.tester.write_text(TESTER)
        self.config = self.root / "config" / "dev-queue"
        self.config.mkdir(parents=True)
        self.env = {
            **os.environ,
            "XDG_CONFIG_HOME": str(self.config.parent),
            "XDG_STATE_HOME": str(self.root / "state"),
        }

    def configure(self, outcome):
        (self.config / "sample.json").write_text(
            json.dumps(
                {
                    "schema_version": 1,
                    "primary": "sample",
                    "repositories": {"sample": {"url": self.source.as_uri()}},
                    "test_command": [sys.executable, str(self.tester), outcome],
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
            timeout=30,
        )

    def run_test(self, *extra):
        return self.cli(
            "test",
            "sample",
            "--owner",
            "agent",
            "--issue",
            "7",
            "--ref",
            self.revision,
            *extra,
        )

    def test_passing_run_is_recorded_with_its_log_and_default_arguments(self):
        self.configure("pass")
        result = self.run_test()
        self.assertEqual(result.returncode, 0, result.stderr)
        run = json.loads(result.stdout)
        self.assertEqual(
            (run["phase"], run["revision"], run["repo"], run["args"]),
            ("passed", self.revision, "sample", ["-short", "./..."]),
        )
        self.assertEqual(run["outcome"], {"passed": True, "packages": 2, "failed": []})
        status = json.loads(self.cli("status", "sample", run["id"]).stdout)
        self.assertEqual(status["phase"], "passed")
        self.assertEqual(
            json.loads(self.cli("list", "sample").stdout)["tests"][0]["id"], run["id"]
        )
        printed = self.cli("logs", "sample", run["id"])
        self.assertEqual(
            (printed.returncode, printed.stdout), (0, "testing -short ./...\n")
        )
        waited = self.cli("wait", "sample", run["id"])
        self.assertEqual(waited.returncode, 0, waited.stderr)
        # The checkout is removed; only the log stays.
        self.assertFalse((Path(run["log"]).with_suffix("")).exists())

    def test_failing_packages_fail_the_run_and_pass_arguments_through(self):
        self.configure("fail")
        result = self.run_test("--", "-run", "TestX", "./internal/...")
        self.assertEqual(result.returncode, 1, result.stderr)
        run = json.loads(result.stdout)
        self.assertEqual(
            (run["phase"], run["args"]), ("failed", ["-run", "TestX", "./internal/..."])
        )
        self.assertEqual(run["outcome"]["failed"], ["example/pkg"])
        self.assertEqual(self.cli("wait", "sample", run["id"]).returncode, 1)

    def test_a_crashed_runner_fails_without_an_outcome(self):
        self.configure("crash")
        run = json.loads(self.run_test().stdout)
        self.assertEqual(run["phase"], "failed")
        self.assertIsNone(run["outcome"])
        self.assertIn("exited 3", run["detail"])

    def test_a_run_whose_runner_died_is_failed_and_a_live_one_is_kept(self):
        self.configure("hang")
        runner = subprocess.Popen(
            [CLI, "test", "sample", "--owner", "agent", "--issue", "7",
             "--ref", self.revision],
            env=self.env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
            start_new_session=True,
        )
        # Like an agent shell that ends: the whole process group dies.
        kill = lambda: os.killpg(runner.pid, 9)
        self.addCleanup(lambda: runner.poll() is None and kill())
        deadline = time.monotonic() + 20
        tests = []
        while not tests and time.monotonic() < deadline:
            tests = json.loads(self.cli("list", "sample").stdout)["tests"]
            time.sleep(0.2)
        self.assertEqual(len(tests), 1)
        run_id = tests[0]["id"]
        # The runner is alive: list, status and wait leave the run alone.
        listed = json.loads(self.cli("list", "sample").stdout)["tests"]
        self.assertEqual(listed[0]["phase"], "running")
        self.assertEqual(self.cli("wait", "sample", run_id, "--timeout", "1").returncode, 124)
        kill()
        runner.wait()
        status = json.loads(self.cli("status", "sample", run_id).stdout)
        self.assertEqual(status["phase"], "failed")
        self.assertIn("runner process exited", status["detail"])
        self.assertEqual(self.cli("wait", "sample", run_id).returncode, 1)

    def test_a_project_without_a_test_command_is_rejected(self):
        (self.config / "sample.json").write_text(
            json.dumps(
                {
                    "schema_version": 1,
                    "primary": "sample",
                    "repositories": {"sample": {"url": self.source.as_uri()}},
                }
            )
        )
        result = self.run_test()
        self.assertEqual(result.returncode, 1)
        self.assertIn("no test command configured", result.stderr)


def load_queue():
    """Import the dev-queue script as a module for its pure helpers."""
    import importlib.machinery
    import importlib.util

    loader = importlib.machinery.SourceFileLoader("dev_queue", str(CLI))
    module = importlib.util.module_from_spec(
        importlib.util.spec_from_loader("dev_queue", loader)
    )
    loader.exec_module(module)
    return module


class RunCloudHelperTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.q = load_queue()

    def test_dev_version_joins_the_last_release_tag_and_the_short_revision(self):
        revision = "8ed2311429c1bb64eaf0b593789b9f7e0934e6d0"
        self.assertEqual(self.q.dev_version("v0.47.4", revision), "v0.47.4-dev.8ed2311")
        with self.assertRaisesRegex(self.q.QueueError, "not a commit SHA"):
            self.q.dev_version("v0.47.4", "8ed2311")
        with self.assertRaisesRegex(self.q.QueueError, "not a release tag"):
            self.q.dev_version("v0.47.4-rc.1", "a" * 40)

    def test_the_cli_is_built_for_the_workstation_platform(self):
        self.assertEqual(self.q.cli_platform("Darwin", "arm64"), ("darwin", "arm64"))
        self.assertEqual(self.q.cli_platform("Linux", "x86_64"), ("linux", "amd64"))
        with self.assertRaisesRegex(self.q.QueueError, "no dev CLI"):
            self.q.cli_platform("Windows", "AMD64")

    def test_the_sandbox_result_is_the_last_stdout_line(self):
        self.assertEqual(
            self.q.last_json_line('noise\n{"digest":"sha256:abc"}\n'),
            {"digest": "sha256:abc"},
        )
        with self.assertRaisesRegex(self.q.QueueError, "expected a JSON result line"):
            self.q.last_json_line("go: downloading\n")

    def test_the_test_outcome_counts_package_lines_and_names_failed_packages(self):
        output = "ok  \texample/a\t0.2s\n?   \texample/b\t[no test files]\nFAIL\texample/c [build failed]\nFAIL\n"
        outcome = self.q.test_summary(output)
        self.assertEqual(
            (outcome.passed, outcome.packages, outcome.failed),
            (False, 3, ["example/c"]),
        )
        self.assertTrue(self.q.test_summary("ok  \texample/a\t0.2s\n").passed)
        # No package line: nothing ran, which is not a pass.
        self.assertFalse(self.q.test_summary("go: cannot find main module\n").passed)

    def test_server_errors_and_failed_connections_are_transient_rejections_are_not(
        self,
    ):
        def error(status):
            return type("E", (Exception,), {"status": status})()

        self.assertTrue(self.q.transient(error(502)))
        self.assertTrue(self.q.transient(error(0)))
        self.assertFalse(self.q.transient(error(409)))
        self.assertTrue(self.q.transient(ConnectionResetError()))
        self.assertFalse(self.q.transient(ValueError()))


if __name__ == "__main__":
    unittest.main()
