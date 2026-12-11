const assert = require("node:assert/strict");
const { readFileSync } = require("node:fs");
const path = require("node:path");
const { test } = require("node:test");
const vm = require("node:vm");

const ui = vm.createContext({
  document: { getElementById: () => ({}) },
  localStorage: { getItem: () => null },
  setInterval() {},
  Headers,
});
vm.runInContext(readFileSync(path.join(__dirname, "../web/dashboard.js"), "utf8"), ui);

const at = "2026-12-10T12:00:00Z";
const now = Date.parse(at);
const reset = "2026-12-10T15:00:00Z";
const seconds = String(Date.parse(reset) / 1000);
const models = ["opus", "sonnet"];
const account = { provider: "claude", models, cooldowns: [] };
const claude = (signals, observed_at = at) => ({ observed_at, signals });
const rejection = claude({
  "anthropic-ratelimit-unified-5h-status": "rejected",
  "anthropic-ratelimit-unified-5h-reset": seconds,
});

test("a host rejection survives plugin restart and expires at the reset", () => {
  const file = { model_quotas: { opus: rejection } };
  const row = { ...account, ...ui.mergeQuotaWindows(account, file, now) };
  assert.equal(row.five_hour.used, null);
  assert.equal(row.five_hour.rejected, true);
  assert.match(ui.availability(row, now).blocked, /5-hour limit reached/);
  assert.equal(ui.availability(row, Date.parse(reset)).blocked, "");
});

test("an older host snapshot cannot undo a new manual reading or a missing window", () => {
  const file = { quota: rejection };
  const later = "2026-12-10T12:01:00Z";
  const manual = { used: 40, reset, at: later };
  const row = { ...account, five_hour: manual, five_hour_source: "manual" };
  assert.equal(ui.mergeQuotaWindows(row, file, Date.parse(later)).five_hour, manual);
  const absent = { ...account, five_hour_absent_at: later };
  assert.equal(ui.mergeQuotaWindows(absent, file, Date.parse(later)).five_hour, undefined);
});

test("model and account observations report a single five-hour balance", () => {
  const file = {
    quota: claude({
      "Anthropic-Ratelimit-Unified-5h-Reset": seconds,
      "Anthropic-Ratelimit-Unified-5h-Utilization": "0.99",
    }),
    model_quotas: { opus: rejection },
  };
  const row = ui.mergeQuotaWindows(account, file, now);
  assert.equal(row.five_hour.used, 99);
  assert.equal(row.five_hour.rejected, true);
  assert.equal(row.five_hour_source, "passive");
  assert.equal(ui.mergeQuotaWindows(account, file, now + 6 * 60_000).five_hour_fresh, false);
  assert.equal(ui.mergeQuotaWindows(account, { quota: claude({}) }, now).five_hour, undefined);
});

test("Codex session usage can occupy either slot and can supply a relative reset", () => {
  for (const slot of ["Primary", "Secondary"]) {
    const observation = {
      observed_at: at,
      signals: {
        [`X-Codex-${slot}-Window-Minutes`]: "300",
        [`X-Codex-${slot}-Used-Percent`]: "0",
        [`X-Codex-${slot}-Reset-After-Seconds`]: "10800",
      },
    };
    const sample = ui.hostQuotaWindow("codex", observation, now, 300);
    assert.equal(sample.used, 0);
    assert.equal(Date.parse(sample.reset), Date.parse(reset));
    observation.signals[`X-Codex-${slot}-Window-Minutes`] = "10080";
    assert.equal(ui.hostQuotaWindow("codex", observation, now, 300), null);
  }
});

test("a model cooldown permits its siblings while a credential cooldown takes priority", () => {
  const row = {
    ...account,
    unavailable: true,
    next_retry_after: reset,
    cooldowns: [{ scope: "model", model_key: "opus", retry_at: reset }],
  };
  assert.equal(ui.availability(row, now).blocked, "");
  row.five_hour = { used: 100, reset, at };
  assert.match(ui.availability(row, now).blocked, /5-hour limit reached/);
  row.cooldowns.push({ scope: "credential", retry_at: reset });
  assert.match(ui.availability(row, now).blocked, /Cooling until/);
  const timer = row.cooldowns[1];
  timer.reason = "credential_quota";
  timer.retry_at = new Date(Date.parse(reset) + 25_000).toISOString();
  assert.match(ui.availability(row, now).blocked, /^5-hour limit reached · retry .*:25$/);
  timer.retry_at = new Date(Date.parse(reset) + 3_600_000).toISOString();
  assert.match(ui.availability(row, now).blocked, /^Cooling until/);
});

function connection(id, priority, fields = {}) {
  return { ...account, id, priority, active: {}, policy: {}, ...fields };
}

