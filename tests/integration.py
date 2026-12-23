"""Exercise CPA's native plugin loader, HTTP management, real retries and SSE.
Usage: python3 tests/integration.py /path/to/CLIProxyAPI-8.1.31 [--serve]
Use --projects to test the Claude Code MCP SessionStart hook with a linked worktree.
Use --pacing for the isolated pre-selection HTTP pilot and marker checks.
Use --pacing-claude to also run a Claude Code MCP worker against that host.
Schema 14+ is detected automatically. Set QR_TEST_AFFINITY=1 for the local prototype.
Set QR_MIGRATE_FROM to an older checkout to test a host upgrade at the first restart.
The host and plugin use loopback upstreams. The plugin's manual double-click
cooldown is shortened in the test build.
"""

import argparse
import base64
import concurrent.futures
import hashlib
import json
import os
import secrets
import signal
import sqlite3
import subprocess
import sys
import tempfile
import threading
import time
from contextlib import closing
from datetime import UTC, datetime
from http.client import HTTPConnection
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from socket import socket
from typing import ClassVar
from urllib.error import HTTPError, URLError
from urllib.request import Request, urlopen
from uuid import uuid4

ROOT = Path(__file__).resolve().parents[1]
PLUGIN = "weekly-quota-router"
MODEL = "claude-opus-5-5"
SONNET = "claude-sonnet-5-5"
MANAGEMENT = "/v0/management/plugins/" + PLUGIN
CONFIG = "/v8/management/config/plugins/configs/" + PLUGIN
SESSION = "fixture-test-session"


class Provider(BaseHTTPRequestHandler):
    samples: ClassVar[dict[str, int]] = {"personal": 20, "team": 10, "engineering": 36}
    five_hour_used: ClassVar[dict[str, int]] = {
        "personal": 3,
        "team": 55,
        "engineering": 100,
    }
    reset = int(time.time()) + 4 * 86400
    five_hour_reset = int(time.time()) + 2 * 3600
    hits: ClassVar[list[str]] = []
    quota_reads: ClassVar[list[tuple[str, bool]]] = []
    quota_agents: ClassVar[list[str]] = []
    rate_limited: ClassVar[set[str]] = set()
    quota_denials: ClassVar[dict[str, int]] = {}
    release = threading.Event()
    entered = threading.Event()
    quota_entered = threading.Event()
    quota_release = threading.Event()
    leaked_reserve_header = threading.Event()
    leaked_pacing_header = threading.Event()
    daily_reset = 0
    retry_after = 0
    policy_refusal = False

    def log_message(self, *_):
        pass

    def reply(self, body, kind="application/json", headers=None, status=200):
        self.send_response(status)
        self.send_header("Content-Type", kind)
        for key, value in (headers or {}).items():
            self.send_header(key, value)
        self.end_headers()
        try:
            self.wfile.write(body.encode())
        except (BrokenPipeError, ConnectionResetError):
            pass

    def do_GET(self):
        name = self.headers.get("Authorization", "").removeprefix("Bearer fixture-")
        if name not in self.samples:
            return self.send_error(403)
        # A forward proxy receives an absolute URI. Accept only this fixture's origin.
        origin = f"http://127.0.0.1:{self.server.server_port}"
        via_proxy = self.path.startswith(origin + "/")
        path = self.path.removeprefix(origin) if via_proxy else self.path
        if path == "/claude":
            iso = datetime.fromtimestamp(self.reset, UTC).isoformat()
            result = {
                "five_hour": {
                    "utilization": self.five_hour_used[name],
                    "resets_at": datetime.fromtimestamp(
                        self.five_hour_reset, UTC
                    ).isoformat(),
                },
                "seven_day": {"utilization": self.samples[name], "resets_at": iso},
            }
        elif path == "/codex" and self.headers.get("ChatGPT-Account-Id") == name:
            result = {
                "rate_limit": {
                    "primary_window": {
                        "limit_window_seconds": 18000,
                        "used_percent": self.five_hour_used[name],
                        "reset_at": self.five_hour_reset,
                    },
                    "secondary_window": {
                        "limit_window_seconds": 604800,
                        "used_percent": self.samples[name],
                        "reset_at": self.reset,
                    },
                }
            }
        else:
            return self.send_error(404)
        self.quota_reads.append((name, via_proxy))
        self.quota_agents.append(self.headers.get("User-Agent", ""))
        if not self.quota_release.is_set():
            self.quota_entered.set()
            if not self.quota_release.wait(8):
                return self.send_error(504)
        if denial := self.quota_denials.get(name):
            return self.reply("{}", status=denial)
        if name in self.rate_limited:
            self.send_response(429)
            self.send_header("Retry-After", "7200")
            self.end_headers()
            return
        self.reply(json.dumps(result))

    def do_POST(self):
        if not self.path.startswith("/v1/messages"):
            return self.send_error(404)
        if "X-Override-Reserve" in self.headers:
            self.leaked_reserve_header.set()
        if "X-Quota-Pacing" in self.headers:
            self.leaked_pacing_header.set()
        token = self.headers.get("Authorization", "").removeprefix(
            "Bearer "
        ) or self.headers.get("x-api-key", "")
        name = token.removeprefix("fixture-")
        if name not in self.samples:
            return self.send_error(403)
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        self.hits.append(name)
        if name == "team" and body["model"] == MODEL and self.daily_reset > time.time():
            return self.reply(
                json.dumps({"type": "error", "error": {"type": "rate_limit_error", "message": "Daily limit"}}),
                headers={
                    "anthropic-ratelimit-unified-status": "rejected",
                    "anthropic-ratelimit-unified-overage-disabled-reason": "team_daily_limit_reached",
                    "anthropic-ratelimit-unified-reset": str(self.daily_reset),
                    **({"Retry-After": str(self.retry_after)} if self.retry_after else {}),
                },
                status=429,
            )
        quota_headers = {
            "anthropic-ratelimit-unified-5h-utilization": str(
                self.five_hour_used[name] / 100
            ),
            "anthropic-ratelimit-unified-5h-reset": str(self.five_hour_reset),
            "anthropic-ratelimit-unified-7d-utilization": str(self.samples[name] / 100),
            "anthropic-ratelimit-unified-7d-reset": str(self.reset),
        }
        if self.five_hour_used[name] >= 100:
            quota_headers.update(
                {
                    "anthropic-ratelimit-unified-status": "rejected",
                    "anthropic-ratelimit-unified-5h-status": "rejected",
                    "anthropic-ratelimit-unified-7d-status": "allowed",
                }
            )
            self.reply(
                json.dumps(
                    {
                        "type": "error",
                        "error": {
                            "type": "rate_limit_error",
                            "message": "5h window exhausted",
                        },
                    }
                ),
                headers=quota_headers,
                status=429,
            )
            return
        msg = {
            "id": "msg_fixture",
            "type": "message",
            "role": "assistant",
            "model": body["model"],
            "content": [{"type": "text", "text": name}],
            "stop_reason": "end_turn",
            "usage": {
                "input_tokens": 4,
                "output_tokens": 1,
                "cache_read_input_tokens": 123,
                "cache_creation_input_tokens": 45,
            },
        }
        if self.policy_refusal:
            msg["content"] = []
            msg["stop_reason"] = "refusal"
            msg["stop_details"] = {"type": "refusal", "category": "reasoning_extraction"}
            if not body.get("stream"):
                return self.reply(json.dumps(msg))
            details = msg.pop("stop_details")
            delta = {"stop_reason": "refusal", "stop_details": details}
            events = [
                ("message_start", {"message": {**msg, "stop_reason": None}}),
                ("message_delta", {"delta": delta, "usage": {"output_tokens": 0}}),
                ("message_stop", {}),
            ]
            return self.reply("".join(
                f"event: {event}\ndata: " + json.dumps({"type": event, **data}) + "\n\n"
                for event, data in events
            ), "text/event-stream")
        if body.get("stream"):
            self.entered.set()
            self.release.wait(15)
            events = [
                (
                    "message_start",
                    {"message": {**msg, "content": [], "stop_reason": None}},
                ),
                (
                    "content_block_start",
                    {"index": 0, "content_block": {"type": "text", "text": ""}},
                ),
                (
                    "content_block_delta",
                    {"index": 0, "delta": {"type": "text_delta", "text": name}},
                ),
                ("content_block_stop", {"index": 0}),
                (
                    "message_delta",
                    {
                        "delta": {"stop_reason": "end_turn"},
                        "usage": {"output_tokens": 1},
                    },
                ),
                ("message_stop", {}),
            ]
            self.reply(
                "".join(
                    "event: "
                    + event
                    + "\ndata: "
                    + json.dumps({"type": event, **data})
                    + "\n\n"
                    for event, data in events
                ),
                "text/event-stream",
                quota_headers,
            )
        else:
            msg["usage"]["cache_creation"] = {
                "ephemeral_5m_input_tokens": 20,
                "ephemeral_1h_input_tokens": 25,
            }
            self.reply(json.dumps(msg), headers=quota_headers)


def eventually(check):
    end = time.monotonic() + 18
    while time.monotonic() < end:
        try:
            if value := check():
                return value
        except (URLError, KeyError, ConnectionError):
            pass
        time.sleep(0.15)
    raise AssertionError("timed out: " + repr(check))


