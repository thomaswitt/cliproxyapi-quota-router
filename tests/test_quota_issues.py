"""Exercise the standalone issue sync with an isolated database and fake gh."""

import hashlib
import json
import os
from pathlib import Path
import sqlite3
import subprocess
import sys
import tempfile
import time
import unittest

HELPER = Path(__file__).resolve().parents[1] / "scripts" / "quota-issues"
REPO = "owner/project"
DAY = 86400

FAKE_GH = r'''#!/usr/bin/env python3
import json
from pathlib import Path
import re
import sqlite3
import sys

assert sys.argv[1:] == ["api", "graphql", "--hostname", "github.com", "--input", "-"]
request = json.load(sys.stdin)
assert set(request) == {"query", "variables"}
query = request["query"]
assert "body" not in query and "parent {" in query
repo = "{owner}/{name}".format(**request["variables"])
issues = [int(n) for n in re.findall(r"i(\d+): issue\(number: \1\)", query)]
assert 1 <= len(issues) <= 20
assert query.count(" state ") == 2 * len(issues)
with open("calls", "a") as out:
    print(json.dumps([repo, issues]), file=out)
options = json.loads(Path("options").read_text())
if options.get("expire"):
    with sqlite3.connect("history.db", timeout=0.1) as db:
        db.execute("DELETE FROM project_usage_5m")
if options.get("fail"):
    sys.exit("sensitive diagnostic")
if options.get("invalid"):
    print("sensitive invalid payload")
    sys.exit()
node = {"nameWithOwner": options.get("repo", repo.upper())}
errors = []
for number in issues:
    alias = f"i{number}"
    item = options.get(str(number), {})
    if item is None:
        node[alias] = None
    elif "error" in item:
        node[alias] = None
        errors.append({"type": item["error"], "path": ["repository", alias]})
    else:
        node[alias] = {"number": number, "repository": {"nameWithOwner": repo},
                       "title": f"Title {number}", "state": "OPEN", "parent": None, **item}
print(json.dumps({"data": {"repository": node}, "errors": errors}))
sys.exit(int(bool(errors) or options.get("nonzero", False)))
'''


def project_id(origin):
    return hashlib.sha256(b"quota-repository:v1\0" + origin.encode()).hexdigest()


def parent(number, title="Parent title", repo=REPO, state="OPEN"):
    return {"number": number, "title": title, "state": state, "repository": {"nameWithOwner": repo}}


