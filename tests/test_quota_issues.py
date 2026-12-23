"""Exercise the standalone issue sync with an isolated database and fake gh."""

import hashlib
import json
import os
from pathlib import Path
import runpy
import sqlite3
import subprocess
import sys
import tempfile
import time
import unittest
from unittest.mock import patch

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

    def sync(self, options=None, repos=(REPO,), path=None, code=0, flags=()):
        self.db.commit()
        (self.root / "options").write_text(json.dumps(options or {}))
        args = [sys.executable, "-B", HELPER, "--db", path or self.file, "--gh", self.gh, *flags]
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

    def test_progress_requires_opt_in_and_matching_project_usage(self):
        self.usage(1, origin="gitlab.com/" + REPO)
        self.usage(1, age=91 * DAY)
        self.sync(flags=["--progress", "--board", "1"])
        self.sync(flags=["--board", "1"], code=2)
        self.sync(flags=["--progress", "--board", "-1"], code=2)
        self.sync(flags=["--progress", "--progress-batches", "0"], code=2)
        self.assertEqual(self.calls(), [])
        self.assertIsNone(self.db.execute("SELECT 1 FROM sqlite_schema WHERE name='project_progress'").fetchone())

    def progress(self, responses, board=1, batches=8, pages=16):
        self.db.commit()
        fn = runpy.run_path(str(HELPER))["sync_progress"]
        calls = []

        def fake(gh, repo, fields, declarations="", variables=None):
            self.assertFalse(self.db.in_transaction)
            self.assertEqual(repo, REPO)
            self.assertNotIn("body", fields)
            calls.append((fields, variables))
            payload = responses[len(calls)-1]
            if isinstance(payload, Exception):
                raise payload
            if isinstance(payload, tuple):
                return payload
            return {"data": {"repository": {"nameWithOwner": repo, **payload}}}, 0

        with patch.dict(fn.__globals__, graphql=fake, SCAN_PAGES=pages):
            counts = fn(self.db, self.gh, REPO, board, batches)
        self.assertEqual(len(calls), len(responses))
        return counts, calls

    def test_progress_uses_history_even_when_there_was_no_local_activity_at_completion(self):
        self.usage(12)
        task = detail(12, parent=parent(10), issueType={"name": "Internal"})
        task["timelineItems"] = connection([
            event("ProjectV2ItemStatusChangedEvent", 2, status="Ready", project=board(2)),
            event("ParentIssueAddedEvent", 1, parent=parent(10)),
            event("ProjectV2ItemStatusChangedEvent", 3, status="In progress", project=board(1)),
            event("ClosedEvent", 4, stateReason="COMPLETED"),
        ], after="events")
        epic = detail(10, issueType={"name": "EPIC"})
        epic["subIssues"] = {**connection([parent(12)], "more"), "totalCount": 2}
        counts, calls = self.progress([
            {"issues": connection([{"number": 12}])},
            {"issues": connection([{"number": 9}])},
            {"i12": task, "i9": detail(9)},
            {"item": {"number": 12, "timelineItems": connection([
                event("ReopenedEvent", 6), event("ParentIssueAddedEvent", 5, parent=parent(10))
            ])}},
            {"i10": epic},
            {"item": {"number": 10, "subIssues": connection([parent(11)])}},
            {"i11": detail(11, parent=parent(10), state="CLOSED", stateReason="COMPLETED",
                           closedAt="2026-01-01T10:00:00Z")},
        ])
        self.assertEqual(counts, (4, 0, 0))
        self.assertIn("states:[OPEN]", calls[0][0])
        self.assertIn("since", calls[1][1])
        self.assertIn("PARENT_ISSUE_ADDED_EVENT", calls[2][0])
        self.assertIn("issueType { name }", calls[2][0])
        self.assertIn("ClosedEvent { createdAt stateReason }", calls[2][0])
        self.assertEqual(calls[3][1]["cursor"], "events")
        self.assertEqual(calls[5][1]["cursor"], "more")
        self.assertEqual(self.db.execute("SELECT repo,complete,board FROM project_progress_sync").fetchone(),
                         (REPO, 1, 1))
        self.assertEqual(self.db.execute("SELECT issue_type FROM project_progress ORDER BY issue").fetchall(),
                         [("",), ("EPIC",), ("",), ("Internal",)])
        self.assertEqual(self.db.execute("SELECT issue,parent,reason,children FROM project_progress ORDER BY issue").fetchall(),
                         [(9, 0, "", 0), (10, 0, "", 2), (11, 10, "COMPLETED", 0), (12, 10, "", 0)])
        added, history = self.db.execute("SELECT added_at,events FROM project_progress WHERE issue=12").fetchone()
        self.assertEqual(added, 1767225605)
        self.assertEqual(json.loads(history), [
            {"at": 1767225603, "kind": "status", "status": "In progress"},
            {"at": 1767225604, "kind": "closed", "reason": "COMPLETED"},
            {"at": 1767225605, "kind": "reparented"},
            {"at": 1767225606, "kind": "reopened"},
        ])
        self.progress([])
        self.db.execute("UPDATE project_progress_queue SET due_at=due_at-3600")
        counts, _ = self.progress([{"i12": detail(12), "i9": detail(9), "i10": detail(10)}])
        self.assertEqual(counts, (3, 0, 0))
        self.db.execute("UPDATE project_progress_queue SET due_at=due_at-? WHERE issue=11", (2*DAY,))
        self.progress([{"i11": detail(11)}])
        self.assertEqual(self.db.execute("SELECT state,closed_at FROM project_progress WHERE issue=11").fetchone(),
                         ("OPEN", 0))

    def test_progress_resumes_scan_and_detail_queue_across_invocations(self):
        self.usage(123)
        events = [event("ProjectV2ItemStatusChangedEvent", 2, status="Started", project=board(2))]
        items = {f"i{i}": detail(i) for i in range(1, 27)}
        counts, calls = self.progress([
            {"issues": connection([{"number": i} for i in range(1, 27)], "next")},
            {"i123": detail(123, timelineItems=connection(events)), **items}
        ], batches=1, pages=1)
        self.assertEqual(counts, (25, 0, 2))
        self.assertIn("i123:", calls[1][0])
        self.assertEqual(self.db.execute("SELECT complete FROM project_progress_sync").fetchone(), (0,))
        counts, calls = self.progress([{"issues": connection([])}, {"issues": connection([])}, items])
        self.assertEqual(calls[0][1]["cursor"], "next")
        self.assertIsNone(calls[1][1]["cursor"])
        self.assertEqual(counts, (2, 0, 0))
        self.assertEqual(self.db.execute("SELECT complete FROM project_progress_sync").fetchone(), (1,))
        self.assertEqual(self.db.execute("SELECT events FROM project_progress WHERE issue=123").fetchone(), ("[]",))
        self.progress([{"i123": detail(123, timelineItems=connection(events)), **items}, items], board=0)
        self.assertIn("Started", self.db.execute("SELECT events FROM project_progress WHERE issue=123").fetchone()[0])

    def test_progress_does_not_replace_valid_history_on_errors(self):
        self.usage(3)
        self.progress([{"issues": connection([])}, {"issues": connection([])}, {"i3": detail(3)}])
        before = self.db.execute("SELECT * FROM project_progress").fetchall()
        for bad in ({"i3": detail(3, title="Bad\nvalue")}, {"i3": detail(3, subIssues={"totalCount": 9})},
                    {"i3": detail(3, repository={"nameWithOwner": "other/repo"})}, OSError("timeout")):
            self.db.execute("UPDATE project_progress_queue SET due_at=0")
            counts, _ = self.progress([bad])
            self.assertEqual(counts[1], 1)
            self.assertEqual(self.db.execute("SELECT * FROM project_progress").fetchall(), before)
            self.assertEqual(self.db.execute("SELECT complete FROM project_progress_sync").fetchone(), (0,))

    def test_inaccessible_issue_and_external_children_never_establish_full_coverage(self):
        self.usage(1)
        task = detail(1, subIssues={**connection([parent(3, repo="other/private")]), "totalCount": 1})
        counts, _ = self.progress([
            {"issues": connection([{"number": 2}])}, {"issues": connection([])}, {"i1": task, "i2": None}
        ])
        self.assertEqual(counts, (1, 0, 2))
        self.assertEqual(self.db.execute("SELECT issue,children FROM project_progress").fetchall(), [(1, 1)])
        self.assertEqual(self.db.execute("SELECT complete FROM project_progress_sync").fetchone(), (0,))
        self.progress([])
        self.db.execute("UPDATE project_progress_queue SET due_at=0")
        self.progress([{"i1": detail(1), "i2": detail(2)}])
        self.assertEqual(self.db.execute("SELECT complete FROM project_progress_sync").fetchone(), (1,))

    def test_explicit_misses_remove_stale_titles_and_retain_retry_deadlines(self):
        for n in range(1, 6):
            self.usage(n)
        self.sync({5: {"parent": parent(1)}})
        self.progress([{"issues": connection([])}, {"issues": connection([])},
                       {f"i{i}": detail(i) for i in range(1, 6)}])
        self.db.execute("UPDATE project_progress_queue SET due_at=0 WHERE issue<5")
        errors = [{"type": kind, "path": ["repository", f"i{n}"]}
                  for n, kind in [(1, "NOT_FOUND"), (2, "FORBIDDEN"), (4, "INTERNAL")]]
        node = {"nameWithOwner": REPO, "i1": None, "i2": None, "i3": None, "i4": None}
        now = int(time.time())
        counts, _ = self.progress([({"data": {"repository": node}, "errors": errors}, 1)])
        self.assertEqual(counts, (0, 1, 4))
        self.assertEqual(self.db.execute("SELECT issue FROM project_progress ORDER BY issue").fetchall(), [(4,), (5,)])
        self.assertEqual(self.issues(), [(1, "", 0, ""), (2, "", 0, ""), (3, "", 0, ""),
                                         (4, "Title 4", 0, ""), (5, "Title 5", 0, "")])
        self.assertEqual(self.db.execute("SELECT complete FROM project_progress_sync").fetchone(), (0,))
        self.assertEqual(self.db.execute("SELECT count(*) FROM project_progress_queue WHERE pending=1 AND due_at>=?",
                                         (now + DAY,)).fetchone(), (3,))

    def test_parent_moves_store_timestamps_without_previous_repository_identity(self):
        self.usage(3)
        events = [event("ParentIssueAddedEvent", 1, parent=parent(7, repo="other/private")),
                  event("ParentIssueRemovedEvent", 3),
                  event("ParentIssueAddedEvent", 3, parent=parent(10)),
                  event("ParentIssueRemovedEvent", 6)]
        self.progress([{"issues": connection([])}, {"issues": connection([])},
                       {"i3": detail(3, timelineItems=connection(events))}])
        parent_id, added, raw = self.db.execute("SELECT parent,added_at,events FROM project_progress").fetchone()
        self.assertEqual((parent_id, added), (0, 0))
        self.assertEqual(json.loads(raw), [{"at": 1767225603, "kind": "reparented"},
                                           {"at": 1767225606, "kind": "reparented"}])

    def test_progress_discovery_does_not_override_open_or_closed_refresh_deadlines(self):
        self.usage(3)
        closed = detail(3, state="CLOSED", stateReason="COMPLETED", closedAt="2026-01-02T00:00:00Z")
        recent = {"issues": connection([{"number": 3}, {"number": 4}])}
        self.progress([{"issues": connection([])}, recent, {"i3": closed, "i4": detail(4)}])
        self.db.execute("UPDATE project_progress_sync SET scan_started=scan_started-3600")
        self.db.execute("UPDATE project_progress_queue SET due_at=due_at-3600")
        count, calls = self.progress([recent, {"i4": detail(4)}])
        self.assertEqual(count, (1, 0, 0))
        self.assertIn("since", calls[0][1])
        self.assertNotIn("i3:", calls[1][0])
        self.db.execute("UPDATE project_progress_queue SET due_at=due_at-? WHERE issue=3", (2*DAY - 3600,))
        self.progress([{"i3": closed}])

    def test_partial_refresh_does_not_report_past_due_issues_as_current(self):
        self.usage(1)
        items = {f"i{i}": detail(i) for i in range(1, 27)}
        self.progress([{"issues": connection([{"number": n} for n in range(1, 27)])},
                       {"issues": connection([])}, items, items])
        self.db.execute("UPDATE project_progress_queue SET due_at=due_at-3600")
        counts, _ = self.progress([items], batches=1)
        self.assertEqual(counts, (25, 0, 1))
        self.assertEqual(self.db.execute("SELECT complete FROM project_progress_sync").fetchone(), (0,))
        self.progress([items])
        self.assertEqual(self.db.execute("SELECT complete FROM project_progress_sync").fetchone(), (1,))

    def test_board_switch_hides_old_status_while_preserving_other_events(self):
        self.usage(3)
        events = [event("ProjectV2ItemStatusChangedEvent", 2, status="In progress", project=board(1)),
                  event("ClosedEvent", 3), event("ReopenedEvent", 4)]
        self.progress([{"issues": connection([])}, {"issues": connection([])},
                       {"i3": detail(3, timelineItems=connection(events))}])
        self.progress([OSError("interrupted")], board=2)
        self.assertEqual(self.db.execute("SELECT complete,board FROM project_progress_sync").fetchone(), (0, 2))
        values = json.loads(self.db.execute("SELECT events FROM project_progress").fetchone()[0])
        self.assertEqual([x["kind"] for x in values], ["closed", "reopened"])

    def test_same_number_under_different_board_owners_never_mixes_statuses(self):
        self.usage(3)
        history = [
            event("ProjectV2ItemStatusChangedEvent", 2, status="In progress", project=board(1, "OWNER")),
            event("ProjectV2ItemStatusChangedEvent", 3, status="Waiting", project=board(1, "external")),
            event("ClosedEvent", 4, stateReason="NOT_PLANNED"),
        ]
        detail_page = {"i3": detail(3, timelineItems=connection(history))}
        _, calls = self.progress([{"issues": connection([])}, {"issues": connection([])}, detail_page])
        self.assertIn("Organization { login }", calls[2][0])
        self.assertIn("User { login }", calls[2][0])
        values = json.loads(self.db.execute("SELECT events FROM project_progress").fetchone()[0])
        self.assertEqual([x.get("status", x.get("reason")) for x in values], ["In progress", "NOT_PLANNED"])
        self.progress([detail_page], board=0)
        values = json.loads(self.db.execute("SELECT events FROM project_progress").fetchone()[0])
        self.assertEqual(values, [{"kind": "closed", "reason": "NOT_PLANNED", "at": 1767225604}])


def board(num, owner="owner"):
    return {"number": num, "owner": {"login": owner}}


def connection(nodes, after=None):
    return {"nodes": nodes, "pageInfo": {"hasNextPage": bool(after), "endCursor": after}}


def event(kind, seconds, **fields):
    return {"__typename": kind, "createdAt": f"2026-01-01T00:00:{seconds:02d}Z", **fields}


def detail(issue, **fields):
    return {**parent(issue), "parent": None, "createdAt": "2026-01-01T00:00:00Z", "closedAt": None,
            "stateReason": None, "timelineItems": connection([]), "subIssues": {**connection([]), "totalCount": 0},
            **fields}


if __name__ == "__main__":
    unittest.main()