def build(cwd, files, out, package, shared=False):
    overlay = out.parent / (out.name + ".overlay.json")
    replace = {}
    # Fail closed if a new host or plugin HTTP path misses a fixture URL.
    # This overlay applies to disposable test builds only.
    goroot = subprocess.check_output(["go", "env", "GOROOT"], cwd=cwd, text=True)
    dial = "func (d *Dialer) DialContext(ctx context.Context, network, address string) (Conn, error) {"
    files[Path(goroot.strip()) / "src/net/dial.go"] = [
        (
            dial,
            dial
            + """
        if host, _, _ := SplitHostPort(address); !ParseIP(host).IsLoopback() {
            return nil, &AddrError{Err: "fixture requires loopback", Addr: address}
        }
        """,
        )
    ]
    for path, pairs in files.items():
        text = path.read_text()
        for old, new in pairs:
            assert old in text, path
            text = text.replace(old, new)
        patched = out.parent / (path.name + ".fixture")
        patched.write_text(text)
        replace[str(path)] = str(patched)
    overlay.write_text(json.dumps({"Replace": replace}))
    args = ["go", "build", "-overlay=" + str(overlay), "-o", str(out)]
    if shared:
        args.append("-buildmode=c-shared")
    subprocess.run(args + [package], cwd=cwd, check=True)


def capabilities(source):
    abi = (source / "sdk/pluginabi/types.go").read_text()
    rpc = (source / "internal/pluginhost/rpc_schema.go").read_text()
    official = "SchemaVersionSessionBindingRestore" in abi
    return {
        "routing_supported": (
            "SchemaVersionSessionBindingAdvisor" in abi or os.environ.get("QR_TEST_AFFINITY") == "1"
        ),
        "binding_outcomes_supported": "SchemaVersionSessionBindingOutcomeObserver" in abi,
        "binding_restore_supported": official or "binding_restore_supported" in rpc,
    }, official


