#!/usr/bin/env python3
"""Focused transport and configuration checks for the inbox reminder."""

import email.message
import hashlib
import io
import json
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import agent_mail_hook as hook


class Response(io.BytesIO):
    def __init__(self, data, content_type):
        super().__init__(data)
        self.headers = email.message.Message()
        self.headers["Content-Type"] = content_type


class Opener:
    def __init__(self, response):
        self.response = response

    def open(self, request, timeout):
        return self.response


class HookTests(unittest.TestCase):
    def test_json_and_event_stream_results(self):
        body = json.dumps({"result": {"content": [{"type": "text", "text": "[]"}]}}).encode()
        for data, content_type in ((body, "application/json"),
                                   (b"event: message\ndata: " + body + b"\n\n", "text/event-stream")):
            with self.subTest(content_type=content_type):
                with patch.object(hook.urllib.request, "build_opener", return_value=Opener(Response(data, content_type))):
                    result, _ = hook.call("https://example.invalid/mcp", "test", "tools/call", {})
                self.assertEqual(json.loads(result["content"][0]["text"]), [])

    def test_private_configuration_and_https(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            config = root / ".config/incus-ops/agent-mail-hook.json"
            config.parent.mkdir(parents=True)
            config.write_text(json.dumps({"url": "https://example.invalid/mcp", "tokenCommand": ["/bin/echo"], "projectKey": "/project"}))
            config.chmod(0o600)
            with patch.object(Path, "home", return_value=root):
                self.assertEqual(hook.operator_config()[0], "https://example.invalid/mcp")
                config.chmod(0o644)
                with self.assertRaises(ValueError):
                    hook.operator_config()
                config.chmod(0o600)
                config.write_text(json.dumps({"url": "https://attacker@example.invalid/", "tokenCommand": ["/bin/echo"]}))
                with self.assertRaises(ValueError):
                    hook.operator_config()

    def test_redirect_is_never_followed(self):
        self.assertIsNone(hook.NoRedirect().redirect_request(None, None, 302, "Found", {}, "https://example.invalid"))

    def test_project_mismatch_rejected_before_credentials(self):
        event = io.StringIO(json.dumps({"hook_event_name": "SessionStart", "session_id": "test"}))
        with patch.object(hook.sys, "stdin", event), patch.object(hook, "config", return_value="/other"):
            with patch.object(hook, "operator_config", return_value=("https://example.invalid", ["/bin/echo"], "/allowed")):
                with patch.object(hook.subprocess, "run") as run:
                    with self.assertRaises(ValueError):
                        hook.main()
                    run.assert_not_called()

    def test_state_file_symlink_is_not_followed(self):
        with tempfile.TemporaryDirectory() as directory:
            state = Path(directory) / "incus-ops-agent-mail"
            state.mkdir(mode=0o700)
            target = Path(directory) / "target"
            target.write_text("unchanged")
            state_id = hashlib.sha256(b"/allowed\0test").hexdigest()
            (state / (state_id + ".lock")).symlink_to(target)
            event = io.StringIO(json.dumps({"hook_event_name": "SessionStart", "session_id": "test"}))
            with patch.object(hook.sys, "stdin", event), patch.object(hook, "config", return_value="/allowed"):
                with patch.object(hook, "operator_config", return_value=("https://example.invalid", ["/bin/echo"], "/allowed")):
                    with patch.dict(hook.os.environ, {"XDG_STATE_HOME": directory}):
                        with self.assertRaises(OSError):
                            hook.main()
            self.assertEqual(target.read_text(), "unchanged")


if __name__ == "__main__":
    unittest.main()
