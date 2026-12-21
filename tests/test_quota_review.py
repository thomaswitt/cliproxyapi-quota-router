"""Exercise the local review hook using synthetic worker digests and redacted errors."""

import hashlib
import json
import os
from pathlib import Path
import runpy
import stat
import subprocess
import sys
import tempfile
import time
from types import SimpleNamespace
import unittest
from unittest import mock

HELPER = Path(__file__).resolve().parents[1] / "scripts" / "quota-review"
SESSION = "12345678-9abc-4def-8123-456789abcdef"
SECOND = "12345678-9abc-4def-8123-456789abcdee"
ROW = {"version": 1, "project": "a" * 64, "name": "example", "group": "epic", "issue": 1234}
RENDERED = """∷ API Error: Opus 5.5's safeguards flagged this
  message (https://www.anthropic.com/legal/aup).

  It looked like a request for Claude's internal
  reasoning. [redacted]

  [redacted]

  https://code.claude.com/docs/en/errors#safeguards-fl
  agged-a-request-for-claudes-reasoning

  Details: `[reasoning_extraction]`

  Message ID: [redacted]"""
PROXY = "claude refusal (reasoning_extraction)"


def key(session=SESSION):
    return hashlib.sha256(b"quota-project:v1\0" + session.lower().encode()).hexdigest()