def run(source, folder, serve, pacing=False, claude=False, projects=False):
    migrate_from = os.environ.get("QR_MIGRATE_FROM")
    expected, official = capabilities(source)
    initial, initial_official = capabilities(Path(migrate_from)) if migrate_from else (expected, official)
    affinity = expected["routing_supported"]
    outcomes = expected["binding_outcomes_supported"]
    restore = expected["binding_restore_supported"]
    stock_upgrade = bool(migrate_from) and not initial["routing_supported"]
    upstream = ThreadingHTTPServer(("127.0.0.1", 0), Provider)
    upstream.daemon_threads = True
    thread = threading.Thread(target=upstream.serve_forever, daemon=True)
    thread.start()
    base = "http://127.0.0.1:" + str(upstream.server_port)
    target = json.loads(
        subprocess.check_output(["go", "env", "-json", "GOOS", "GOARCH"])
    )
    system, arch = target["GOOS"], target["GOARCH"]

    def build_host(checkout, name):
        binary = folder / (name + ".exe" if system == "windows" else name)
        paths = [
            checkout / "internal/runtime/executor" / ("claude_executor_" + s + ".go")
            for s in ("execute", "stream", "tokens")
        ]
        overrides = {
            p: [('baseURL = "https://api.anthropic.com"', 'baseURL = "' + base + '"')]
            for p in paths
        }
        if pacing:
            # Keep the original provider hold valid at the start of the 15s
            # test burst. Production host jitter can itself exceed 15s.
            overrides[checkout / "internal/runtime/executor/helps/claude_ratelimit.go"] = [
                ("defaultClaudeRateLimitFuzzMinSeconds = 1", "defaultClaudeRateLimitFuzzMinSeconds = 5"),
                ("defaultClaudeRateLimitFuzzMaxSeconds = 30", "defaultClaudeRateLimitFuzzMaxSeconds = 5"),
            ]
        build(checkout, overrides, binary, "./cmd/server")
        return binary

    host = build_host(source, "fixture-host")
    initial_host = (
        build_host(Path(migrate_from).resolve(), "old-host") if migrate_from else host
    )
    suffix = {"darwin": "dylib", "linux": "so", "windows": "dll"}[system]
    directory = folder / "plugins" / system / arch
    directory.mkdir(parents=True)
    lib = directory / (PLUGIN + "." + suffix)
    build(
        ROOT,
        {
            ROOT / "quota.go": [
                ("https://api.anthropic.com/api/oauth/usage", base + "/claude"),
                ("https://chatgpt.com/backend-api/wham/usage", base + "/codex"),
            ],
            ROOT / "router.go": [
                (
                    "manualRefreshInterval = 30 * time.Second",
                    "manualRefreshInterval = 2 * time.Second",
                )
            ],
        },
        lib,
        ".",
        True,
    )
    auth = folder / "auth"
    auth.mkdir()

    def add_accounts(names, *, team_rank=1):
        for name in names:
            (auth / (name + ".json")).write_text(
                json.dumps(
                    {
                        "type": "codex" if name == "engineering" else "claude",
                        "email": name + "@example.invalid",
                        "priority": {"personal": 10, "team": team_rank}.get(name, 1),
                        "access_token": "fixture-" + name,
                        **({"proxy_url": "direct"} if name != "engineering" else {}),
                        "account_id": name,
                        "organization_type": "claude_max",
                        "rate_limit_tier": "default_claude_max_20x",
                    }
                )
            )

    broken_proxy = socket()
    broken_proxy.bind(("127.0.0.1", 0))  # Keep the port reserved without a listener.
    with socket() as probe:
        probe.bind(("127.0.0.1", 0))
        port = probe.getsockname()[1]
    url = "http://127.0.0.1:" + str(port)
    admin = secrets.token_urlsafe(24)
    client = secrets.token_urlsafe(24)
    other_client = secrets.token_urlsafe(24)
    client_scope = hashlib.sha256(b"cli-proxy-api:caller-scope:v1\0" + client.encode()).hexdigest()
    history = folder / "history.sqlite"
    cfg = {
        "config-version": 8,
        "server": {
            "host": "127.0.0.1",
            "port": port,
            "kv-store": {"path": str(folder / "kv.db")},
        },
        "access": {"api-keys": [client, other_client]},
        "management": {"secret-key": admin, "disable-control-panel": True},
        "requests": {"proxy-url": f"http://127.0.0.1:{broken_proxy.getsockname()[1]}"},
        "routing": {
            "strategy": "fill-first",
            "session-affinity": True,
            "session-affinity-rebind-on": "quota",
        },
        "oauth": {"auth-dir": str(auth)},
        "observability": {"usage": {"usage-statistics-enabled": True}},
        "plugins": {
            "enabled": True,
            "dir": str(folder / "plugins"),
            "configs": {
                PLUGIN: {
                    "enabled": True,
                    "auto_refresh": False,
                    "history_path": str(history),
                    "reserve_clients": {"Claude": client_scope},
                    "accounts": {
                        "personal.json": {"limit": 20},
                        "engineering.json": {"limit": 80},
                    },
                }
            },
        },
    }
    if projects:
        registry = folder / "projects"
        registry.mkdir(mode=0o700)
        cfg["plugins"]["configs"][PLUGIN].update(project_registry_dir=str(registry), accounts={})
    config = folder / "config.yaml"
    if pacing:
        assert official and not migrate_from
        if system in ("darwin", "linux"):
            registry = folder / "projects"
            review = folder / "review"
            registry.mkdir(mode=0o700, exist_ok=True)
            review.mkdir(mode=0o700)
            cfg["plugins"]["configs"][PLUGIN].update(
                project_registry_dir=str(registry), worker_review_dir=str(review),
            )
        cfg["plugins"]["configs"][PLUGIN].update(
            pacing_retry_after=True, pacing_long_retry_after=True,
            pacing_clients=[client_scope], accounts={},
        )
    config.write_text(json.dumps(cfg))
    log = (folder / "host.log").open("a")

    def start(binary=host):
        return subprocess.Popen(
            [binary, "--local-model", "-config", config],
            cwd=folder,
            env={**os.environ, "HOME": str(folder), "USERPROFILE": str(folder)},
            stdout=log,
            stderr=subprocess.STDOUT,
        )

    def stop(p):
        p.terminate()
        try:
            p.wait(7)
        except subprocess.TimeoutExpired:
            p.kill()
            p.wait()

    def api(path, method="GET", body=None, token=admin, headers=None):
        req = Request(
            url + path,
            method=method,
            data=None if body is None else json.dumps(body).encode(),
            headers={
                "Authorization": "Bearer " + token,
                "Content-Type": "application/json",
                **(headers or {}),
            },
        )
        with urlopen(req, timeout=18) as res:
            return res.read(), res.headers

    def overview():
        return json.loads(api(MANAGEMENT + "/status")[0])

    def status():
        return {r["id"]: r for r in overview()["accounts"]}

    def message(
        stream=False, model=MODEL, session=None, *, claude_session=None, claude_prompt=None,
        token=client, opt_in=None, marker=None,
    ):
        headers = (
            {"X-Claude-Code-Session-Id": claude_session}
            if claude_session
            else {"X-Session-ID": session or secrets.token_hex(16)}
        )
        if claude_prompt:
            headers["X-Claude-Code-Prompt-Id"] = claude_prompt
            headers["X-Claude-Code-Request-Class"] = "main"
        if opt_in:
            headers["X-Override-Reserve"] = opt_in
        if marker:
            headers["X-Quota-Pacing"] = marker
        return api(
            "/v1/messages",
            "POST",
            {
                "model": model,
                "max_tokens": 12,
                "stream": stream,
                "messages": [{"role": "user", "content": "fixture"}],
            },
            token,
            {"anthropic-version": "2023-06-01", **headers},
        )[0]

    def rule(policy, account="personal.json"):
        raw, headers = api(CONFIG)
        config = json.loads(raw)
        config["accounts"][account] = policy
        api(CONFIG, "PUT", config, headers={"If-Match": headers["ETag"]})

    def switches(**changes):
        raw, headers = api(CONFIG)
        config = json.loads(raw)
        assert config["history_path"] == str(history)
        api(CONFIG, "PUT", {**config, **changes}, headers={"If-Match": headers["ETag"]})
        storage = "sqlite" if changes["history_enabled"] else "memory"
        eventually(
            lambda: (
                changes.items() <= (data := overview())["settings"].items()
                and data["forecast"]["storage"] == storage
            )
        )

    def stored_weekly():
        with closing(sqlite3.connect(history.as_uri() + "?mode=ro", uri=True)) as db:
            return db.execute(
                "SELECT reset_ns, used FROM quota_history WHERE window = 'weekly'"
            ).fetchall()

    def stored_team_usage():
        account = hashlib.sha256(b"claude\0team.json").hexdigest()
        with closing(sqlite3.connect(history.as_uri() + "?mode=ro", uri=True)) as db:
            db.execute("PRAGMA query_only = ON")
            db.row_factory = sqlite3.Row
            return db.execute(
                "SELECT * FROM usage_5m WHERE provider = 'claude' AND account = ?",
                (account,),
            ).fetchall()

    def stored_bindings(name="team.json"):
        account = hashlib.sha256(b"claude\0" + name.encode()).hexdigest()
        with closing(sqlite3.connect(history.as_uri() + "?mode=ro", uri=True)) as db:
            rows = db.execute(
                "SELECT session_hash FROM session_bindings WHERE account = ? AND observed_ns > 0",
                (account,),
            )
            return {key for (key,) in rows}

    def team_priority(priority):
        api("/v8/management/credentials/fields", "PATCH", {"name": "team.json", "priority": priority})
        eventually(lambda: status()["team.json"]["priority"] == priority)

    def refresh(**scope):
        return json.loads(api(MANAGEMENT + "/refresh", "POST", scope)[0])

    def used(account):
        return (status()[account]["sample"] or {}).get("used")

    def assert_five_hour(account, expected_used, source):
        row = eventually(
            lambda: (
                (r := status()[account])
                and (r.get("five_hour") or {}).get("used") == expected_used
                and r
            )
        )
        assert row["five_hour_fresh"] and row["five_hour_source"] == source, row
        assert (
            datetime.fromisoformat(row["five_hour"]["reset"]).timestamp()
            == Provider.five_hour_reset
        )

    def assert_quota_refusal(code, reason, **options):
        hits = Provider.hits.copy()
        for stream in (False, True):
            try:
                message(stream, **options)
            except HTTPError as error:
                with error:
                    assert error.code == code, error.code
                    assert json.load(error)["error"]["type"] == reason
                    if code == 503:
                        delay = error.headers.get("Retry-After", "")
                        assert delay.isdecimal() and int(delay) > 0, error.headers
                        assert error.headers.get("x-should-retry") == "true"
                    else:
                        assert "Retry-After" not in error.headers
                        assert "x-should-retry" not in error.headers
            else:
                raise AssertionError(f"Expected HTTP {code}, stream={stream}")
        assert Provider.hits == hits

    p = start(initial_host)
    try:
        eventually(lambda: overview()["accounts"] == [])
        if projects:
            from claude_retry_after import mcp_run

            add_accounts(["team"])
            eventually(lambda: MODEL in status()["team.json"]["models"])
            assert overview()["projects_enabled"]
            Provider.release.set()
            Provider.quota_release.set()
            with tempfile.TemporaryDirectory() as home:
                assert mcp_run(Path(home), url, 0, 1, 45, worker_key=client, project_registry=registry)
            assert list(registry.glob("*.json")), "SessionStart did not register a session"
            start = int(time.time()) // 300 * 300
            query = {"edges": [start - 300, start + 300], "provider": "claude"}
            def project_rows():
                report = json.loads(api(MANAGEMENT + "/statistics", "POST", {**query, "projects": True})[0])
                return report["projects"]["rows"]

            rows = eventually(project_rows)
            assert any(row["project"] == "main" and row["success"] for row in rows), rows
            assert "projects" not in json.loads(api(MANAGEMENT + "/statistics", "POST", query)[0])
            print("PASS: Claude Code MCP linked worktree → SessionStart → local proxy → SQLite → Projects")
            return
        if pacing:
            add_accounts(["team"])
            eventually(lambda: MODEL in status()["team.json"]["models"])
            Provider.release.set()
            Provider.quota_release.set()
            for _ in range(2):
                assert b"team" in message(marker="worker", claude_session=SESSION)
            assert_five_hour("team.json", 55, "passive")
            Provider.daily_reset = int(time.time()) + 25

            def refusal(**options):
                try:
                    message(**options)
                except HTTPError as error:
                    with error:
                        assert error.code == 429
                        return json.load(error), error.headers.get("Retry-After")
                raise AssertionError("Expected HTTP 429")

            def daily_deadline():
                # Wait until the inventory scan includes the fixture host's 5s jitter.
                team = status()["team.json"]
                if not team["unavailable"] or not team.get("model_holds"):
                    return None
                hold = team["model_holds"][0]
                reason = "model" if Provider.retry_after else "team_daily"
                assert hold["model"] == MODEL and hold["reason"] == reason, hold
                retry = datetime.fromisoformat(hold["retry_at"]).timestamp()
                return retry if retry > provider_deadline else None

            provider_deadline = Provider.daily_reset
            refusal(marker="worker")
            retry = eventually(daily_deadline)
            assert status()["team.json"]["five_hour"]["used"] == 55
            time.sleep(max(0, retry - time.time() - 15))
            hits = Provider.hits.copy()

            def blocked_client(index, **options):
                body, delay = refusal(marker="worker", stream=bool(index % 2), **options)
                assert body["error"]["type"] == "rate_limit_error"
                assert body["error"]["message"].startswith("No account can serve"), body
                assert 1 <= int(delay) <= 15
                assert time.time() + int(delay) >= retry
                return time.time() + int(delay), int(delay)

            # CPA assigns a new HTTP request ID on every POST. Only the
            # Claude session and prompt IDs stay the same between retries.
            session_id, prompt_id = str(uuid4()), str(uuid4())
            prompt = {"claude_session": session_id, "claude_prompt": prompt_id}
            first_due, first_hint = blocked_client(0, **prompt)
            second_due, _ = blocked_client(0, **prompt)
            with concurrent.futures.ThreadPoolExecutor(15) as pool:
                again, _ = max(pool.map(blocked_client, range(15)))
            assert Provider.hits == hits

            def hint_outcomes():
                with closing(sqlite3.connect(history.as_uri() + "?mode=ro", uri=True)) as db:
                    return dict(db.execute(
                        "SELECT detail, sum(events) FROM routing_5m WHERE account='' AND "
                        "(kind='pacing_hint' OR (kind='request_outcome' AND detail='pacing_429')) GROUP BY detail"
                    ))

            # The host can independently cool down a whole credential. A
            # different model must never see our synthetic rejection.
            for options in (
                {}, {"marker": "worker", "token": other_client},
                {"marker": "worker", "opt_in": "true"}, {"marker": "worker", "model": SONNET},
            ):
                try:
                    message(**options)
                except HTTPError as error:
                    with error:
                        assert error.code == 429
                        assert b"No account can serve" not in error.read()
            time.sleep(max(0, max(again, first_due, second_due) - time.time()))
            hits = Provider.hits.copy()
            hour = int(time.time()) // 3600 * 3600
            query = {"edges": [hour - 3600, hour, hour + 3600], "provider": "claude", "model": MODEL}

            def prompt_report(successes):
                raw, _ = api(MANAGEMENT + "/statistics", "POST", query)
                assert session_id.encode() not in raw and prompt_id.encode() not in raw
                stats = json.loads(raw)
                # Wait for the terminal callback of each successful POST,
                # including the two warm-up requests, before checking the job.
                if sum(row["events"] for row in stats["routing"]
                       if row["kind"] == "request_outcome" and row["detail"] == "succeeded") < successes:
                    return None
                rows = [r for r in stats["pacing"].get("retries", []) if r["kind"] == "prompt"]
                assert len(rows) == 1, rows
                return rows[0]

            # A different prompt in this same session must not close the wait.
            assert b"team" in message(marker="worker", claude_session=session_id, claude_prompt=str(uuid4()))
            pending = eventually(lambda: prompt_report(3))
            assert pending["resumed"] == 0, pending
            assert b"team" in message(marker="worker", **prompt)
            resumed = eventually(lambda: prompt_report(4))
            assert {
                "model": MODEL, "responses": 2, "jobs": 1, "resumed": 1, "with_hint": 1,
            }.items() <= resumed.items(), resumed
            assert resumed["median_hint_seconds"] == first_hint, resumed
            assert resumed["median_wait_seconds"] >= first_hint - 1, resumed
            assert Provider.hits == hits + ["team", "team"]
            hits = Provider.hits.copy()
            with concurrent.futures.ThreadPoolExecutor(15) as pool:
                replies = list(pool.map(lambda i: message(marker="worker", stream=bool(i % 2)), range(15)))
                assert all(b"team" in response for response in replies)
            assert Provider.hits == hits + ["team"] * 15

            if claude:
                from claude_retry_after import mcp_run

                # The provider's Retry-After outlasts the daily window.
                Provider.daily_reset = int(time.time()) + 30
                Provider.retry_after = 85
                provider_deadline = time.time() + Provider.retry_after + 3
                refusal(marker="worker")
                retry = eventually(daily_deadline)
                Provider.retry_after = 0
                hits = Provider.hits.copy()
                started = time.time()
                assert retry - started > 60
                with tempfile.TemporaryDirectory() as home:
                    assert mcp_run(Path(home), url, 21_600_000, 10, 160, worker_key=client)
                assert time.time() >= retry and Provider.hits == hits + ["team"]
                eventually(lambda: hint_outcomes().get("confirmed") == 18)
                print(f"PASS: Claude Code resumed through the plugin after {time.time() - started:.1f}s, "
                      f"host deadline +{retry - started:.1f}s.", flush=True)

            # Ask for the deadline, without sleeping nearly five hours.
            Provider.daily_reset = int(time.time()) + 17_960
            provider_deadline = Provider.daily_reset
            refusal(marker="worker")
            retry = eventually(daily_deadline)
            hits = Provider.hits.copy()
            sent = time.time()
            body, delay = refusal(marker="worker-long", stream=True)
            received = time.time()
            assert body["error"]["type"] == "rate_limit_error"
            assert body["error"]["message"].startswith("No account can serve"), body
            assert 30 < int(delay) <= 18_000
            assert sent + int(delay) < retry + 1 and received + int(delay) >= retry
            assert Provider.hits == hits
            # A short-only worker may get the host's own cooldown response.
            body, _ = refusal(marker="worker")
            assert not body["error"]["message"].startswith("No account can serve"), body
            add_accounts(["personal"])
            eventually(lambda: MODEL in status()["personal.json"]["models"])
            assert status()["team.json"]["model_holds"]
            hits = Provider.hits.copy()
            assert b"personal" in message(marker="worker-long")
            assert Provider.hits == hits + ["personal"]
            # A refusal in a successful HTTP stream is terminal. Even with
            # another eligible account there must be just one upstream call.
            Provider.samples["backup"] = 20
            Provider.five_hour_used["backup"] = 5
            add_accounts(["backup"])
            eventually(lambda: MODEL in status()["backup.json"]["models"])
            Provider.policy_refusal = True
            for stream in (True, False):
                attempts = len(Provider.hits)
                try:
                    response = message(marker="worker-long", stream=stream)
                    assert stream and b"refusal" in response
                except HTTPError as error:
                    with error:
                        assert error.code == 400
                        assert "Retry-After" not in error.headers
                        response = error.read()
                assert b"reasoning_extraction" in response
                assert len(Provider.hits) == attempts + 1
                affected = Provider.hits[-1] + ".json"
                eventually(lambda: status()[affected].get("last_refusal_at"))
                assert not status()[affected].get("model_holds")
                assert not status()["team.json"].get("last_refusal_at")
            count = 19 if claude else 18
            eventually(lambda: hint_outcomes() == {"generated": count, "confirmed": count, "pacing_429": count})

            def policy_refusals():
                with closing(sqlite3.connect(history.as_uri() + "?mode=ro", uri=True)) as db:
                    return db.execute(
                        "SELECT sum(events) FROM routing_5m WHERE kind='failure' AND detail='policy_refusal'"
                    ).fetchone()[0]

            eventually(lambda: policy_refusals() == 2)
            with closing(sqlite3.connect(history.as_uri() + "?mode=ro", uri=True)) as db:
                assert db.execute(
                    "SELECT sum(requests) FROM cache_resumptions_5m WHERE gap='under_5m'"
                ).fetchone()[0] == 2  # Warm-up pair and the two successful prompts in one session.
            assert not Provider.leaked_pacing_header.is_set()
            if system in ("darwin", "linux"):
                worker = str(uuid4())
                digest = hashlib.sha256(b"quota-project:v1\0" + worker.encode()).hexdigest()
                path = registry / (digest + ".json")
                path.write_text(json.dumps(dict(version=1, project="a" * 64, name="demo", group="bug", issue=42)))
                path.chmod(0o600)
                hits = len(Provider.hits)
                try:
                    response = message(claude_session=worker, stream=True)
                    assert b"reasoning_extraction" in response
                except HTTPError as error:
                    with error:
                        assert error.code == 400 and b"reasoning_extraction" in error.read()
                Provider.policy_refusal = False
                eventually(lambda: (review / (digest + ".hold")).is_file())
                assert len(Provider.hits) == hits + 1
                for params in ({}, {"marker": "worker-long", "stream": True}, {"opt_in": "true"}):
                    try:
                        message(claude_session=worker, **params)
                        raise AssertionError("worker reached the provider after a refusal")
                    except HTTPError as error:
                        with error:
                            body = error.read()
                            assert error.code == 400 and b"manual review" in body and b"[reasoning_extraction]" in body
                            assert "Retry-After" not in error.headers and error.headers["X-Should-Retry"] == "false"
                assert len(Provider.hits) == hits + 1
                assert message(claude_session=str(uuid4()))
                subprocess.run([sys.executable, str(ROOT / "scripts/quota-review"), "reviewed", digest,
                                "--registry", str(registry), "--directory", str(review)], check=True)
                assert message(claude_session=worker)
                assert len(Provider.hits) == hits + 3
                eventually(lambda: policy_refusals() == 3)
                with closing(sqlite3.connect(history.as_uri() + "?mode=ro", uri=True)) as db:
                    assert db.execute("SELECT sum(attempts) FROM refusal_5m WHERE issue=42").fetchone()[0] == 1
                print("PASS: held worker stopped before selection, other session unaffected, manual release verified.")
            print("PASS: 15/15 worker retries, two 429s and one resumed prompt, long deadline, "
                  "free alternative, no replay or switch on either policy refusal.")
            return
        if outcomes and not migrate_from:
            # One reserved account, no fallback. Test the final HTTP response,
            # including a stream rejected before the first event is written.
            add_accounts(["personal"])
            eventually(lambda: status()["personal.json"]["gate"] == "unknown")
            assert_quota_refusal(503, "weekly_quota_unknown")
            # The final candidate supplies the response. A paused fallback
            # must keep its own 429 even if the primary returned a 503.
            rule({"limit": 0}, "team.json")
            add_accounts(["team"])
            eventually(lambda: status()["team.json"]["gate"] == "limit")
            assert_quota_refusal(429, "weekly_quota_limit")
            (auth / "team.json").unlink()
            eventually(lambda: "team.json" not in status())
            assert not Provider.quota_reads
            rule({"limit": 25})
            eventually(lambda: status()["personal.json"]["policy"]["limit"] == 25)
            switches(auto_refresh=True, history_enabled=True)
            assert Provider.quota_entered.wait(10)
            with concurrent.futures.ThreadPoolExecutor(15) as pool:
                sessions = [f"fixture-startup-{i}" for i in range(15)]
                results = [pool.submit(message, claude_session=s) for s in sessions]
                try:
                    done, _ = concurrent.futures.wait(
                        results, timeout=2, return_when=concurrent.futures.FIRST_COMPLETED
                    )
                    assert not done, "request returned before the quota check finished"
                    assert not Provider.hits, "unverified quota admitted traffic"
                finally:
                    Provider.quota_release.set()
                for result in results:
                    assert json.loads(result.result())["content"][0]["text"] == "personal"
            assert Provider.hits == ["personal"] * 15
            assert Provider.quota_reads == [("personal", False)]

            def saved_waits():
                with closing(sqlite3.connect(history.as_uri() + "?mode=ro", uri=True)) as db:
                    return db.execute(
                        "SELECT coalesce(sum(events), 0) FROM routing_5m "
                        "WHERE kind = 'quota_wait' AND detail = 'succeeded'"
                    ).fetchone()[0]

            eventually(lambda: saved_waits() == 15)
            if official:
                # Both streaming and non-streaming requests failed before
                # execution. The mixed 503 -> 429 chain ends in just one 429.
                with closing(sqlite3.connect(history.as_uri() + "?mode=ro", uri=True)) as db:
                    endpoints = dict(db.execute(
                        "SELECT detail, sum(events) FROM routing_5m "
                        "WHERE kind = 'request_outcome' GROUP BY detail"
                    ))
                assert endpoints == {
                    "quota_unknown_503": 2, "weekly_reserve_429": 2, "succeeded": 15
                }, endpoints
                print("PASS: terminal responses match HTTP 503, 429 and 15 successes.", flush=True)
            rule({"limit": 20})
            eventually(lambda: status()["personal.json"]["gate"] == "limit")
            assert_quota_refusal(429, "weekly_quota_limit")
            print("PASS: shared quota recovery for 15 callers and HTTP retry hints.", flush=True)

            if official:
                # Only one Claude account is installed, exactly at its reserve.
                # The review and ordinary workers share both key and session ID.
                access = MANAGEMENT + "/reserve-access"
                account = "personal.json"
                shared = "fixture-reserve-review"
                review = {"opt_in": "true", "claude_session": shared}
                assert overview()["reserve_clients"] == ["Claude"]
                assert_quota_refusal(429, "weekly_quota_limit", **review)
                for mode in ("15m", "session", "until"):
                    grant = {"client": "Claude", "keep": 5}
                    if mode == "until":
                        grant["reset"] = datetime.fromtimestamp(Provider.reset, UTC).isoformat()
                        grant["until"] = datetime.fromtimestamp(int(time.time()) + 900, UTC).isoformat()
                        rule({"limit": 20, "reserve_access": grant})
                        eventually(lambda: status()[account].get("reserve_access"))
                    else:
                        api(access, "POST", {"account_id": account, "mode": mode, **grant})
                    assert_quota_refusal(429, "weekly_quota_limit", token=other_client, **review)
                    # The quota service and the response headers can round
                    # either way. A review must not reopen the reserve.
                    Provider.samples["personal"] = 19
                    try:
                        assert b"personal" in message(**review)
                    finally:
                        Provider.samples["personal"] = 20
                    assert_quota_refusal(429, "weekly_quota_limit", claude_session=shared)
                    for value in ("unrecognized", "80%"):
                        assert_quota_refusal(
                            429, "weekly_quota_limit", claude_session=shared, opt_in=value
                        )
                    if mode == "session":
                        assert_quota_refusal(
                            429, "weekly_quota_limit", opt_in="true", claude_session="fixture-other"
                        )
                    Provider.release.set()
                    try:
                        assert b"personal" in message(stream=True, claude_session=shared, opt_in="10%")
                    finally:
                        Provider.release.clear()
                        Provider.entered.clear()
                    row = status()[account]
                    assert row["gate"] == "limit" and not row["override"]
                    assert row["reserve_access"]["admissions"] == 2
                    if mode == "until":
                        rule({"limit": 20})
                        eventually(lambda: not status()[account].get("reserve_access"))
                    else:
                        api(access, "POST", {"account_id": account, "mode": "revoke"})
                    assert_quota_refusal(429, "weekly_quota_limit", **review)
                assert not Provider.leaked_reserve_header.is_set()
                print("PASS: scoped reserve access, session isolation and revocation.", flush=True)

            stop(p)
            if official:
                # Restart with a higher-priority alternative. Send returning
                # sessions as soon as the host registers the model.
                add_accounts(["team"], team_rank=15)
                restart = json.loads(json.dumps(cfg))
                restart["plugins"]["configs"][PLUGIN].update(
                    auto_refresh=True, accounts={"personal.json": {"limit": 25}},
                )
                config.write_text(json.dumps(restart))
                Provider.hits.clear()
                Provider.quota_entered.clear()
                Provider.quota_release.clear()
                p = start()
                eventually(lambda: MODEL.encode() in api("/v1/models", token=client)[0])
                with concurrent.futures.ThreadPoolExecutor(8) as pool:
                    results = [pool.submit(message, claude_session=s) for s in sessions[:8]]
                    try:
                        assert Provider.quota_entered.wait(10)
                        done, _ = concurrent.futures.wait(
                            results, timeout=1, return_when=concurrent.futures.FIRST_COMPLETED
                        )
                        assert not done and not Provider.hits, (
                            "premature fallback", Provider.hits, [f.exception() for f in done]
                        )
                    finally:
                        Provider.quota_release.set()
                    for result in results:
                        assert b"personal" in result.result()
                assert Provider.hits == ["personal"] * 8
                eventually(lambda: overview()["binding_restores"].get("claude") == 8)
                assert b"team" in message(claude_session="fixture-new-after-cold-start")
                stop(p)
                # Even with a healthy alternative, an unresolved startup
                # check must produce a retryable 503 for the whole request.
                Provider.quota_denials["personal"] = 503
                Provider.hits.clear()
                p = start()
                try:
                    eventually(lambda: "503" in status()["personal.json"].get("error", ""))
                    assert_quota_refusal(503, "weekly_quota_unknown", claude_session=sessions[8])
                    assert b"team" in message(claude_session="fixture-new-during-outage")
                    assert Provider.hits == ["team"]
                finally:
                    del Provider.quota_denials["personal"]
                stop(p)
                (auth / "team.json").unlink()
                print("PASS: restart preserves eight sessions and returns HTTP 503 without fallback.", flush=True)
            (auth / "personal.json").unlink()
            Provider.hits.clear()
            Provider.quota_reads.clear()
            history = folder / "routing.sqlite"
            cfg["plugins"]["configs"][PLUGIN]["history_path"] = str(history)
            config.write_text(json.dumps(cfg))
            p = start(initial_host)
            eventually(lambda: overview()["accounts"] == [])
        Provider.quota_release.set()
        add_accounts(Provider.samples)
        eventually(lambda: len(status()) == 3)
        eventually(lambda: overview()["forecast"]["storage"] == "sqlite")
        defaults = {
            "claude_routing": True,
            "codex_routing": False,
            "history_enabled": True,
        }
        assert defaults.items() <= overview()["settings"].items()
        assert overview()["settings"]["auto_refresh"] is False
        assert initial.items() <= overview()["settings"].items()
        routing = json.loads(api("/v8/management/config/routing")[0])
        assert routing["session-affinity"] is True
        assert routing["session-affinity-rebind-on"] == "quota"
        forecasts = overview()["forecast"]["providers"]
        assert (
            forecasts["claude"]["accounts"] == 2 and not forecasts["claude"]["complete"]
        )
        assert (
            forecasts["codex"]["accounts"] == 1 and not forecasts["codex"]["complete"]
        )
        # Cover the dashboard assets, its two read APIs and at least one five-second inventory tick.
        assets = "/v0/resource/plugins/" + PLUGIN + "/"
        for asset in (
            "overview", "dashboard.js", "dashboard.css", "pricing.js", "statistics.js", "statistics.css"
        ):
            api(assets + asset)
        try:
            api(MANAGEMENT + "/statistics", "POST", {"edges": []})
        except HTTPError as error:
            assert error.code == 400
        else:
            raise AssertionError("Invalid statistics range accepted")
        until = time.monotonic() + 5.2
        while time.monotonic() < until:
            api("/v8/management/credentials")
            assert all(
                not row["sample"] and not row["five_hour"] and not row.get("error")
                for row in status().values()
            )
            time.sleep(0.3)
        assert not Provider.quota_reads, Provider.quota_reads
        assert json.loads(message(session=SESSION))["content"][0]["text"] == "team"
        eventually(lambda: used("team.json") == 10)
        assert status()["team.json"]["plan"]["weight"] == 20
        assert status()["team.json"]["sample_source"] == "passive"
        assert_five_hour("team.json", 55, "passive")
        assert not Provider.quota_reads, (
            "ordinary unreserved traffic performed a quota probe"
        )

        assert refresh(account_id="engineering.json")["scheduled"] == 1
        eventually(
            lambda: (
                status()["engineering.json"].get("error")
                == "Quota service is unreachable"
            )
        )
        assert not Provider.quota_reads, "broken global proxy was bypassed"
        assert refresh(account_id="personal.json")["scheduled"] == 1
        assert refresh(account_id="personal.json")["scheduled"] == 0
        eventually(lambda: status()["personal.json"]["gate"] == "limit")
        assert status()["personal.json"]["sample_source"] == "manual"
        assert_five_hour("personal.json", 3, "manual")
        assert Provider.quota_reads == [("personal", False)], Provider.quota_reads

        proxy_path = "/v8/management/config/requests/proxy-url"
        _, headers = api(proxy_path)
        api(proxy_path, "PUT", base, headers={"If-Match": headers["ETag"]})
        time.sleep(2.2)
        assert used("engineering.json") is None
        assert Provider.quota_reads == [("personal", False)], (
            "route change triggered a quota probe"
        )
        assert refresh(provider="codex")["scheduled"] == 1
        eventually(lambda: used("engineering.json") == 36)
        assert_five_hour("engineering.json", 100, "manual")
        assert status()["engineering.json"]["gate"] == "", (
            "the five-hour window was incorrectly used to enforce the weekly reserve"
        )
        assert Provider.quota_reads == [("personal", False), ("engineering", True)]
        assert Provider.hits == ["team"], Provider.hits
        usage = eventually(
            lambda: (u := status()["team.json"]["usage"]) and u["success"] == 1 and u
        )
        assert usage["failed"] == 0 and usage["models"] == [
            {"model": MODEL, "success": 1, "failed": 0}
        ]
        assert usage["input_tokens"] == 4 and usage["output_tokens"] == 1
        assert (
            usage["cache_read_tokens"] == 123 and usage["cache_creation_tokens"] == 45
        )
        assert usage["tracked_requests"] == 1 and usage["session_switches"] == 0
        assert usage["ttft_samples"] == 0 and usage["p95_ttft_ms"] is None
        Provider.five_hour_used["team"] = 61
        if initial_official:
            # Native fill-first must try the reserved higher-priority
            # credential. Advice would skip it before reaching the gate.
            switches(claude_routing=False, history_enabled=True)
        with concurrent.futures.ThreadPoolExecutor(3) as pool:
            results = [
                pool.submit(message, True, model) for model in (MODEL, SONNET, MODEL)
            ]
            assert Provider.entered.wait(5)
            eventually(lambda: status()["team.json"]["active"] == {MODEL: 2, SONNET: 1})
            data = overview()
            assert data["active_by_model"] == {MODEL: 2, SONNET: 1}
            assert data["active_by_provider_model"]["claude"] == data["active_by_model"]
            assert not data["active_by_provider_model"]["codex"]
            assert 0 < data["usage_seconds"] <= 900
            assert 0 < len(data["history"]) <= 60 and max(data["history"]) == 3
            assert max(data["history_by_provider"]["claude"]) == 3
            assert max(data["history_by_provider"]["codex"]) == 0
            Provider.release.set()
            for result in results:
                assert b"message_stop" in result.result()
        if initial_official:
            switches(claude_routing=True, history_enabled=True)
        eventually(
            lambda: (
                (team := status()["team.json"]) and not team["active"] and team["last"]
            )
        )
        assert_five_hour("team.json", 61, "passive")
        assert used("team.json") == 10
        # A peak stays visible for its second; a later idle second must return to zero.
        data = eventually(lambda: (d := overview()) and d["history"][-1] == 0 and d)
        assert not data["active_by_model"]
        assert not any(data["active_by_provider_model"].values())
        histories = [(data["history"], data["history_by_model"])]
        for provider, totals in data["history_by_provider"].items():
            histories.append((totals, data["history_by_provider_model"][provider]))
        for totals, layers in histories:
            assert all(len(bins) == len(totals) for bins in layers.values())
            for i, total in enumerate(totals):
                assert sum(bins[i] for bins in layers.values()) == total
            assert totals[-1] == 0
        for layers in (
            data["history_by_model"],
            data["history_by_provider_model"]["claude"],
        ):
            assert (2, 1) in zip(layers[MODEL], layers[SONNET])
        assert not any(map(any, data["history_by_provider_model"]["codex"].values()))
        # Compare completed generations before the deliberately cancelled stream.
        # A run can straddle a UTC bucket boundary, so compare totals.
        live = eventually(
            lambda: (u := status()["team.json"]["usage"]) and u["success"] == 4 and u
        )
        stored = eventually(
            lambda: (
                (rows := stored_team_usage())
                and sum(r["success"] for r in rows) >= 4
                and rows
            )
        )
        for field in (
            "success",
            "failed",
            "input_tokens",
            "output_tokens",
            "cached_tokens",
            "cache_read_tokens",
            "cache_creation_tokens",
            "tracked_requests",
            "session_switches",
        ):
            assert sum(r[field] for r in stored) == live[field], field
        assert sum(r["streams"] for r in stored) == 3
        assert sum(r["success"] for r in stored if r["model"] == SONNET) == 1
        assert sum(r["success"] for r in stored if r["model"] == MODEL) == 3
        assert sum(r["cache_creation_5m_tokens"] or 0 for r in stored) == 20
        assert sum(r["cache_creation_1h_tokens"] or 0 for r in stored) == 25
        hour = int(time.time()) // 3600 * 3600
        report_range = {"edges": [hour - 3600, hour, hour + 3600]}
        report = json.loads(api(MANAGEMENT + "/statistics", "POST", report_range)[0])
        assert report["available"] and report["enabled"] and report["through"]
        assert report["quota"] and report["timing"]
        assert report["cache_health_since"] and isinstance(report["cache_health"], list)
        if initial_official:
            assert report["request_outcome_since"] > 0
            def completed_requests():
                stats = json.loads(api(MANAGEMENT + "/statistics", "POST", report_range)[0])
                rows = [r for r in stats["routing"] if r["kind"] == "request_outcome"]
                return rows if sum(r["events"] for r in rows) >= 4 else None
            completed = eventually(completed_requests)
            assert sum(row["events"] for row in completed) == 4, completed
            assert sum(row["events"] for row in completed if row["detail"] == "succeeded_after_gate") == 3, completed
        assert report["plan_equivalents"] == []
        for field in ("success", "failed", "total_tokens", "cache_read_tokens"):
            assert sum(r[field] for r in report["usage"]) == sum(r[field] for r in stored)
        assert all(r["slot"] in (0, 1) for r in report["usage"])
        # Closing the downstream socket releases the live count even while a provider is blocked.
        Provider.entered.clear()
        Provider.release.clear()
        cancel = HTTPConnection("127.0.0.1", port, timeout=10)
        cancel.request(
            "POST",
            "/v1/messages",
            json.dumps(
                {
                    "model": MODEL,
                    "stream": True,
                    "max_tokens": 12,
                    "messages": [{"role": "user", "content": "fixture"}],
                }
            ),
            {
                "Authorization": "Bearer " + client,
                "Content-Type": "application/json",
                "anthropic-version": "2023-06-01",
            },
        )
        assert Provider.entered.wait(5)
        eventually(lambda: status()["team.json"]["active"].get(MODEL) == 1)
        cancel.close()
        eventually(lambda: not status()["team.json"]["active"])
        Provider.release.set()
        assert Provider.quota_reads == [("personal", False), ("engineering", True)], (
            "model traffic performed a quota probe"
        )
        rule({"limit": 19})
        eventually(lambda: status()["personal.json"]["policy"]["limit"] == 19)
        Provider.samples["engineering"] = 37
        time.sleep(2.2)
        assert used("engineering.json") == 36
        assert Provider.quota_reads == [("personal", False), ("engineering", True)], (
            "reserve edit triggered a quota probe"
        )
        assert refresh(account_id="engineering.json")["scheduled"] == 1
        eventually(lambda: used("engineering.json") == 37)
        resume_session = "fixture-resume-after-restart"
        if restore or migrate_from:
            previous_bindings = stored_bindings()
            if stock_upgrade:
                # The old host's reserve failover serves team but stays bound to personal.
                assert b"team" in message(claude_session="fixture-transient")
                team_priority(11)
            assert b"team" in message(claude_session=resume_session)
            saved_bindings = eventually(lambda: stored_bindings() - previous_bindings)
            assert all(isinstance(key, bytes) and len(key) == 32 for key in saved_bindings)
            if stock_upgrade:
                team_priority(1)
        reset = status()["personal.json"]["sample"]["reset"]
        old, headers = api(CONFIG)
        rule({"limit": 20, "override_until": reset})
        eventually(lambda: status()["personal.json"]["override"])
        try:
            api(CONFIG, "PUT", json.loads(old), headers={"If-Match": headers["ETag"]})
        except HTTPError as error:
            assert error.code == 412
        else:
            raise AssertionError("stale config write was accepted")
        # A reserve veto may leave native affinity on the first pick. Measure
        # the actual switch without overriding the host's decision.
        previous = status()
        selected = json.loads(message(session=SESSION))["content"][0]["text"] + ".json"
        eventually(
            lambda: (
                status()[selected]["usage"]["tracked_requests"]
                > previous[selected]["usage"]["tracked_requests"]
            )
        )
        assert status()[selected]["usage"]["session_switches"] == (
            selected == "personal.json"
        )
        assert b"personal" in message()
        before_restart = Provider.quota_reads.copy()
        stop(p)
        if stock_upgrade:
            assert len(stored_bindings() - previous_bindings) == 1, "saved a transient failover"
        with closing(sqlite3.connect(history)) as db:
            samples = db.execute("SELECT account, window FROM quota_history").fetchall()
            assert {window for _, window in samples} == {"weekly", "five_hour"}
            assert len({key for key, _ in samples}) == 3
            assert all(len(key) == 64 and int(key, 16) for key, _ in samples)
            dump = "\n".join(db.iterdump())
            assert not any(
                name in dump for name in (*Provider.samples, SESSION, resume_session, "fixture-")
            )
            # Give the fixture accounts a weekly pace of four points per hour.
            for level in (10, 20) if affinity else (10,):
                for step in (1, 2):
                    db.execute(
                        """INSERT INTO quota_history
                           SELECT bucket - ? * 3, account, window, reset_ns,
                                  observed_ns - ? * 900000000000, used - ?
                           FROM quota_history WHERE window = 'weekly' AND used = ?
                           ORDER BY observed_ns DESC LIMIT 1""",
                        (step, step, step, level),
                    )
            db.commit()
        p = start()
        eventually(lambda: len(status()) == 3)
        eventually(lambda: overview()["forecast"]["storage"] == "sqlite")
        assert expected.items() <= overview()["settings"].items()
        assert status()["personal.json"]["gate"] == "unknown"
        assert overview()["settings"]["auto_refresh"] is False
        assert all(
            not row["sample"] and not row.get("error") and
            (not row["five_hour"] or (row["five_hour"]["rejected"] and row["five_hour_source"] == "saved"))
            for row in status().values()
        )
        assert Provider.quota_reads == before_restart
        Provider.rate_limited.add("engineering")
        # A manual check's cooldown also survives startup.
        eventually(lambda: all(
            not (after := row.get("refresh_after"))
            or datetime.fromisoformat(after).timestamp() <= time.time()
            for row in status().values()
        ))
        assert refresh()["scheduled"] == 3
        eventually(lambda: status()["personal.json"]["override"])
        eventually(
            lambda: (
                status()["engineering.json"].get("error")
                == "Quota service returned HTTP 429"
            )
        )
        eventually(lambda: used("team.json") == 10)
        after_click = Provider.quota_reads.copy()
        if affinity:
            # Each Claude account has a restored trend. The temporary reserve
            # release applies only through the first shared reset.
            plan = eventually(lambda: overview()["capacity"].get("claude"))
            assert plan["mode"] == "average" and len(plan["points"]) == 169
            assert plan["remaining"] == 85 and plan["points"][0]["remaining"] == 85
            assert sum(item["added"] for item in plan["resets"]) == 60
            assert abs(plan["sustainable_per_day"] - 60 / 7) < 1e-8
            assert plan["unmet"] > 0 and plan["gaps"]
            assert not {"workweek", "reset_first", "gap_free_factor"}.intersection(plan)
            comparison = json.loads(api(MANAGEMENT + "/status?workweek=Asia%2FKolkata")[0])["capacity"]["claude"]
            weekdays = comparison["workweek"]
            assert 0 < comparison["gap_free_factor"] < 1
            assert weekdays["gap_free_factor"] >= comparison["gap_free_factor"] - 1e-8
            assert comparison["reset_first"]["gap_seconds"] > 0
            assert abs(weekdays["demand_per_day"] - comparison["demand_per_day"] * 5 / 7) < 1e-8
            assert abs(sum(gap["unmet"] for gap in weekdays["gaps"]) - weekdays["unmet"]) < 1e-8
            snapshot = overview()
            plan = snapshot["capacity"]["claude"]
            keys = {a["forecast"]["pool_key"] for a in snapshot["accounts"] if a["provider"] == "claude"}
            assert set(plan["windows"]) == keys
            assert all("next_limit" in window for window in plan["windows"].values())
            assert snapshot["forecast"]["providers"]["claude"]["empty_at"] == plan["gaps"][0]["start"]
        assert sorted(after_click[len(before_restart) :]) == sorted(
            [("engineering", True), ("personal", False), ("team", False)]
        )
        if restore and official == initial_official:
            assert b"personal" in message(claude_session="fresh-after-restart")
            before = overview()["affinity_preferences"]["claude"]
            assert overview()["binding_restores"].get("claude", 0) == 0
            resumed_at = int(time.time())
            for _ in range(2):
                assert b"team" in message(claude_session=resume_session)
                eventually(lambda: overview()["binding_restores"].get("claude", 0) == 1)
                data = overview()
                assert data["binding_restores"]["claude"] == 1
                assert data["affinity_preferences"]["claude"] == before

            def restored():
                with closing(sqlite3.connect(history.as_uri() + "?mode=ro", uri=True)) as db:
                    # The snapshot and five-minute totals have different flush intervals.
                    if not db.execute(
                        "SELECT 1 FROM binding_restores_5m LIMIT 1"
                    ).fetchone():
                        return False
                    keys = db.execute(
                        "SELECT session_hash FROM session_bindings WHERE restored_ns IS NOT NULL"
                    )
                    return {key for (key,) in keys}

            restored_keys = eventually(restored)
            assert len(restored_keys) == 1 and restored_keys <= saved_bindings
            hour = resumed_at // 3600 * 3600
            # Keep both requests in range even if a clock hour rolls over.
            raw, _ = api(
                MANAGEMENT + "/statistics", "POST", {"edges": [hour, hour + 3600, hour + 7200]}
            )
            stats = json.loads(raw)
            assert stats["restore_supported"] and 0 < stats["restore_since"] <= resumed_at
            team = "team@example.invalid"
            binding = next(row for row in stats["bindings"] if row["account"] == team)
            assert binding["saved"] >= 1 and binding["restored"] == 1
            assert resumed_at <= binding["last_used"] <= int(time.time())
            assert sum(row["restored"] for row in stats["bindings"]) == 1
            assert sum(row["restored"] for row in stats["restores"]) == 1
            assert any(row["kind"] == "return" and row["detail"] == "confirmed"
                       and row["account"] == team for row in stats["routing"])
            assert all(
                row["account"] == team and row["slot"] in (0, 1)
                for row in stats["restores"]
            )
            for name in (SESSION, resume_session, "fresh-after-restart", "session_hash"):
                assert name.encode() not in raw
            for digest in (*saved_bindings, hashlib.sha256(b"claude\0team.json").digest()):
                assert digest.hex().encode() not in raw
                assert base64.b64encode(digest) not in raw
            print("PASS: explicit Claude session restored once across host restart.", flush=True)
            if official:
                # The host must also clear the persisted hint on explicit release.
                api("/v8/management/routing/session-affinity?session_id=" + resume_session, "DELETE")
                eventually(lambda: stored_bindings().isdisjoint(restored_keys))
                assert b"personal" in message(claude_session=resume_session)
                assert overview()["binding_restores"]["claude"] == 1
                print("PASS: explicit release invalidated the persisted binding.", flush=True)
        elif migrate_from:
            # A saved team binding alone cannot override the new host's native order.
            previous_personal = stored_bindings("personal.json")
            assert b"personal" in message(claude_session=resume_session)
            assert not overview()["binding_restores"]
            if official:
                # Schema 16 scopes bindings with a different digest than the local patch.
                learned = eventually(lambda: stored_bindings("personal.json") - previous_personal)
                assert learned.isdisjoint(saved_bindings)
                print("PASS: learned a fresh binding after the restore key format changed.", flush=True)
        if affinity:
            assert overview()["settings"]["routing_supported"] is True
            assert b"personal" in message(session="warm-personal")
            # Both accounts can still serve. Only the forecast favors team.
            rule({"limit": 21})
            eventually(lambda: status()["personal.json"]["forecast"]["class"] == "short")
            rows = status()
            assert rows["personal.json"]["gate"] == ""
            assert rows["team.json"]["forecast"]["rank"] == 1
            before = overview()["affinity_preferences"]["claude"]
            assert b"personal" in message(session="warm-personal")
            assert overview()["affinity_preferences"]["claude"] == before
            assert b"team" in message(session="warm-team")
            if outcomes:
                eventually(
                    lambda: overview()["affinity_preferences"]["claude"]["applied"]
                    == before["applied"] + 1
                )
            after = overview()["affinity_preferences"]["claude"]
            for key in ("evaluated", "suggested", "lower_priority"):
                assert after[key] == before[key] + 1, (key, before, after)
            assert after["applied"] == before["applied"] + int(outcomes)
            assert after["superseded"] == after["unbound"] == 0
            if outcomes:
                def matched_execution():
                    with closing(sqlite3.connect(history.as_uri() + "?mode=ro", uri=True)) as db:
                        return db.execute(
                            "SELECT 1 FROM routing_5m WHERE kind='execution' AND detail='applied_succeeded'"
                        ).fetchone()
                eventually(matched_execution)
                hour = int(time.time()) // 3600 * 3600
                raw, _ = api(
                    MANAGEMENT + "/statistics", "POST", {"edges": [hour - 3600, hour, hour + 3600]}
                )
                report = json.loads(raw)
                coverage = "supported" if initial["binding_outcomes_supported"] else "partial"
                assert report["outcome_coverage"] == coverage
                assert any(row["kind"] == "execution" and row["detail"] == "applied_succeeded"
                           for row in report["routing"])
                if migrate_from and not restore:
                    # Current support and historical coverage are independent after a host change.
                    assert not report["restore_supported"]
                    assert (report["restore_since"] > 0) == initial["binding_restore_supported"]
                    assert report["restore_partial"]
                    assert not report["restores"]
                    assert report["bindings"] and all(row["restored"] == 0 for row in report["bindings"])
                    print(f"PASS: {coverage} outcome coverage across upgrade, no restores.", flush=True)
            switches(claude_routing=False, history_enabled=True)
            assert b"personal" in message(session="native-order")
            assert b"team" in message(session="warm-team")
            assert overview()["affinity_preferences"]["claude"] == after
            switches(**defaults)
            assert b"team" in message(session="new-team")
            assert b"personal" in message(session="native-order")
            assert Provider.quota_reads == after_click
            print("PASS: cold forecast picks, warm bindings and routing opt-out.", flush=True)
        rule({"limit": 20})
        eventually(lambda: status()["personal.json"]["gate"] == "limit")
        # Switch the running plugin to memory without losing the restored trend.
        pace = status()["team.json"]["forecast"]["weekly"]["rate"]
        assert pace > 0
        assert status()["team.json"]["forecast"]["pool_rate"] > 0
        switches(claude_routing=False, codex_routing=True, history_enabled=False)
        assert status()["team.json"]["forecast"]["weekly"]["rate"] == pace
        saved = stored_weekly()
        assert saved
        Provider.samples["team"] = 11
        after_manual = int(time.time())
        eventually(lambda: int(time.time()) > after_manual)
        assert b"team" in message(model=SONNET)
        eventually(lambda: used("team.json") == 11)
        assert status()["team.json"]["forecast"]["weekly"]["rate"] > pace
        assert stored_weekly() == saved
        switches(**defaults)
        assert used("team.json") == 11
        assert status()["team.json"]["forecast"]["weekly"]["rate"] > pace
        Provider.samples["team"] = 10
        rule({"limit": 20, "override_until": reset})
        eventually(lambda: status()["personal.json"]["override"])
        Provider.reset += 3600
        time.sleep(2.2)
        assert refresh(account_id="engineering.json")["scheduled"] == 0, (
            "Retry-After was ignored"
        )
        # A real model response observes the new reset and expires the old one-week override.
        assert b"personal" in message()
        eventually(
            lambda: (
                status()["personal.json"]["gate"] == "limit"
                and not status()["personal.json"]["override"]
            )
        )
        assert b"team" in message()
        assert Provider.quota_reads == after_click
        Provider.samples["personal"] = 10
        assert refresh(provider="claude")["scheduled"] == 2
        eventually(lambda: status()["personal.json"]["gate"] == "")
        tracked = status()["personal.json"]["usage"]["tracked_requests"]
        assert b"personal" in message(session="quota-failover")
        eventually(
            lambda: status()["personal.json"]["usage"]["tracked_requests"] > tracked
        )
        assert all(
            via_proxy == (name == "engineering")
            for name, via_proxy in Provider.quota_reads
        )
        # A failed model request must report the exhausting window with weekly headroom.
        # HTTP Dates only have whole-second precision; make this newer than the manual reading.
        after_manual = int(time.time())
        eventually(lambda: int(time.time()) > after_manual)
        before_rejection = Provider.quota_reads.copy()
        Provider.five_hour_used["personal"] = 100
        assert b"team" in message(session="quota-failover")
        eventually(lambda: status()["team.json"]["usage"]["session_switches"] == 1)
        assert_five_hour("personal.json", 100, "passive")
        assert used("personal.json") == 10 and status()["personal.json"]["gate"] == ""
        assert Provider.quota_reads == before_rejection
        # A new reset makes later observations distinct from the paused sample.
        eventually(lambda: (Provider.reset * 10**9, 10) in stored_weekly())
        assert all(used != 11 for _, used in stored_weekly()), (
            "paused data was backfilled"
        )
        eventually(lambda: any(r["session_switches"] > 0 for r in stored_team_usage()))
        hour = int(time.time()) // 3600 * 3600
        raw, _ = api(MANAGEMENT + "/statistics", "POST", {"edges": [hour - 3600, hour, hour + 3600]})
        assert b"quota-failover" not in raw
        assert any(row["switched"] and not row["idle"] and row["eligible"] and row["written_tokens"] > 0
                   for row in json.loads(raw)["cache_health"])
        # The only Sonnet response since restart happened during the pause.
        assert (
            sum(r["success"] for r in stored_team_usage() if r["model"] == SONNET) == 1
        )

        # The previous 429 still blocks engineering. Team keeps its schedule
        # while the reserved account needs a new, authoritative weekly reading.
        retry = status()["engineering.json"]["refresh_after"]
        stop(p)
        del cfg["plugins"]["configs"][PLUGIN]["auto_refresh"]
        cfg["requests"]["proxy-url"] = base
        config.write_text(json.dumps(cfg))
        Provider.quota_reads.clear()
        p = start()
        eventually(lambda: len(status()) == 3)
        assert datetime.fromisoformat(
            status()["engineering.json"]["refresh_after"]
        ) == datetime.fromisoformat(retry)
        assert refresh(account_id="engineering.json")["scheduled"] == 0
        eventually(lambda: used("personal.json") == Provider.samples["personal"])
        assert "next_auto_refresh" in status()["team.json"]
        assert Provider.quota_reads == [("personal", False)]

        # A reserve normally forces a live check on restart. Two denied
        # checks must suppress it even after the manual cooldown expires.
        def personal_ready():
            after = status()["personal.json"]["refresh_after"]
            return datetime.fromisoformat(after).timestamp() <= time.time()

        for code in (401, 403):
            eventually(personal_ready)
            Provider.quota_denials["personal"] = code
            assert refresh(account_id="personal.json")["scheduled"] == 1
            row = eventually(lambda code=code: (
                (r := status()["personal.json"]).get("error") == f"Quota service returned HTTP {code}" and r
            ))
            assert bool(row.get("auto_refresh_paused")) == (code == 403)
            assert ("next_auto_refresh" in row) == (code == 401)

        if system == "windows":  # terminate() skips the shutdown flush.
            with closing(sqlite3.connect(history.as_uri() + "?mode=ro", uri=True)) as db:
                eventually(lambda: db.execute("SELECT 1 FROM quota_states WHERE auth_paused_ns > 0").fetchone())
        stop(p)
        Provider.quota_denials.clear()
        Provider.quota_reads.clear()
        p = start()
        eventually(lambda: len(status()) == 3)
        eventually(personal_ready)
        # A host inventory tick can report a fresh login timestamp on startup.
        time.sleep(5.2)
        paused = status()["personal.json"]
        assert paused.get("auto_refresh_paused") and paused["auth_paused_at"] == row["last_check_error"], paused
        assert not paused["sample"] and paused["gate"] == "unknown" and "next_auto_refresh" not in paused
        assert refresh(provider="claude")["scheduled"] == 1
        eventually(lambda: used("team.json") == Provider.samples["team"])
        assert Provider.quota_reads == [("team", False)]
        assert refresh(account_id="personal.json")["scheduled"] == 1
        eventually(lambda: used("personal.json") == Provider.samples["personal"])
        recovered = status()["personal.json"]
        assert not recovered.get("auto_refresh_paused") and "next_auto_refresh" in recovered
        assert recovered["sample_source"] == "manual" and not recovered["gate"]
        print("PASS: quota denials pause automatic and bulk checks across restart until manual recovery.", flush=True)

        # An installation with no saved readings picks up the new default.
        stop(p)
        history = folder / "first-start.sqlite"
        cfg["plugins"]["configs"][PLUGIN]["history_path"] = str(history)
        config.write_text(json.dumps(cfg))
        Provider.rate_limited = {"personal"}
        Provider.quota_reads.clear()
        Provider.quota_agents.clear()
        started = time.time()
        p = start()
        eventually(lambda: len(status()) == 3)
        assert defaults.items() <= overview()["settings"].items()
        assert overview()["settings"]["auto_refresh"] is True
        for name in ("team", "engineering"):
            account = name + ".json"
            assert_five_hour(account, Provider.five_hour_used[name], "automatic")
            row = status()[account]
            assert row["sample_source"] == "automatic"
            assert row["sample"]["used"] == Provider.samples[name]
            due = datetime.fromisoformat(row["next_auto_refresh"]).timestamp()
            observed = datetime.fromisoformat(row["sample"]["at"]).timestamp()
            assert observed + 45 * 60 <= due <= time.time() + 75 * 60
        limited = eventually(
            lambda: (
                (r := status()["personal.json"]).get("error")
                == "Quota service returned HTTP 429"
                and r
            )
        )
        assert datetime.fromisoformat(limited["next_auto_refresh"]).timestamp() >= (
            started + 7200
        )
        # Poll through an inventory tick. Neither polling nor a manual click
        # during Retry-After should cause a duplicate automatic read.
        until = time.monotonic() + 5.2
        while time.monotonic() < until:
            assert len(status()) == 3
            time.sleep(0.3)
        assert refresh(account_id="personal.json")["scheduled"] == 0
        switches(auto_refresh=False, **defaults)
        assert all("next_auto_refresh" not in row for row in status().values())
        assert sorted(Provider.quota_reads) == [
            ("engineering", True),
            ("personal", False),
            ("team", False),
        ], Provider.quota_reads
        assert all(
            agent.startswith(PLUGIN + "/") and "automatic" in agent
            for agent in Provider.quota_agents
        ), Provider.quota_agents
        print(
            "PASS: loopback only, default automatic refresh and opt-out, scoped manual refresh, independent five-hour and weekly windows, passive traffic updates, proxy precedence, double-click and Retry-After protection, reserve fallback, stacked concurrency, SSE cleanup, restart, override, window replacement, SQLite pause and resume, persisted per-model usage, routing preferences, session switches and cache usage.",
            flush=True,
        )
        if serve:
            # Keep subsequent demo streams open briefly so the activity is visible in the browser.
            Provider.release.clear()
            # Test credentials exist only in this throwaway directory.
            keyfile = folder / "test-login"
            keyfile.write_text(admin)
            keyfile.chmod(0o600)
            print(
                "Browser fixture:",
                url + "/v0/resource/plugins/" + PLUGIN + "/overview",
                "test-login:",
                keyfile,
                flush=True,
            )
            threading.Event().wait()
    except Exception:
        log.flush()
        print((folder / "host.log").read_text()[-4500:])
        raise
    finally:
        Provider.release.set()
        Provider.quota_release.set()
        stop(p)
        log.close()
        broken_proxy.close()
        upstream.shutdown()
        upstream.server_close()


if __name__ == "__main__":
    cli = argparse.ArgumentParser(description=__doc__)
    cli.add_argument("source", type=Path)
    cli.add_argument("--serve", action="store_true")
    cli.add_argument("--projects", action="store_true")
    cli.add_argument("--pacing", action="store_true")
    cli.add_argument("--pacing-claude", action="store_true")
    args = cli.parse_args()
    signal.signal(signal.SIGTERM, lambda *_: sys.exit(0))
    with tempfile.TemporaryDirectory(prefix="weekly-quota-test-") as work:
        run(args.source.resolve(), Path(work), args.serve, args.pacing or args.pacing_claude, args.pacing_claude, args.projects)