test("an empty weekly window rules out Up next until reset, even without a reserve", () => {
  const weeklyReset = "2026-12-11T06:00:00Z";
  const opusRetry = "2026-12-11T06:00:27Z";
  const row = connection("team", 10, {
    sample: { used: 100, reset: weeklyReset, at: "2026-12-10T10:00:00Z" },
    fresh: false,
    gate: "",
    five_hour: { used: 0, reset, at },
    unavailable: true,
    next_retry_after: opusRetry,
    cooldowns: [{ scope: "model", model_key: "opus", retry_at: opusRetry }],
  });
  const available = connection("personal", 1);
  const [first, second] = ui.routeOrder([row, available], now);
  assert.equal(first.account.id, "personal");
  assert.equal(first.blocked, "");
  assert.match(second.blocked, /weekly/i);
  assert.equal(second.availableAt, Date.parse(weeklyReset));
  const afterReset = ui.routeOrder([row, available], Date.parse(weeklyReset));
  assert.equal(afterReset[0].account.id, "team");
  assert.equal(afterReset[0].blocked, "");
});

test("overlapping windows and host cooldowns use the latest constraint on the next usable model", () => {
  const early = "2026-12-10T13:00:00Z";
  const late = "2026-12-10T18:00:00Z";
  const row = connection("both-windows", 1, {
    sample: { used: 100, reset: early, at },
    five_hour: { used: 100, reset, at },
    cooldowns: [
      { scope: "model", model_key: "opus", retry_at: late },
      { scope: "model", model_key: "sonnet", retry_at: early },
    ],
  });
  assert.equal(ui.availability(row, now).availableAt, Date.parse(reset));
  row.sample.reset = late;
  assert.equal(ui.availability(row, now).availableAt, Date.parse(late));
  row.sample.used = row.five_hour.used = 0;
  assert.equal(ui.availability(row, now).availableAt, Date.parse(early));
  row.cooldowns.push({ scope: "credential", retry_at: reset });
  assert.equal(ui.availability(row, now).availableAt, Date.parse(reset));
});

test("serving first, then eligible by priority, then by recovery time and priority", () => {
  const late = "2026-12-10T18:00:00Z";
  const accounts = [
    connection("disabled", 100, { disabled: true }),
    connection("late", 20, { sample: { used: 100, reset: late, at } }),
    connection("early-low", 0, { five_hour: { used: 100, reset, at } }),
    connection("early-high", 5, { five_hour: { used: 100, reset, at } }),
    connection("claude", 1),
    connection("codex", 4, { provider: "codex" }),
    connection("serving", -1, { active: { opus: 1 }, sample: { used: 100, reset, at } }),
  ];
  assert.deepEqual(Array.from(ui.routeOrder(accounts, now), r => r.account.id),
    ["serving", "codex", "claude", "early-high", "early-low", "late", "disabled"]);
});

test("a missing reading alone allows routing, while indefinite blocks have no predicted reset", () => {
  const row = connection("missing", 1);
  assert.equal(ui.availability(row, now).availableAt, 0);
  for (const fields of [
    { gate: "unknown" },
    { disabled: true },
    { requiresSignIn: true },
    { gate: "limit", policy: { limit: 0 }, sample: { used: 5, reset, at } },
  ]) {
    const state = ui.availability({ ...row, ...fields }, now);
    assert.ok(state.blocked);
    assert.equal(state.availableAt, Infinity);
  }
});

test("an expired host retry permits new requests even before the next status update", () => {
  const row = connection("cooling", 1, { unavailable: true, next_retry_after: reset });
  assert.equal(ui.availability(row, now).availableAt, Date.parse(reset));
  assert.equal(ui.availability(row, Date.parse(reset)).blocked, "");
  row.next_retry_after = "0001-01-01T00:00:00Z";
  assert.equal(ui.availability(row, now).availableAt, Infinity);
});

test("a stale reading at the reserve shows the reset and still requires a quota check", () => {
  const row = connection("reserved", 1, {
    gate: "unknown", policy: { limit: 80 }, sample: { used: 80, reset, at },
  });
  assert.match(ui.availability(row, now).blocked, /Weekly reserve reached.*quota check required/);
  assert.equal(ui.availability(row, now).availableAt, Date.parse(reset));
  row.policy.override_until = reset;
  assert.equal(ui.availability(row, now).blocked, "Waiting for weekly quota");
});

test("releasing a reserve makes the remaining quota available until the actual allowance runs out", () => {
  const row = connection("reserve", 5, {
    gate: "limit", policy: { limit: 80 }, sample: { used: 85, reset, at }, fresh: true,
  });
  assert.equal(ui.availability(row, now).availableAt, Date.parse(reset));
  row.override = true;
  row.gate = "";
  assert.equal(ui.availability(row, now).availableAt, 0);
  row.gate = "limit";
  row.sample.used = 100;
  assert.match(ui.availability(row, now).blocked, /weekly quota/i);
  assert.equal(ui.availability(row, now).availableAt, Date.parse(reset));
});
