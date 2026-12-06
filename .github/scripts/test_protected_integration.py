import runpy
import unittest
from pathlib import Path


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


if __name__ == "__main__":
    unittest.main()
