import datetime
import hashlib
import json
import os
import tempfile
import unittest
from unittest import mock

import agent_mail_lease as lease


class FakeClient:
    def __init__(self, identity, now):
        self.identity = identity
        self.now = now
        self.renewed = []

    def operator_config(self):
        return "https://example.invalid/mcp", ["/bin/true"], "/test/project"

    def config(self, key):
        return "/test/project"

    def initialized(self, *args):
        pass

    def call(self, url, token, method, params, session=None):
        if method == "initialize":
            return {}, "session"
        if method == "resources/read":
            dt = lambda t: datetime.datetime.fromtimestamp(t, datetime.timezone.utc).isoformat()
            payload = {"complete": True, "project": {"human_key": "/test/project"}, "reservations": [
                {"id": 12, "agent": self.identity, "created_ts": dt(self.now - 90),
                 "expires_ts": dt(self.now + 10), "released_ts": None},
                {"id": 13, "agent": "another-agent", "created_ts": dt(self.now - 90),
                 "expires_ts": dt(self.now + 10), "released_ts": None}]}
            return {"contents": [{"text": json.dumps(payload)}]}, session
        if params["name"] == "ensure_project":
            return {"content": [{"text": json.dumps({"human_key": "/test/project", "slug": "test-project"})}]}, session
        self.renewed.append(params["arguments"])
        dt = datetime.datetime.fromtimestamp(self.now + 70, datetime.timezone.utc).isoformat()
        return {"content": [{"text": json.dumps({"renewed": 1, "file_reservations": [{"id": 12, "new_expires_ts": dt}]})}]}, session


def event():
    session = "test-session"
    identity = "codex-" + hashlib.sha256(session.encode()).hexdigest()[:24]
    return {"hook_event_name": "PostToolUse", "session_id": session, "turn_id": "test-turn",
            "tool_name": "mcp__agent_mail__file_reservation_paths",
            "tool_input": {"agent_name": identity, "project_key": "/test/project"},
            "tool_response": {"content": [{"type": "text", "text": json.dumps({"granted": [{"id": 12}, {"id": 13}]})}]}}, identity


class LeaseTests(unittest.TestCase):
    def test_stop_prevents_late_worker(self):
        data, _ = event()
        with tempfile.TemporaryDirectory() as home, mock.patch.dict(os.environ, HOME=home):
            lease.run({**data, "hook_event_name": "Stop"})
            with mock.patch.object(lease, "load_client", side_effect=AssertionError("late worker ran")):
                lease.run(data)

    def test_renews_only_granted_and_session_owned_then_stops(self):
        data, identity = event()
        client = FakeClient(identity, 1700000000)
        with tempfile.TemporaryDirectory() as home, mock.patch.dict(os.environ, HOME=home), \
             mock.patch.object(lease, "load_client", return_value=client), \
             mock.patch.object(lease.time, "time", return_value=client.now), \
             mock.patch.object(lease.subprocess, "run", return_value=mock.Mock(stdout="token")), \
             mock.patch.object(lease.time, "sleep", side_effect=lambda _: lease.run({**data, "hook_event_name": "Stop"})):
            lease.run(data)
        self.assertEqual([x["file_reservation_ids"] for x in client.renewed], [[12]])

    def test_uncertain_renew_does_not_retry(self):
        data, identity = event()
        client = FakeClient(identity, 1700000000)
        original = client.call
        def fail(url, token, method, params, session=None):
            result = original(url, token, method, params, session)
            if method == "tools/call" and params["name"] == "renew_file_reservations":
                raise TimeoutError()
            return result
        client.call = fail
        with tempfile.TemporaryDirectory() as home, mock.patch.dict(os.environ, HOME=home), \
             mock.patch.object(lease, "load_client", return_value=client), \
             mock.patch.object(lease.time, "time", return_value=client.now), \
             mock.patch.object(lease.subprocess, "run", return_value=mock.Mock(stdout="token")):
            with self.assertRaises(TimeoutError):
                lease.run(data)
            lease.run(data)
        self.assertEqual(len(client.renewed), 1)

    def test_expiry_near_absolute_cap_is_not_renewed(self):
        data, identity = event()
        client = FakeClient(identity, 1700000000)
        original = client.call
        def near_cap(url, token, method, params, session=None):
            result, sid = original(url, token, method, params, session)
            if method == "resources/read":
                snapshot = json.loads(result["contents"][0]["text"])
                snapshot["reservations"][0]["created_ts"] = datetime.datetime.fromtimestamp(client.now - 875, datetime.timezone.utc).isoformat()
                result["contents"][0]["text"] = json.dumps(snapshot)
            return result, sid
        client.call = near_cap
        with tempfile.TemporaryDirectory() as home, mock.patch.dict(os.environ, HOME=home), \
             mock.patch.object(lease, "load_client", return_value=client), \
             mock.patch.object(lease.time, "time", return_value=client.now), \
             mock.patch.object(lease.subprocess, "run", return_value=mock.Mock(stdout="token")):
            lease.run(data)
        self.assertEqual(client.renewed, [])

    def test_rejects_similar_foreign_tool_name(self):
        data, _ = event()
        data["tool_name"] = "mcp__other__file_reservation_paths"
        with tempfile.TemporaryDirectory() as home, mock.patch.dict(os.environ, HOME=home), \
             mock.patch.object(lease, "load_client", side_effect=AssertionError("foreign tool accepted")):
            lease.run(data)

    def test_rejects_wrong_owner_before_loading_credentials(self):
        data, _ = event()
        data["tool_input"]["agent_name"] = "someone-else"
        with tempfile.TemporaryDirectory() as home, mock.patch.dict(os.environ, HOME=home), \
             mock.patch.object(lease, "load_client", side_effect=AssertionError("credentials accessed")):
            lease.run(data)


if __name__ == "__main__":
    unittest.main()
