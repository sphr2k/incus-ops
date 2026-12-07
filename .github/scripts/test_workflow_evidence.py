from pathlib import Path
from runpy import run_path
import unittest
from unittest.mock import patch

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
    def proof(self, run=None, jobs=None, value="91", next_run=None, total_count=None, fixture_only=False):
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
        return verify(REPO, 42, MERGE, value, fixture_only=fixture_only)

    def test_exact_merge_and_attempt(self):
        self.assertEqual(self.proof(), "https://github.com/example/incus-ops/actions/runs/91/attempts/2")

    def test_fixture_proof_requires_explicit_skip_and_all_native_jobs(self):
        fixture_jobs = [{**JOBS[0], "conclusion": "skipped"}, *JOBS[1:]]
        self.assertEqual(self.proof(jobs=fixture_jobs, fixture_only=True), self.proof())
        with self.assertRaises(ValueError):
            self.proof(jobs=fixture_jobs)
        for jobs in (JOBS, fixture_jobs[1:], fixture_jobs[:-1]):
            with self.subTest(jobs=jobs), self.assertRaises(ValueError):
                self.proof(jobs=jobs, fixture_only=True)

    def test_fixture_path_scope(self):
        fixture_only = verify.__globals__["native_fixture_only"]
        fixture = "projects/incus-ops/.ci/broker-control-rpc/lifecycle/main.go"
        self.assertTrue(fixture_only([fixture]))
        self.assertFalse(fixture_only([fixture, "projects/incus-ops/main.go"]))
        self.assertFalse(fixture_only([]))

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


class QualificationEvidenceTest(unittest.TestCase):
    def proof(self, receipt_override=None, release_override=None, attempts=(3, 1, 1, 3)):
        protected = "b" * 40
        receipt = {
            "version": 1, "repository": 42, "run": 92, "attempt": 1, "revision": protected,
            "source": MERGE, "release": "v0.4.0", "index": "sha256:" + "a" * 64,
            "platform": "sha256:" + "b" * 64,
            "binaries": {name: "c" * 64 for name in ("incus-ops", "incus-ops-runtime", "incus-ops-init")},
        }
        published = {
            "tag_name": "v0.4.0", "target_commitish": MERGE,
            "immutable": True, "draft": False, "prerelease": False,
        }
        scope = verify.__globals__
        with patch.dict(scope, {
            "on_main": lambda *args: True,
            "native_run": unittest.mock.Mock(side_effect=attempts),
            "api": lambda *args: {**published, **(release_override or {})},
        }):
            links = scope["qualification_proof"](
                REPO, 42, MERGE, protected, "91", "92", {**receipt, **(receipt_override or {})},
            )
            original, qualification, *_ = scope["native_run"].call_args_list
            self.assertEqual(original.kwargs["failed"], "broker-rpc (upgrade)")
            self.assertEqual(original.args[2], MERGE)
            self.assertEqual(qualification.kwargs["event"], "workflow_dispatch")
            self.assertTrue(qualification.kwargs["same_attempt"])
            self.assertEqual(qualification.args[2], protected)
            return links

    def test_exact_release_qualification(self):
        self.assertEqual(self.proof(), (
            "https://github.com/example/incus-ops/actions/runs/91/attempts/3",
            "https://github.com/example/incus-ops/actions/runs/92/attempts/1",
        ))

    def test_rejects_unrelated_or_incomplete_receipts(self):
        for key, value in {
            "source": "c" * 40, "revision": "c" * 40, "run": 93, "attempt": 2, "repository": 43,
            "platform": "linux/amd64", "binaries": {"incus-ops": "c" * 64}, "release": "branch/main",
        }.items():
            with self.subTest(key=key), self.assertRaises(ValueError):
                self.proof(receipt_override={key: value})

    def test_rejects_unpublished_or_unrelated_release(self):
        for key, value in {"immutable": False, "draft": True, "target_commitish": "c" * 40}.items():
            with self.subTest(key=key), self.assertRaises(ValueError):
                self.proof(release_override={key: value})

    def test_rejects_retry_after_reading_receipt(self):
        with self.assertRaises(ValueError):
            self.proof(attempts=(3, 1, 2, 3))


if __name__ == "__main__":
    unittest.main()
