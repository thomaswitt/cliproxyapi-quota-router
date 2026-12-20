"""Optional Claude Code MCP smoke test. All inference responses are local fixtures.

Requires mise with mcp-agents, node and claude. The linked worktree test also
requires Git. See docs/claude-pacing-plan.md for the test matrix.
"""

import argparse
import concurrent.futures
import itertools
import json
import os
import signal
import sys
import statistics
import subprocess
import tempfile
import threading
import time
from functools import cache
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

MODEL = "claude-opus-5-5"
ANSWER = "RETRY_FIXTURE_OK"


@cache
def binary(name):
    return Path(subprocess.check_output(["mise", "which", name], text=True).strip())


def worker_checkout(root, env, settings):
    """Run in a linked worktree with retry settings only in the main checkout."""
    main, worker = root / "main", root / "worker"
    main.mkdir()

    def git(*args):
        subprocess.run(["git", *args], cwd=main, env=env, check=True)

    git("init", "--quiet", "--template=")
    (main / ".claude").mkdir()
    (main / ".claude/settings.json").write_text("{}")
    git("add", ".claude/settings.json")
    git(
        "-c",
        "user.name=Fixture",
        "-c",
        "user.email=fixture@example.invalid",
        "commit",
        "--quiet",
        "--no-gpg-sign",
        "-m",
        "fixture",
    )
    git("worktree", "add", "--quiet", "--detach", str(worker), "HEAD")
    (main / ".claude/settings.local.json").write_text(json.dumps({"env": settings}))
    return worker


def mcp_run(root, endpoint, budget, retries, timeout, *, worker_key=None, project_registry=None):
    mcp = binary("mcp-agents")
    env = {
        "HOME": str(root),
        "TMPDIR": str(root),
        "XDG_STATE_HOME": str(root / "state"),
        "CLAUDE_CONFIG_DIR": str(root / ".claude"),
        "PATH": os.pathsep.join(
            [
                str(binary("node").parent),
                str(binary("claude").parent),
                "/usr/bin",
                "/bin",
            ]
        ),
        "LANG": "en_US.UTF-8",
        "ANTHROPIC_BASE_URL": endpoint,
        "ANTHROPIC_AUTH_TOKEN": worker_key or "fixture-local-only",
        "NO_PROXY": "127.0.0.1",
        "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1",
        "DISABLE_AUTOUPDATER": "1",
    }
    settings = {"CLAUDE_CODE_MAX_RETRIES": str(retries)}
    if budget:
        settings.update(
            CLAUDE_CODE_RETRY_WATCHDOG="1",
            CLAUDE_CODE_RETRY_WATCHDOG_MAX_WAIT_MS=str(budget),
        )
    if project_registry:
        import shlex

        cwd = worker_checkout(root, env, settings)
        helper = Path(__file__).resolve().parents[1] / "scripts" / "quota-project"
        command = shlex.join([sys.executable, str(helper), "register", "--registry", str(project_registry)])
        hooks = {"SessionStart": [{"hooks": [{"type": "command", "command": command, "timeout": 4}]}]}
        (root / ".claude").mkdir()
        (root / ".claude/settings.json").write_text(json.dumps({"hooks": hooks}))
    elif worker_key:
        settings["ANTHROPIC_CUSTOM_HEADERS"] = "X-Quota-Pacing: worker-long"
        cwd = worker_checkout(root, env, settings)
    else:
        env.update(settings)
        cwd = root
    child = subprocess.Popen(
        [str(mcp), "--provider", "claude"],
        cwd=cwd,
        env=env,
        stdin=subprocess.PIPE,
        stdout=subprocess.PIPE,
        stderr=subprocess.DEVNULL,
        text=True,
        start_new_session=True,
    )

    def stop_fixture():
        # Cover startup and stalled stdio independently of the MCP tool deadline.
        try:
            os.killpg(child.pid, signal.SIGKILL)
        except ProcessLookupError:
            pass

    deadline = threading.Timer(timeout + 15, stop_fixture)
    deadline.start()

    def rpc(method, params, n=None):
        msg = {"jsonrpc": "2.0", "method": method, "params": params}
        if n is not None:
            msg["id"] = n
        print(json.dumps(msg), file=child.stdin, flush=True)
        if n is not None:
            for line in child.stdout:
                reply = json.loads(line)
                if reply.get("id") == n:
                    if "error" in reply:
                        raise RuntimeError("MCP error " + str(reply["error"]["code"]))
                    return reply["result"]
            raise RuntimeError("Claude MCP stopped early")

    try:
        rpc(
            "initialize",
            {
                "protocolVersion": "2025-06-18",
                "capabilities": {},
                "clientInfo": {"name": "quota-retry-fixture", "version": "1"},
            },
            1,
        )
        rpc("notifications/initialized", {})
        result = rpc(
            "tools/call",
            {
                "name": "claude_code",
                "arguments": {
                    "model": MODEL,
                    "prompt": "Reply only with the word READY. Do not use any tools.",
                    "timeout_ms": timeout * 1000,
                },
            },
            2,
        )
        text = " ".join(block.get("text", "") for block in result.get("content", []))
        if "timed out" in text.lower():
            raise TimeoutError("MCP deadline expired")
        return not result.get("isError") and ("team" if worker_key else ANSWER) in text
    finally:
        deadline.cancel()
        child.stdin.close()
        try:
            child.wait(timeout=5)
        except subprocess.TimeoutExpired:
            stop_fixture()
            child.wait(timeout=5)
        child.stdout.close()


