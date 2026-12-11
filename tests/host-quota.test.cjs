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

const observed = "2026-12-11T09:00:00Z";
const now = Date.parse(observed);
const reset = "2026-12-12T04:00:00Z";
const resetSeconds = String(Date.parse(reset) / 1000);
const weeklyReading = (utilization, at = observed) => ({
  observed_at: at,
  signals: {
    "Anthropic-Ratelimit-Unified-7d-Utilization": utilization,
    "Anthropic-Ratelimit-Unified-7d-Reset": resetSeconds,
  },
});

test("the dashboard recovers an exhausted weekly window from host traffic after a reload", () => {
  const file = {
    model_quotas: {
      opus: weeklyReading("1"),
      sonnet: {
        observed_at: observed,
        signals: {
          "Anthropic-Ratelimit-Unified-5h-Utilization": "0",
          "Anthropic-Ratelimit-Unified-5h-Reset": String(now / 1000 + 300),
          "Anthropic-Ratelimit-Unified-7d-Status": "rejected",
          "Anthropic-Ratelimit-Unified-7d-Reset": resetSeconds,
        },
      },
    },
  };
  const row = { provider: "claude", sample: null, fresh: false, gate: "unknown" };
  const merged = { ...row, ...ui.mergeQuotaWindows(row, file, now + 600_000) };
  assert.equal(merged.weekly.used, 100);
  assert.equal(merged.weekly.rejected, true);
  assert.equal(merged.weekly_source, "passive");
  assert.equal(merged.weekly_fresh, false);
  assert.equal(merged.five_hour.used, 0);
  assert.equal(merged.sample, null);
  assert.equal(merged.fresh, false);
  assert.equal(merged.gate, "unknown");
  const rejection = ui.mergeQuotaWindows(row, { quota: file.model_quotas.sonnet }, now);
  assert.equal(rejection.weekly.rejected, true);
  assert.equal(rejection.weekly.used, null);
});

test("a manual weekly balance or its absence takes precedence over older or tied headers", () => {
  const sample = { at: observed, reset, used: 15 };
  const manual = { provider: "claude", sample, sample_source: "manual" };
  const absent = { provider: "claude", sample: null, weekly_absent_at: observed };
  for (const at of ["2026-12-11T08:59:59Z", observed]) {
    const file = { quota: weeklyReading("1", at) };
    const latest = ui.mergeQuotaWindows(manual, file, now);
    assert.equal(latest.weekly, sample);
    assert.equal(latest.weekly_source, "manual");
    assert.equal(ui.mergeQuotaWindows(absent, file, now).weekly, null);
  }
  const next = new Date(now + 1000).toISOString();
  const newer = { quota: weeklyReading("0.5", next) };
  assert.equal(ui.mergeQuotaWindows(absent, newer, now + 1000).weekly.used, 50);
  assert.equal(ui.mergeQuotaWindows(manual, newer, now + 1000).weekly_source, "passive");
});

test("Codex recovers the weekly window by duration independently of the five-hour slot", () => {
  for (const [weekly, session] of [["primary", "secondary"], ["secondary", "primary"]]) {
    const signals = {
      [`x-codex-${weekly}-used-percent`]: "102",
      [`x-codex-${weekly}-window-minutes`]: "10080",
      [`x-codex-${weekly}-reset-after-seconds`]: String((Date.parse(reset) - now) / 1000),
      [`x-codex-${session}-used-percent`]: "0",
      [`x-codex-${session}-window-minutes`]: "300",
      [`x-codex-${session}-reset-at`]: String(now / 1000 + 300),
    };
    const file = { quota: { observed_at: observed, signals } };
    const account = { provider: "codex" };
    const merged = ui.mergeQuotaWindows(account, file, now);
    assert.equal(merged.weekly.used, 100);
    assert.equal(Date.parse(merged.weekly.reset), Date.parse(reset));
    assert.equal(merged.weekly_fresh, true);
    assert.equal(merged.five_hour.used, 0);
    delete signals[`x-codex-${weekly}-used-percent`];
    assert.equal(ui.mergeQuotaWindows(account, file, now).weekly, undefined);
  }
});
