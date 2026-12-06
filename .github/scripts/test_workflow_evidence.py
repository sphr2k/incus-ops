from pathlib import Path
from runpy import run_path
import unittest

verify = run_path(str(Path(__file__).with_name("workflow-evidence.py")))["native_merge_proof"]
REPO = "example/incus-ops"
MERGE = "a" * 40
RUN = {
    "id": 91,
    "path": ".github/workflows/broker-control-rpc.yml",
    "event": "push",
    "head_branch": "main",
    "head_sha": MERGE,
    "head_repository": {"id": 42},
    "run_attempt": 2,
    "status": "completed",
    "conclusion": "success",
}
JOBS = [
    {"name": name, "conclusion": "success"}
    for name in ("artifact-comparison", "broker-rpc (fresh)", "broker-rpc (status)", "broker-rpc (upgrade)")
]


class NativeEvidenceTest(unittest.TestCase):
    def proof(self, run=None, jobs=None, value="91"):
        def api(endpoint, paginate=False):
            if endpoint.endswith("/runs/91"):
                return RUN if run is None else run
            self.assertTrue(paginate)
            self.assertTrue(endpoint.endswith("/runs/91/attempts/2/jobs?per_page=100"))
            return [{"jobs": JOBS if jobs is None else jobs}]

        verify.__globals__["api"] = api
        return verify(REPO, 42, MERGE, value)

    def test_exact_merge_and_attempt(self):
        self.assertEqual(self.proof(), "https://github.com/example/incus-ops/actions/runs/91/attempts/2")

    def test_rejects_other_source_or_untrusted_run(self):
        for key, value in {
            "head_sha": "b" * 40,
            "head_repository": {"id": 43},
            "head_branch": "topic",
            "event": "pull_request",
            "path": ".github/workflows/other.yml",
            "conclusion": "failure",
        }.items():
            with self.subTest(key=key), self.assertRaises(ValueError):
                self.proof(run={**RUN, key: value})

    def test_rejects_skipped_checkpoint_and_invalid_input(self):
        with self.assertRaises(ValueError):
            self.proof(jobs=[*JOBS[:-1], {**JOBS[-1], "conclusion": "skipped"}])
        with self.assertRaises(ValueError):
            self.proof(value="91/jobs")


if __name__ == "__main__":
    unittest.main()