@unittest.skipUnless(os.name == "posix", "Requires private POSIX files")
class IssueSyncTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name).resolve()
        self.gh = self.root / "fake gh"
        self.gh.write_text(FAKE_GH)
        self.gh.chmod(0o700)
        self.file = self.root / "history.db"
        self.db = sqlite3.connect(self.file)
        self.addCleanup(self.db.close)
        self.file.chmod(0o600)
        self.db.executescript("""
            CREATE TABLE project_usage_5m (
                bucket INTEGER, provider TEXT, project_id TEXT, issue INTEGER, name TEXT, owner TEXT
            );
            CREATE TABLE project_issues (
                project_id TEXT NOT NULL, issue INTEGER NOT NULL, title TEXT NOT NULL,
                parent INTEGER NOT NULL, parent_title TEXT NOT NULL, checked_at INTEGER NOT NULL,
                state TEXT NOT NULL DEFAULT '', parent_state TEXT NOT NULL DEFAULT '',
                state_checked_at INTEGER NOT NULL DEFAULT 0,
                PRIMARY KEY(project_id,issue)
            ) WITHOUT ROWID;
        """)

    def usage(self, issue, repo=REPO, origin=None, provider="claude", age=0):
        owner, name = repo.split("/")
        identity = project_id(origin or "github.com/" + repo)
        self.db.execute("INSERT INTO project_usage_5m VALUES (?,?,?,?,?,?)",
                        ((int(time.time()) - age) // 300, provider, identity, issue, name, owner))

    def sync(self, options=None, repos=(REPO,), path=None, code=0):
        self.db.commit()
        (self.root / "options").write_text(json.dumps(options or {}))
        args = [sys.executable, "-B", HELPER, "--db", path or self.file, "--gh", self.gh]
        for repo in repos:
            args += ["--repo", repo]
        result = subprocess.run(args, cwd=self.root, text=True, capture_output=True, timeout=5,
                                env={"HOME": str(self.root), "PATH": os.path.dirname(sys.executable) + ":" + os.defpath})
        self.assertEqual(result.returncode, code, result)
        self.assertNotIn("sensitive", result.stdout + result.stderr)
        self.assertNotIn("Traceback", result.stderr)

    def calls(self):
        path = self.root / "calls"
        return [json.loads(line) for line in path.read_text().splitlines()] if path.exists() else []

    def issues(self):
        return self.db.execute("SELECT issue,title,parent,parent_title FROM project_issues ORDER BY issue").fetchall()

    def states(self):
        return self.db.execute("SELECT issue,state,parent_state FROM project_issues ORDER BY issue").fetchall()

    def expire(self, seconds=2 * DAY):
        # Age both timestamps together to test expiry, not legacy backfill.
        self.db.execute("UPDATE project_issues SET checked_at=checked_at-?1, state_checked_at=state_checked_at-?1",
                        (seconds,))

    def test_explicit_repos_only_and_verified_active_usage(self):
        self.usage(1)
        self.usage(1, age=DAY)
        self.usage(2, repo="other/project")
        self.usage(3, origin="gitlab.com/" + REPO)
        self.usage(4, origin="local:/example/.git")
        self.usage(5, repo="wrong/name", origin="github.com/" + REPO)
        self.usage(6, age=91 * DAY)
        self.usage(7, age=-DAY)
        self.usage(8, provider="codex")
        self.usage(0)
        self.usage(-1)
        self.usage(2**31)
        self.usage(3.14)
        self.sync(repos=(REPO.upper(), REPO))
        self.assertEqual(self.calls(), [[REPO, [1]]])
        self.sync(repos=(REPO, "other/project"))
        self.assertEqual(self.calls()[-1], ["other/project", [2]])
        self.assertEqual(self.issues(), [(1, "Title 1", 0, ""), (2, "Title 2", 0, "")])

    def test_refresh_new_issue_immediately_and_parent_with_child(self):
        self.usage(10)
        self.sync({10: {"state": "CLOSED", "parent": parent(5)}})
        self.assertEqual(self.issues(), [(10, "Title 10", 5, "Parent title")])
        self.assertEqual(self.states(), [(10, "CLOSED", "OPEN")])
        self.sync()
        self.assertEqual(len(self.calls()), 1)
        self.usage(11)
        self.sync({11: {"parent": parent(6, repo="other/repo")}})
        self.assertEqual(self.calls()[-1], [REPO, [11]])
        self.assertEqual(self.issues()[-1], (11, "Title 11", 0, ""))
        self.assertEqual(self.states()[-1], (11, "OPEN", ""))
        self.expire()
        self.sync({10: {"title": "Changed 🎯", "parent": parent(3, "Changed parent", state="CLOSED")}})
        self.assertEqual(self.issues()[0], (10, "Changed 🎯", 3, "Changed parent"))
        self.assertEqual(self.states()[0], (10, "OPEN", "CLOSED"))
        self.expire()
        self.sync()
        self.assertEqual(self.issues()[0], (10, "Title 10", 0, ""))
        self.assertEqual(self.states()[0], (10, "OPEN", ""))

    def test_refresh_uses_last_known_child_state_and_changes_after_close_or_reopen(self):
        for issue in range(1, 7):
            self.usage(issue)
        self.sync({1: {"parent": parent(10, state="CLOSED")}, 3: {"state": "CLOSED", "parent": parent(11)},
                   4: {"state": "CLOSED"}, 5: None, 6: {"error": "FORBIDDEN"}})
        now = int(time.time())
        ages = [3600, 3540, 2 * DAY, 2 * DAY - 60, DAY, DAY - 60]
        self.db.executemany("UPDATE project_issues SET checked_at=?1, state_checked_at=?1 WHERE issue=?2",
                            [(now - age, n) for n, age in enumerate(ages, start=1)])
        self.sync({1: {"state": "CLOSED"}, 3: {"state": "OPEN"}, 5: None})
        self.assertCountEqual(self.calls()[-1][1], [1, 3, 5])
        self.expire(3600)
        self.sync()
        self.assertCountEqual(self.calls()[-1][1], [2, 3, 4, 6])

    def test_backfills_recent_titles_without_rechecking_complete_issues_or_misses(self):
        for issue in range(1, 5):
            self.usage(issue)
        self.sync({2: {"parent": parent(5)}, 4: None})
        self.db.execute("UPDATE project_issues SET state='' WHERE issue=1")
        self.db.execute("UPDATE project_issues SET parent_state='' WHERE issue=2")
        self.sync({1: {"state": "CLOSED"}, 2: {"parent": parent(5, state="CLOSED")}})
        self.assertEqual(self.calls()[-1], [REPO, [1, 2]])
        self.assertEqual(self.states(), [(1, "CLOSED", ""), (2, "OPEN", "CLOSED"), (3, "OPEN", ""), (4, "", "")])
        self.sync()
        self.assertEqual(len(self.calls()), 2)

    def test_title_only_refresh_invalidates_previous_parent_state(self):
        self.usage(1)
        self.sync({1: {"parent": parent(5, state="CLOSED")}})
        self.db.execute("UPDATE project_issues SET state_checked_at=checked_at-1, parent=6")
        self.sync({1: {"parent": parent(6)}})
        self.assertEqual(self.states(), [(1, "OPEN", "OPEN")])
        self.assertEqual(len(self.calls()), 2)

    def test_partial_response_caches_misses_and_retains_transient_failure(self):
        self.usage(1)
        self.sync({1: {"parent": parent(5)}})
        self.expire()
        for issue in range(2, 6):
            self.usage(issue)
        self.sync({1: {"error": "INTERNAL"}, 2: {"error": "NOT_FOUND"},
                   3: {"error": "FORBIDDEN"}, 5: None}, code=1)
        self.assertEqual(self.issues(), [(1, "Title 1", 5, "Parent title"), (2, "", 0, ""),
                                         (3, "", 0, ""), (4, "Title 4", 0, ""), (5, "", 0, "")])
        self.assertEqual(self.states(), [(1, "OPEN", "OPEN"), (2, "", ""), (3, "", ""), (4, "OPEN", ""), (5, "", "")])
        self.sync()
        self.assertEqual(self.calls()[-1], [REPO, [1]])
        self.expire()
        self.sync()
        self.assertEqual(self.issues()[1], (2, "Title 2", 0, ""))

    def test_failures_do_not_clear_or_refresh_saved_data(self):
        self.usage(42)
        self.sync({42: {"title": "Previous title"}})
        self.expire()
        for options in ({"fail": True}, {"nonzero": True}, {"invalid": True}, {"repo": "wrong/name"}):
            self.sync(options, code=1)
        self.assertEqual(self.issues(), [(42, "Previous title", 0, "")])

    def test_malformed_items_skipped_independently(self):
        invalid = {
            1: {"number": True}, 2: {"number": 3}, 3: {"repository": {"nameWithOwner": "other/repo"}},
            4: {"title": "x\n"}, 5: {"title": " "}, 6: {"title": "x" * 513},
            7: {"parent": parent(7)}, 8: {"parent": parent(9, "")}, 9: {"parent": parent(0)},
            10: {"parent": parent(True)}, 11: {"parent": {}},
            13: {"state": "closed"}, 14: {"parent": parent(5, state=None)}, 15: {"state": []},
        }
        for issue in invalid:
            self.usage(issue)
        self.usage(12)
        self.sync(invalid, code=1)
        self.assertEqual(self.issues(), [(12, "Title 12", 0, "")])

    def test_work_is_bounded_and_inaccessible_issues_leave_room_for_later_ones(self):
        for issue in range(1, 64):
            self.usage(issue)
        self.sync({i: {"error": "NOT_FOUND"} for i in range(1, 61)})
        self.assertEqual([len(batch) for _, batch in self.calls()], [20, 20, 20])
        self.sync()
        self.assertEqual(self.calls()[-1], [REPO, [61, 62, 63]])

    def test_batch_limit_prioritizes_earlier_deadline_over_older_check(self):
        for issue in range(1, 62):
            self.usage(issue)
        self.db.execute("UPDATE project_usage_5m SET bucket=?", (int(time.time()) // 300,))
        self.sync({i: {"state": "CLOSED"} for i in range(1, 61)})
        self.sync()
        self.expire()
        # All 60 closed issues are due now, but #61 has already waited an extra hour.
        self.db.execute("UPDATE project_issues SET checked_at=?1, state_checked_at=?1 WHERE issue=61",
                        (int(time.time()) - 7200,))
        self.sync()
        self.assertEqual(self.calls()[-3][1][0], 61)
        self.sync()
        self.assertEqual(self.calls()[-1], [REPO, [60]])

    def test_expired_history_is_not_resurrected_during_network_request(self):
        self.usage(1)
        self.sync({"expire": True})
        self.assertEqual(len(self.calls()), 1)
        self.assertEqual(self.issues(), [])

    def test_requires_existing_private_database_and_valid_allowlist(self):
        self.usage(1)
        self.sync(repos=(), code=2)
        self.sync(repos=("bad/name;rm",), code=2)
        self.sync(repos=tuple(f"owner/a{i}" for i in range(9)), code=2)
        missing = self.root / "missing"
        self.sync(path=missing, code=1)
        self.assertFalse(missing.exists())
        link = self.root / "link"
        link.symlink_to(self.file)
        self.sync(path=link, code=1)
        self.file.chmod(0o644)
        self.sync(code=1)
        self.file.chmod(0o600)
        self.db.execute("DROP TABLE project_issues")
        self.sync(code=1)
        self.assertEqual(self.calls(), [])


if __name__ == "__main__":
    unittest.main()
