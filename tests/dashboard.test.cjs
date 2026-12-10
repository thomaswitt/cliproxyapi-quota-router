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
  const row = { ...account, ...ui.mergeFiveHour(account, file, now) };
  assert.equal(row.five_hour.used, null);
  assert.equal(row.five_hour.rejected, true);
  assert.match(ui.blockedReason(row, now), /5-hour limit reached/);
  assert.equal(ui.blockedReason(row, Date.parse(reset)), "");
});

test("an older host snapshot cannot undo a new manual reading or a missing window", () => {
  const file = { quota: rejection };
  const later = "2026-12-10T12:01:00Z";
  const manual = { used: 40, reset, at: later };
  const row = { ...account, five_hour: manual, five_hour_source: "manual" };
  assert.equal(ui.mergeFiveHour(row, file, Date.parse(later)).five_hour, manual);
  const absent = { ...account, five_hour_absent_at: later };
  assert.equal(ui.mergeFiveHour(absent, file, Date.parse(later)).five_hour, undefined);
});

test("model and account observations report a single five-hour balance", () => {
  const file = {
    quota: claude({
      "Anthropic-Ratelimit-Unified-5h-Reset": seconds,
      "Anthropic-Ratelimit-Unified-5h-Utilization": "0.99",
    }),
    model_quotas: { opus: rejection },
  };
  const row = ui.mergeFiveHour(account, file, now);
  assert.equal(row.five_hour.used, 99);
  assert.equal(row.five_hour.rejected, true);
  assert.equal(row.five_hour_source, "passive");
  assert.equal(ui.mergeFiveHour(account, file, now + 6 * 60_000).five_hour_fresh, false);
  assert.equal(ui.mergeFiveHour(account, { quota: claude({}) }, now).five_hour, undefined);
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
    const sample = ui.hostFiveHour("codex", observation, now);
    assert.equal(sample.used, 0);
    assert.equal(Date.parse(sample.reset), Date.parse(reset));
    observation.signals[`X-Codex-${slot}-Window-Minutes`] = "10080";
    assert.equal(ui.hostFiveHour("codex", observation, now), null);
  }
});

test("a model cooldown permits its siblings while a credential cooldown takes priority", () => {
  const row = {
    ...account,
    unavailable: true,
    next_retry_after: reset,
    cooldowns: [{ scope: "model", model_key: "opus", retry_at: reset }],
  };
  assert.equal(ui.blockedReason(row, now), "");
  row.five_hour = { used: 100, reset, at };
  assert.match(ui.blockedReason(row, now), /5-hour limit reached/);
  row.cooldowns.push({ scope: "credential", retry_at: reset });
  assert.match(ui.blockedReason(row, now), /Cooling until/);
  const timer = row.cooldowns[1];
  timer.reason = "credential_quota";
  timer.retry_at = new Date(Date.parse(reset) + 25_000).toISOString();
  assert.match(ui.blockedReason(row, now), /^5-hour limit reached · retry .*:25$/);
  timer.retry_at = new Date(Date.parse(reset) + 3_600_000).toISOString();
  assert.match(ui.blockedReason(row, now), /^Cooling until/);
});