def success():
    msg = {
        "id": "msg_fixture",
        "type": "message",
        "role": "assistant",
        "model": MODEL,
        "content": [],
        "stop_reason": None,
        "stop_sequence": None,
        "usage": {"input_tokens": 10, "output_tokens": 1},
    }
    events = [
        {"type": "message_start", "message": msg},
        {
            "type": "content_block_start",
            "index": 0,
            "content_block": {"type": "text", "text": ""},
        },
        {
            "type": "content_block_delta",
            "index": 0,
            "delta": {"type": "text_delta", "text": ANSWER},
        },
        {"type": "content_block_stop", "index": 0},
        {
            "type": "message_delta",
            "delta": {"stop_reason": "end_turn", "stop_sequence": None},
            "usage": {"output_tokens": 4},
        },
        {"type": "message_stop"},
    ]
    return "".join(f"event: {e['type']}\ndata: {json.dumps(e)}\n\n" for e in events)


def probe(delay_for, budget=1600000, retries=10, timeout=100, start=None, pilot=False):
    times = []

    class Fixture(BaseHTTPRequestHandler):
        def log_message(self, *_):
            pass

        def do_POST(self):
            if self.path.split("?")[0] != "/v1/messages":
                return self.send_error(404)
            payload = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
            if payload.get("model") != MODEL or not payload.get("stream"):
                return self.send_error(400)
            del payload
            if not times and start:
                start.wait()
            times.append(time.monotonic())
            delay = delay_for(len(times), times[-1])
            # None releases the request. Zero reproduces the existing unhinted 429.
            if delay is None:
                self.send_response(200)
                self.send_header("Content-Type", "text/event-stream")
                body = success().encode()
            else:
                self.send_response(429)
                self.send_header("Content-Type", "application/json")
                if delay:
                    self.send_header("Retry-After", str(delay))
                error = {
                    "type": "weekly_quota_limit",
                    "message": "This connection has reached its weekly reserve.",
                }
                if pilot:
                    error = {
                        "type": "rate_limit_error",
                        "message": "No account can serve this model yet."
                        + (f" Retry in {delay} seconds." if delay else ""),
                    }
                body = json.dumps({"type": "error", "error": error}).encode()
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

    with (
        tempfile.TemporaryDirectory() as tmp,
        ThreadingHTTPServer(("127.0.0.1", 0), Fixture) as server,
    ):
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            ok = mcp_run(
                Path(tmp),
                f"http://127.0.0.1:{server.server_port}",
                budget,
                retries,
                timeout,
            )
            if not times:
                raise RuntimeError("Claude never contacted the fixture")
            return ok, times
        finally:
            server.shutdown()
            thread.join()


def sequence(name, hints, *, expected=True, **options):
    ok, times = probe(lambda n, _: hints[n - 1] if n <= len(hints) else None, **options)
    gaps = [b - a for a, b in itertools.pairwise(times)]
    print(
        name,
        "success" if ok else "stopped",
        len(times),
        "attempts",
        [round(g, 3) for g in gaps],
        flush=True,
    )
    assert ok == expected and len(times) == len(hints) + int(expected), name
    # When a watchdog budget runs out it can cut a suggested sleep short.
    if expected:
        assert all(gap + 0.05 >= hint for gap, hint in zip(gaps, hints, strict=True)), (
            name
        )


