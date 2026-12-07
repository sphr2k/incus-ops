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
    {"name": name, "run_id": 91, "head_sha": MERGE, "run_attempt": 2, "status": "completed", "conclusion": "success"}
    for name in ("artifact-comparison", "broker-rpc (fresh)", "broker-rpc (status)", "broker-rpc (upgrade)")
]


class NativeEvidenceTest(unittest.TestCase):
    def proof(self, run=None, jobs=None, value="91", next_run=None, total_count=None):
        reads = 0

        def api(endpoint, paginate=False):
            nonlocal reads
            if endpoint.endswith("/runs/91"):
                reads += 1
                if reads == 2 and next_run is not None:
                    return next_run
                return RUN if run is None else run
            self.assertTrue(paginate)
            self.assertTrue(endpoint.endswith("/runs/91/jobs?filter=all&per_page=100"))
            found = JOBS if jobs is None else jobs
            count = len(found) if total_count is None else total_count
            return [{"jobs": found[:2], "total_count": count}, {"jobs": found[2:], "total_count": count}]

        verify.__globals__["api"] = api
        return verify(REPO, 42, MERGE, value)

    def test_exact_merge_and_attempt(self):
        self.assertEqual(self.proof(), "https://github.com/example/incus-ops/actions/runs/91/attempts/2")

    def test_partial_rerun_retains_earlier_green_jobs(self):
        older = [{**job, "run_attempt": 1} for job in JOBS]
        older[-1]["conclusion"] = "failure"
        self.assertEqual(self.proof(jobs=[JOBS[-1], *older]), self.proof())

    def test_latest_failure_or_skip_supersedes_success(self):
        older = [{**job, "run_attempt": 1} for job in JOBS]
        for conclusion in ("failure", "skipped"):
            with self.subTest(conclusion=conclusion), self.assertRaises(ValueError):
                self.proof(jobs=[*older, {**JOBS[-1], "conclusion": conclusion}])

    def test_rejects_wrong_job_provenance(self):
        for key, value in {"head_sha": "b" * 40, "run_id": 92, "run_attempt": 3, "status": "in_progress"}.items():
            with self.subTest(key=key), self.assertRaises(ValueError):
                self.proof(jobs=[*JOBS[:-1], {**JOBS[-1], key: value}])

    def test_rejects_missing_duplicate_or_truncated_jobs(self):
        for jobs in (JOBS[:-1], [*JOBS, JOBS[-1]]):
            with self.subTest(jobs=jobs), self.assertRaises(ValueError):
                self.proof(jobs=jobs)
        with self.assertRaises(ValueError):
            self.proof(total_count=len(JOBS)+1)

    def test_fails_if_new_attempt_appears_while_reading_jobs(self):
        with self.assertRaises(ValueError):
            self.proof(next_run={**RUN, "run_attempt": 3, "status": "in_progress"})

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
