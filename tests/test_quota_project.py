"""Run the SessionStart hook against temporary repositories and private metadata."""

import hashlib
import json
import os
from pathlib import Path
import stat
import subprocess
import sys
import tempfile
import time
import unittest
import uuid

HELPER = Path(__file__).resolve().parents[1] / "scripts" / "quota-project"
ROOT = "12345678-9abc-4def-8123-456789abcdef"


def key(session=ROOT):
    return hashlib.sha256(b"quota-project:v1\0" + session.lower().encode()).hexdigest()


def write(path, data):
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps(data))
    path.chmod(0o600)


@unittest.skipUnless(os.name == "posix", "The optional helper uses POSIX file locking")
class ProjectHookTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.base = Path(tmp.name).resolve()
        self.root = self.base / "checkout"
        self.root.mkdir()
        self.registry = self.base / "registry"
        self.output = self.registry / (key() + ".json")
        self.git("init", "--quiet")
        self.git("remote", "add", "origin", "git@github.com:Owner/My-Repo.git")

    def git(self, *args):
        env = {"HOME": str(self.base), "PATH": os.defpath, "GIT_CONFIG_NOSYSTEM": "1"}
        subprocess.run(["git", "-C", self.root, *args], env=env, check=True, capture_output=True)

    def cli(self, *args, data=""):
        result = subprocess.run([sys.executable, "-B", HELPER, *args], input=data, text=True,
                                capture_output=True, timeout=5, check=True)
        self.assertEqual(result.stderr, "")
        return result.stdout

    def hook(self, cwd=None, session=ROOT, vendis=False, **extra):
        data = {"cwd": str(cwd or self.root), "session_id": session, **extra}
        argv = ["register", "--registry", self.registry]
        if vendis:
            argv += ["--vendis", self.root]
        self.assertEqual(self.cli(*argv, data=json.dumps(data)), "")

    def worktree(self):
        tree = self.base / "sibling"
        self.git("-c", "user.name=Test", "-c", "user.email=t@example.org",
                 "commit", "--allow-empty", "--message=fixture", "--quiet")
        self.git("worktree", "add", "--detach", "--quiet", tree)
        return tree

    def worker(self, tree, *, state="started", session=ROOT, queue="epic", issue=1042):
        marker = {"queue": queue, "issue": issue, "reservation_id": "1" * 32, "branch": "unrelated"}
        reservation = {**marker, "schema_version": 2, "launch_state": state, "launch_exit_code": 0,
                       "worktree_path": str(tree), "session_id": session}
        base = self.root / ".claude/hook-state/v-loop/reservations"
        write(base / marker["reservation_id"] / "reservation.json", reservation)
        if state != "reserved":
            write(tree / "tmp/claude/v-loop/worker.json", marker)

    def seed(self, *args):
        return json.loads(self.cli("seed", "--vendis", self.root, "--registry", self.registry, *args))

    def test_digest_privacy_permissions_and_identify(self):
        self.git("remote", "set-url", "origin", "https://user:secret@github.com/Owner/My-Repo.git?q=private")
        self.hook(session=ROOT.upper(), transcript_path="/do/not/read", title="private")
        expected = {"version": 1, "project": hashlib.sha256(b"quota-repository:v1\0github.com/owner/my-repo").hexdigest(),
                    "owner": "owner", "name": "my-repo"}
        self.assertEqual(json.loads(self.output.read_text()), expected)
        self.assertEqual(json.loads(self.cli("identify", self.root)), expected)
        self.assertEqual(stat.S_IMODE(self.registry.stat().st_mode), 0o700)
        self.assertEqual(stat.S_IMODE(self.output.stat().st_mode), 0o600)

    def test_local_repository_worktrees_and_subdirectories(self):
        self.git("remote", "remove", "origin")
        tree = self.worktree()
        (tree / "subdir").mkdir()
        self.hook(tree / "subdir")
        local = json.loads(self.output.read_text())
        self.assertEqual(local["name"], "checkout")
        self.assertEqual(local, json.loads(self.cli("identify", self.root)))
        self.assertNotIn(str(self.root), self.output.read_text())

    def test_repeated_registration_preserves_first_association(self):
        self.hook(source="startup")
        first = self.output.read_text()
        self.hook(source="compact")
        self.git("remote", "set-url", "origin", "https://github.com/other/my-repo")
        self.hook(source="resume")
        self.assertEqual(first, self.output.read_text())
        self.assertNotEqual(json.loads(first)["project"], json.loads(self.cli("identify", self.root))["project"])

    def test_malformed_hook_unknown_project_and_unsafe_directories_are_silent(self):
        for session in ["not-an-id", None, {}, ROOT + ":agent:123", str(uuid.UUID(int=0))]:
            self.hook(session=session)
        for data in ["not json", "[]", " " * 65537, "{}"]:
            self.assertEqual(self.cli("register", "--registry", self.registry, data=data), "")
        self.hook(self.base)
        self.assertFalse(self.registry.exists())
        self.registry.mkdir(mode=0o755)
        self.registry.chmod(0o755)
        self.hook()
        self.assertFalse(self.output.exists())
        self.registry.chmod(0o700)
        self.output.symlink_to(self.base / "missing")
        self.hook()
        self.assertTrue(self.output.is_symlink())

    def test_marker_matches_exact_session_and_preserves_enrichment(self):
        tree = self.worktree()
        self.worker(tree, queue="bugs")
        self.hook(tree, vendis=True)
        row = json.loads(self.output.read_text())
        self.assertEqual((row["group"], row["issue"]), ("bug", 1042))
        self.hook(self.root)
        self.assertEqual(json.loads(self.output.read_text()), row)
        other = str(uuid.uuid4())
        self.hook(tree, other, vendis=True)
        interactive = json.loads((self.registry / (key(other) + ".json")).read_text())
        self.assertEqual(interactive["project"], row["project"])
        self.assertNotIn("issue", interactive)

    def test_backlog_keeps_issue_and_group(self):
        tree = self.worktree()
        self.worker(tree, queue="backlog")
        self.hook(tree, vendis=True)
        row = json.loads(self.output.read_text())
        self.assertEqual((row["group"], row["issue"]), ("backlog", 1042))

    def test_reserved_issue_needs_real_matching_hook(self):
        tree = self.worktree()
        self.worker(tree, queue="issues", state="reserved")
        self.assertEqual(self.seed("--dry-run"), {"eligible": 0})
        self.assertFalse(self.registry.exists())
        self.hook(tree, vendis=True)
        self.assertEqual(json.loads(self.output.read_text())["group"], "issue")

    def test_interactive_vendis_and_unrelated_projects_need_no_reservation(self):
        self.hook(vendis=True)
        self.assertNotIn("group", json.loads(self.output.read_text()))
        worktree = self.worktree()
        self.worker(worktree, state="failed")
        self.hook(worktree, vendis=True)
        self.assertNotIn("issue", json.loads(self.output.read_text()))
        self.assertEqual(self.seed("--dry-run"), {"eligible": 0})

    def test_seed_only_verified_worktrees_and_never_invents_parents(self):
        tree = self.worktree()
        self.worker(tree)
        self.assertEqual(self.seed("--dry-run"), {"eligible": 1})
        self.assertFalse(self.registry.exists())
        self.hook(tree)
        self.assertNotIn("group", json.loads(self.output.read_text()))
        self.assertEqual(self.seed(), {"eligible": 1, "registered": 1})
        row = json.loads(self.output.read_text())
        self.assertEqual((row["group"], row["issue"]), ("epic", 1042))
        self.assertNotIn("parent", row)
        marker = tree / "tmp/claude/v-loop/worker.json"
        write(marker, {**json.loads(marker.read_text()), "issue": 999})
        self.assertEqual(self.seed("--dry-run"), {"eligible": 0})

    def test_pruning_leaves_unrelated_files_and_long_idle_sessions_alone(self):
        self.registry.mkdir(mode=0o700)
        old = self.registry / ("a" * 64 + ".json")
        idle = self.registry / ("b" * 64 + ".json")
        keep = self.registry / ("c" * 64 + ".json")
        for path, age in [(old, 91 * 86400), (idle, 6 * 3600), (keep, 91 * 86400)]:
            write(path, {} if path == keep else {"version": 1, "project": "d" * 64})
            timestamp = time.time() - age
            os.utime(path, (timestamp, timestamp))
        self.hook()
        self.assertFalse(old.exists())
        self.assertTrue(idle.exists() and keep.exists())


if __name__ == "__main__":
    unittest.main()