def watchdog_budget():
    # A five-hour header exercises the real boundary without a five-hour sleep.
    # A second rejection at budget expiry must not start a fresh waiting period.
    hint = 18_000
    sequence("watchdog off", [hint], budget=0, expected=False, pilot=True, timeout=20)
    for released in (False, True):
        ok, times = probe(
            lambda n, _, release=released: None if release and n > 1 else hint,
            budget=4_000,
            pilot=True,
            timeout=20,
        )
        name = "released" if released else "still blocked"
        offsets = [round(t - times[0], 3) for t in times]
        print(
            f"Retry-After {hint}s, budget 4s, {name}",
            "success" if ok else "stopped",
            len(times),
            "attempts at",
            offsets,
            flush=True,
        )
        assert ok == released and len(times) == 2, name
        assert 3.95 <= times[1] - times[0] < 5, name
    # Above the 60-second threshold, a sufficient budget permits a normal retry.
    sequence("watchdog 6h", [65], budget=21_600_000, pilot=True, timeout=125)


def burst(mode, clients, outage=15, pilot=False):
    clock = []
    barrier = threading.Barrier(
        clients, action=lambda: clock.append(time.monotonic()), timeout=35
    )

    def run(index):
        hint = {"none": 0, "uniform": outage, "staggered": outage + index % 5}[mode]
        ok, times = probe(
            lambda _, t: hint if t < clock[0] + outage else None,
            start=barrier,
            pilot=pilot,
        )
        assert ok
        if hint:
            assert len(times) == 2 and times[1] - times[0] + 0.05 >= hint, times
        return [round(t - clock[0], 3) for t in times]

    with concurrent.futures.ThreadPoolExecutor(max_workers=clients) as workers:
        runs = list(workers.map(run, range(clients)))
    ends = sorted(run[-1] for run in runs)
    print(
        json.dumps(
            {
                "mode": mode,
                "pilot": pilot,
                "outage": outage,
                "attempts": sum(map(len, runs)),
                "median": statistics.median(ends),
                "peak_1s": max(sum(t <= v < t + 1 for v in ends) for t in ends),
                "seconds": runs,
            }
        ),
        flush=True,
    )


if __name__ == "__main__":
    cli = argparse.ArgumentParser(description=__doc__)
    cli.add_argument(
        "--burst",
        type=int,
        choices=range(1, 16),
        help="Simultaneous clients per simulated outage",
    )
    cli.add_argument(
        "--outage",
        type=int,
        choices=(3, 15),
        default=15,
        help="Seconds to reject requests during each burst (default 15)",
    )
    cli.add_argument(
        "--pilot",
        action="store_true",
        help="Use the planned rate_limit_error body in burst tests",
    )
    cli.add_argument(
        "--extended",
        action="store_true",
        help="Include 60/61s and eleven consecutive 429s (up to 31 minutes)",
    )
    cli.add_argument(
        "--watchdog-budget",
        action="store_true",
        help="Only compare Retry-After with the worker watchdog off, 4s and 6h (about 2 minutes)",
    )
    args = cli.parse_args()
    if args.watchdog_budget:
        if args.burst or args.extended or args.pilot:
            cli.error("--watchdog-budget runs separately from the other tests")
        watchdog_budget()
        raise SystemExit(0)
    if args.pilot and not args.burst:
        cli.error("--pilot requires --burst")
    sequence("baseline", [0], budget=0)
    sequence("regular", [3, 7], budget=0)
    sequence("watchdog", [3, 7])
    sequence("regular limit", [2, 3], budget=0, retries=1, expected=False)
    sequence("watchdog limit", [2, 3], retries=1)
    sequence("regular >60", [61], budget=0, expected=False)
    if args.burst:
        for variant in ("none", "uniform", "staggered"):
            burst(variant, args.burst, args.outage, args.pilot)
    if args.extended:
        sequence("regular 60", [60], budget=0)
        sequence("watchdog 61", [61])
        sequence("watchdog 11", [1] * 11, timeout=1700)