@unittest.skipUnless(os.name == "posix", "Review markers use POSIX file locking")
class ReviewHookTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.home = Path(tmp.name).resolve()
        self.registry = self.home / "registry"
        self.directory = self.home / "review"
        self.registry.mkdir(mode=0o700)
        self.entry = self.registry / (key() + ".json")
        self.hold = self.directory / (key() + ".hold")
        self.done = self.directory / (key() + ".reviewed")
        self.register()

    def register(self, session=SESSION, **updates):
        path = self.registry / (key(session) + ".json")
        path.write_text(json.dumps({**ROW, **updates}))
        path.chmod(0o600)

    def cli(self, *args, data="", ok=True, defaults=False):
        command = [sys.executable, "-B", HELPER, *args]
        if not defaults:
            command.extend(["--registry", self.registry, "--directory", self.directory])
        result = subprocess.run(command, input=data, text=True, capture_output=True, timeout=5,
                                env={"HOME": str(self.home), "PATH": os.defpath})
        self.assertEqual(result.returncode == 0, ok, result.stderr)
        if ok:
            self.assertEqual(result.stderr, "")
        self.assertNotIn(SESSION, result.stderr + result.stdout)
        return result.stdout

    def hook(self, kind, session=SESSION, **extra):
        payload = {"hook_event_name": kind, "session_id": session, **extra}
        return self.cli("hook", data=json.dumps(payload))

    def send_failure(self, text=RENDERED, kind="invalid_request", **extra):
        output = self.hook("StopFailure", error=kind, last_assistant_message=text, **extra)
        self.assertEqual(output, "")

    def assert_private(self, path):
        self.assertEqual(stat.S_IMODE(path.stat().st_mode), 0o600)
        self.assertEqual(path.read_bytes(), b"")

    def test_rendered_error_blocks_scheduled_and_manual_prompts_without_registration(self):
        self.assertEqual(RENDERED.splitlines()[11].strip(), "Details: `[reasoning_extraction]`")
        self.send_failure(session=SESSION.upper(), transcript_path="/do/not/read")
        self.assert_private(self.hold)
        self.assertEqual(stat.S_IMODE(self.directory.stat().st_mode), 0o700)
        self.assertEqual(list(self.directory.iterdir()), [self.hold])
        self.assertIn(f"{key()}\texample #1234 (epic)", self.cli("list"))
        self.entry.unlink()
        self.assertIn(key(), self.cli("list"))
        for source in ("scheduled_task_fire", "user", "queued"):
            block = self.hook("UserPromptSubmit", source=source, prompt="/loop private request")
            self.assertNotIn("private request", block)
            decision = json.loads(block)
            self.assertEqual(decision["decision"], "block")
            self.assertIn("manual review", decision["reason"])
            self.assertEqual(decision["hookSpecificOutput"],
                             {"hookEventName": "UserPromptSubmit", "suppressOriginalPrompt": True})
        self.assertEqual(self.hook("UserPromptSubmit", session=SECOND), "")
        self.cli("reviewed", key())
        self.assert_private(self.done)
        self.assertEqual(self.hook("UserPromptSubmit"), "")

    def test_confirmed_latest_error_formats_only(self):
        for text in (PROXY, "API Error: 400 " + PROXY + ": [redacted]",
                     "API Error: [redacted]\n\nDetails: [reasoning_extraction]",
                     "API Error: 429 old error\n" + RENDERED.replace("\n", "\r\n"),
                     "API Error: [redacted]\n\nDetails:\n  `[reasoning_extrac\n  tion]`"):
            with self.subTest(text=text):
                self.send_failure(text, "unknown")
                self.assert_private(self.hold)
                self.cli("reviewed", key())
        self.send_failure(None, error_details="400 " + PROXY)
        self.assert_private(self.hold)

    def test_unrelated_failures_never_hold_workers(self):
        for text in (RENDERED + "\n\n∷ API Error: 429 weekly reserve", "API Error: 529 " + PROXY,
                     RENDERED + "\n❯ next prompt", "API Error: 400 unrelated quote " + PROXY,
                     "API Error: 400 " + PROXY + " and some text", "API Error: [reasoning_extraction]",
                     "API Error: 400\nDetails: `[reasoning_extraction]` is an example",
                     RENDERED + "\nDetails: [other]", "API Error: 400\nDetails: [other]", ["invalid"]):
            self.send_failure(text, error_details=PROXY)
        for kind in ("rate_limit", "server_error", "authentication_failed", "billing_error"):
            self.send_failure(kind=kind)
        self.hook("Stop", last_assistant_message=RENDERED)
        self.hook("UserPromptSubmit", prompt=RENDERED)
        self.assertFalse(self.directory.exists())

    def test_invalid_hook_inputs_and_unregistered_sessions_are_silent(self):
        for raw in ("", "no json", "[]", "{}", "[" * 2000):
            self.assertEqual(self.cli("hook", data=raw), "")
        for session in (None, {}, "0" * 36, "00000000-0000-0000-0000-000000000000",
                        SESSION + ":agent:123", SECOND):
            self.send_failure(session=session)
        for fields in ({"group": ""}, {"group": "unknown"}, {"group": []}, {"project": "bad"},
                       {"issue": True}, {"name": "../x"}, {"parent": ROW["issue"]}, {"version": 2}):
            self.register(**fields)
            self.send_failure()
        self.register(group="")
        self.cli("hold", key(), ok=False)
        self.register()
        os.utime(self.entry, (1, 1))
        self.send_failure()
        self.entry.chmod(0o644)
        os.utime(self.entry)
        self.send_failure()
        self.entry.unlink()
        self.entry.symlink_to(self.home / "untrusted")
        self.send_failure()
        self.assertFalse(self.directory.exists())

    def test_manual_review_releases_only_one_worker_and_preserves_cutoff(self):
        self.register(SECOND, group="micro", issue=0)
        self.assertEqual(self.cli("list"), "")
        for digest in (key(), key(SECOND)):
            self.cli("hold", digest)
        before = self.hold.stat()
        self.cli("hold", key())
        self.assertEqual(self.hold.stat().st_ino, before.st_ino)
        os.utime(self.hold, (1, 1))
        started = time.time()
        self.cli("reviewed", key())
        self.assert_private(self.done)
        cutoff = self.done.stat().st_mtime_ns
        self.assertGreaterEqual(self.done.stat().st_mtime, started - 1)
        self.cli("reviewed", key(), ok=False)
        self.assertNotIn(key(), self.cli("list"))
        self.assertIn(key(SECOND), self.cli("list"))
        self.assertEqual(self.hook("UserPromptSubmit"), "")
        self.assertTrue(self.hook("UserPromptSubmit", session=SECOND))
        self.send_failure()
        self.assert_private(self.hold)
        self.assertEqual(self.done.stat().st_mtime_ns, cutoff)
        self.cli("reviewed", key())
        self.assertGreater(self.done.stat().st_mtime_ns, cutoff)

    def test_release_does_not_clear_a_replacement_hold_while_waiting_for_lock(self):
        helper = runpy.run_path(str(HELPER))
        self.cli("hold", key())
        args = SimpleNamespace(directory=self.directory, digest=key())

        def replace_before_lock(fd, op):
            self.hold.rename(self.done)
            self.hold.touch(mode=0o600)

        with mock.patch.object(helper["fcntl"], "flock", side_effect=replace_before_lock):
            with self.assertRaisesRegex(ValueError, "changed hold"):
                helper["reviewed"](args)
        self.assert_private(self.hold)
        self.assertTrue(self.hook("UserPromptSubmit"))

    def test_release_cutoff_precedes_concurrent_refusal(self):
        helper = runpy.run_path(str(HELPER))
        self.cli("hold", key())
        args = SimpleNamespace(directory=self.directory, digest=key())
        ticks = [1_000_000_000]

        def while_locked(fd, op):
            ticks[0] += 5_000_000_000

        with mock.patch.object(helper["time"], "time_ns", side_effect=lambda: ticks[0]), \
                mock.patch.object(helper["fcntl"], "flock", side_effect=while_locked):
            helper["reviewed"](args)
        self.assertEqual(self.done.stat().st_mtime_ns, 1_000_000_000)

    def test_unsafe_targets_are_never_followed_or_overwritten(self):
        for bad in (key()[:63], "../" + key(), key().upper()):
            self.cli("hold", bad, ok=False)
        other = self.home / "elsewhere"
        other.mkdir(mode=0o700)
        self.directory.symlink_to(other)
        self.send_failure()
        self.assertFalse(list(other.iterdir()))
        self.directory.unlink()
        self.directory.mkdir(mode=0o700)
        target = other / "private"
        target.write_text("untouched")
        self.hold.symlink_to(target)
        self.send_failure()
        self.cli("reviewed", key(), ok=False)
        self.assertTrue(self.hold.is_symlink())
        self.hold.unlink()
        self.cli("hold", key())
        self.done.symlink_to(target)
        self.cli("reviewed", key(), ok=False)
        self.assertTrue(self.done.is_symlink())
        self.assert_private(self.hold)
        self.assertEqual(target.read_text(), "untouched")

    def test_default_paths_match_the_local_registry(self):
        base = self.home / ".local/share/weekly-quota-router"
        base.mkdir(parents=True)
        self.registry.rename(base / "projects")
        self.cli("hold", key(), defaults=True)
        self.assert_private(base / "review" / self.hold.name)


if __name__ == "__main__":
    unittest.main()
