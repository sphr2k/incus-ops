#!/usr/bin/env python3
# /// script
# requires-python = ">=3.9"
# dependencies = []
# ///
"""Bounded, best-effort renewal for leases acquired during one Codex turn.

This is not a turn-liveness detector. See docs/agents/agent-mail.md.
"""
import datetime
import fcntl
import hashlib
import types
import json
import os
import stat
import subprocess
import sys
import time
from pathlib import Path

HOOK_SHA = "a066bccbf8404f8a75d2d4821a36bd12189dddbe3cd47a90101a9a13b6ef239e"
MAX_LIFETIME = 900
EXTENSION = 60
POLL = 20


def load_client():
    path = Path.home() / (".local/lib/incus-ops/agent_mail_hook-" + HOOK_SHA + ".py")
    data = path.read_bytes()
    if hashlib.sha256(data).hexdigest() != HOOK_SHA:
        raise ValueError("unexpected client digest")
    module = types.ModuleType("agent_mail_hook")
    exec(compile(data, str(path), "exec"), module.__dict__)
    return module


def state_directory():
    path = Path.home() / ".local/state/incus-ops-agent-mail/lease-turns"
    path.mkdir(mode=0o700, parents=True, exist_ok=True)
    fd = os.open(path, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    info = os.fstat(fd)
    if info.st_uid != os.getuid() or stat.S_IMODE(info.st_mode) & 0o077:
        os.close(fd)
        raise ValueError("unsafe state directory")
    return fd


def secure_file(directory, name):
    fd = os.open(name, os.O_RDWR | os.O_CREAT | os.O_NOFOLLOW, 0o600, dir_fd=directory)
    info = os.fstat(fd)
    if not stat.S_ISREG(info.st_mode) or info.st_uid != os.getuid() or stat.S_IMODE(info.st_mode) & 0o077:
        os.close(fd)
        raise ValueError("unsafe state file")
    return fd


def stopped(directory, key):
    try:
        fd = os.open(key + ".stop", os.O_RDONLY | os.O_NOFOLLOW, dir_fd=directory)
    except FileNotFoundError:
        return False
    os.close(fd)
    return True


def stop(directory, key):
    fd = secure_file(directory, key + ".stop")
    os.close(fd)


def timestamp(value):
    result = datetime.datetime.fromisoformat(value.replace("Z", "+00:00"))
    if result.tzinfo is None:
        raise ValueError("timestamp lacks timezone")
    return result.timestamp()


def tool_result(event):
    result = event.get("tool_response")
    if not isinstance(result, dict) or result.get("isError"):
        return []
    content = result.get("content", [])
    if len(content) != 1 or content[0].get("type") != "text":
        return []
    payload = json.loads(content[0]["text"])
    granted = payload.get("granted", [])
    return [item["id"] for item in granted
            if isinstance(item, dict) and type(item.get("id")) is int and item["id"] > 0]


def run(event):
    session, turn = event.get("session_id"), event.get("turn_id")
    if not isinstance(session, str) or not session or not isinstance(turn, str) or not turn:
        return
    identity = "codex-" + hashlib.sha256(session.encode()).hexdigest()[:24]
    key = hashlib.sha256((session + "\0" + turn).encode()).hexdigest()
    directory = state_directory()
    try:
        if event.get("hook_event_name") in ("Stop", "Interrupt"):
            stop(directory, key)
            return
        if event.get("hook_event_name") != "PostToolUse" or event.get("tool_name") != "mcp__agent_mail__file_reservation_paths":
            return
        args = event.get("tool_input", {})
        if args.get("agent_name") != identity:
            return
        ids = tool_result(event)
        if not ids or stopped(directory, key):
            return
        client = load_client()
        url, command, project = client.operator_config()
        if client.config("projectKey") != project or args.get("project_key") != project:
            return
        locks = []
        runtime_deadline = time.monotonic() + MAX_LIFETIME
        for lease_id in sorted(set(ids)):
            lease_key = hashlib.sha256((project + "\0" + str(lease_id)).encode()).hexdigest()
            fd = secure_file(directory, lease_key + ".lock")
            try:
                fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
                if stopped(directory, lease_key):
                    os.close(fd)
                    continue
                locks.append((lease_id, fd, lease_key))
            except BlockingIOError:
                os.close(fd)
        if not locks:
            return
        try:
            token = subprocess.run(command, capture_output=True, text=True, cwd="/",
                                   env={"HOME": str(Path.home()), "PATH": "/usr/bin:/bin"},
                                   timeout=3, check=True).stdout.strip()
            if not token:
                return
            _, sid = client.call(url, token, "initialize", {"protocolVersion": "2025-03-26", "capabilities": {},
                                  "clientInfo": {"name": "incus-ops-lease-hook", "version": "1"}})
            client.initialized(url, token, sid)
            result, sid = client.call(url, token, "tools/call", {"name": "ensure_project", "arguments": {"human_key": project}}, sid)
            project_data = json.loads(result["content"][0]["text"])
            slug = project_data["slug"]
            if project_data["human_key"] != project or not all(c.isalnum() or c in "-_" for c in slug):
                return
            active = {item[0] for item in locks}
            while active and time.monotonic() < runtime_deadline and not stopped(directory, key):
                result, sid = client.call(url, token, "resources/read", {"uri": "resource://file_reservations/" + slug + "?snapshot=true&active_only=true&format=json"}, sid)
                snapshot = json.loads(result["contents"][0]["text"])
                if not snapshot.get("complete") or snapshot["project"]["human_key"] != project:
                    return
                now = time.time()
                candidates = {}
                for lease in snapshot["reservations"]:
                    lease_id = lease.get("id")
                    if lease_id in active and lease.get("agent") == identity and not lease.get("released_ts"):
                        expires = timestamp(lease["expires_ts"])
                        deadline = timestamp(lease["created_ts"]) + MAX_LIFETIME
                        if expires > now and now < deadline and expires + EXTENSION <= deadline:
                            candidates[lease_id] = (expires, deadline)
                active.intersection_update(candidates)
                for lease_id, (expires, deadline) in candidates.items():
                    now = time.time()
                    if time.monotonic() >= runtime_deadline or stopped(directory, key):
                        return
                    if now >= expires or now + EXTENSION > deadline:
                        continue
                    if expires - now <= EXTENSION:
                        # No retry on an uncertain RPC: the server extends from the old expiry.
                        lease_key = next(item[2] for item in locks if item[0] == lease_id)
                        # Persist uncertainty before the RPC, including process death.
                        stop(directory, lease_key)
                        try:
                            renewed, sid = client.call(url, token, "tools/call", {"name": "renew_file_reservations", "arguments": {
                                "project_key": project, "agent_name": identity,
                                "file_reservation_ids": [lease_id], "extend_seconds": EXTENSION}}, sid)
                            payload = json.loads(renewed["content"][0]["text"])
                            records = payload["file_reservations"]
                            if payload["renewed"] != 1 or len(records) != 1 or records[0]["id"] != lease_id:
                                raise ValueError("unexpected renewal response")
                            actual = timestamp(records[0]["new_expires_ts"])
                            if actual <= expires or actual > deadline:
                                raise ValueError("renewal expiry outside bounds")
                            os.unlink(lease_key + ".stop", dir_fd=directory)
                        except Exception:
                            # An ambiguous result must not be retried by a later helper.
                            stop(directory, lease_key)
                            raise
                if active:
                    time.sleep(POLL)
        finally:
            for _, fd, _ in locks:
                os.close(fd)
    finally:
        os.close(directory)


if __name__ == "__main__":
    try:
        run(json.load(sys.stdin))
    except Exception:
        # Never include credentials, hook input or server output.
        print(json.dumps({"systemMessage": "Agent Mail lease helper stopped; verify reservation expiry."}))
