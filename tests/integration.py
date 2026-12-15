"""Exercise CPA's native plugin loader, HTTP management, real retries and SSE.
Usage: python3 tests/integration.py /path/to/CLIProxyAPI-8.1.25 [--serve]
The host and plugin use loopback upstreams. The plugin's manual double-click
cooldown is shortened in the test build.
"""

import argparse
import concurrent.futures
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
    release = threading.Event()
    entered = threading.Event()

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
        if name in self.rate_limited:
            self.send_response(429)
            self.send_header("Retry-After", "7200")
            self.end_headers()
            return
        self.reply(json.dumps(result))

    def do_POST(self):
        if not self.path.startswith("/v1/messages"):
            return self.send_error(404)
        token = self.headers.get("Authorization", "").removeprefix(
            "Bearer "
        ) or self.headers.get("x-api-key", "")
        name = token.removeprefix("fixture-")
        if name not in self.samples:
            return self.send_error(403)
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        self.hits.append(name)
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
    # This overlay applies to the two disposable builds only.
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


def run(source, folder, serve):
    upstream = ThreadingHTTPServer(("127.0.0.1", 0), Provider)
    upstream.daemon_threads = True
    thread = threading.Thread(target=upstream.serve_forever, daemon=True)
    thread.start()
    base = "http://127.0.0.1:" + str(upstream.server_port)
    target = json.loads(
        subprocess.check_output(["go", "env", "-json", "GOOS", "GOARCH"])
    )
    system, arch = target["GOOS"], target["GOARCH"]
    host = folder / ("fixture-host.exe" if system == "windows" else "fixture-host")
    paths = [
        source / "internal/runtime/executor" / ("claude_executor_" + s + ".go")
        for s in ("execute", "stream", "tokens")
    ]
    build(
        source,
        {
            p: [('baseURL = "https://api.anthropic.com"', 'baseURL = "' + base + '"')]
            for p in paths
        },
        host,
        "./cmd/server",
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

    def add_accounts():
        for name in Provider.samples:
            (auth / (name + ".json")).write_text(
                json.dumps(
                    {
                        "type": "codex" if name == "engineering" else "claude",
                        "email": name + "@example.invalid",
                        "priority": 10 if name == "personal" else 1,
                        "access_token": "fixture-" + name,
                        **({"proxy_url": "direct"} if name != "engineering" else {}),
                        "account_id": name,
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
    history = folder / "history.sqlite"
    cfg = {
        "config-version": 8,
        "server": {
            "host": "127.0.0.1",
            "port": port,
            "kv-store": {"path": str(folder / "kv.db")},
        },
        "access": {"api-keys": [client]},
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
                    "accounts": {
                        "personal.json": {"limit": 20},
                        "engineering.json": {"limit": 80},
                    },
                }
            },
        },
    }
    config = folder / "config.yaml"
    config.write_text(json.dumps(cfg))
    log = (folder / "host.log").open("a")

    def start():
        return subprocess.Popen(
            [host, "--local-model", "-config", config],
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

    def message(stream=False, model=MODEL, session=None):
        return api(
            "/v1/messages",
            "POST",
            {
                "model": model,
                "max_tokens": 12,
                "stream": stream,
                "messages": [{"role": "user", "content": "fixture"}],
            },
            client,
            {
                "anthropic-version": "2023-06-01",
                "X-Session-ID": session or secrets.token_hex(16),
            },
        )[0]

    def rule(policy):
        raw, headers = api(CONFIG)
        config = json.loads(raw)
        config["accounts"]["personal.json"] = policy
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

    p = start()
    try:
        eventually(lambda: overview()["accounts"] == [])
        add_accounts()
        eventually(lambda: len(status()) == 3)
        eventually(lambda: overview()["forecast"]["storage"] == "sqlite")
        defaults = {
            "claude_routing": True,
            "codex_routing": False,
            "history_enabled": True,
        }
        assert defaults.items() <= overview()["settings"].items()
        assert overview()["settings"]["auto_refresh"] is False
        assert overview()["settings"]["routing_supported"] is False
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
        for asset in ("overview", "dashboard.js", "dashboard.css"):
            api(assets + asset)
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
        with closing(sqlite3.connect(history)) as db:
            samples = db.execute("SELECT account, window FROM quota_history").fetchall()
            assert {window for _, window in samples} == {"weekly", "five_hour"}
            assert len({key for key, _ in samples}) == 3
            assert all(len(key) == 64 and int(key, 16) for key, _ in samples)
            dump = "\n".join(db.iterdump())
            assert not any(
                name in dump for name in (*Provider.samples, SESSION, "fixture-")
            )
            # Give the team account a measurable pace without waiting ten minutes.
            for step in (1, 2):
                db.execute(
                    """INSERT INTO quota_history
                       SELECT bucket - ? * 3, account, window, reset_ns,
                              observed_ns - ? * 900000000000, used - ?
                       FROM quota_history WHERE window = 'weekly' AND used = 10
                       ORDER BY observed_ns DESC LIMIT 1""",
                    (step, step, step),
                )
            db.commit()
        p = start()
        eventually(lambda: len(status()) == 3)
        eventually(lambda: overview()["forecast"]["storage"] == "sqlite")
        assert status()["personal.json"]["gate"] == "unknown"
        assert overview()["settings"]["auto_refresh"] is False
        assert all(
            not row["sample"] and not row["five_hour"] and not row.get("error")
            for row in status().values()
        )
        assert Provider.quota_reads == before_restart
        Provider.rate_limited.add("engineering")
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
        assert sorted(after_click[len(before_restart) :]) == sorted(
            [("engineering", True), ("personal", False), ("team", False)]
        )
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
        assert b"team" in message()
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
        assert b"personal" in message(session=SESSION)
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
        assert b"team" in message(session=SESSION)
        eventually(lambda: status()["team.json"]["usage"]["session_switches"] == 1)
        assert_five_hour("personal.json", 100, "passive")
        assert used("personal.json") == 10 and status()["personal.json"]["gate"] == ""
        assert Provider.quota_reads == before_rejection
        # A new reset makes later observations distinct from the paused sample.
        eventually(lambda: (Provider.reset * 10**9, 10) in stored_weekly())
        assert all(used != 11 for _, used in stored_weekly()), (
            "paused data was backfilled"
        )

        # An existing installation without the switch picks up the new default.
        stop(p)
        del cfg["plugins"]["configs"][PLUGIN]["auto_refresh"]
        cfg["requests"]["proxy-url"] = base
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
            "PASS: loopback only, default automatic refresh and opt-out, scoped manual refresh, independent five-hour and weekly windows, passive traffic updates, proxy precedence, double-click and Retry-After protection, reserve fallback, stacked concurrency, SSE cleanup, restart, override, window replacement, SQLite pause and resume, routing preferences, session switches and cache usage.",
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
        stop(p)
        log.close()
        broken_proxy.close()
        upstream.shutdown()
        upstream.server_close()


if __name__ == "__main__":
    cli = argparse.ArgumentParser(description=__doc__)
    cli.add_argument("source", type=Path)
    cli.add_argument("--serve", action="store_true")
    args = cli.parse_args()
    signal.signal(signal.SIGTERM, lambda *_: sys.exit(0))
    with tempfile.TemporaryDirectory(prefix="weekly-quota-test-") as work:
        run(args.source.resolve(), Path(work), args.serve)
