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

test("full quota checks and confirmed absences take precedence over older or tied headers", () => {
  const sample = { at: observed, reset, used: 15 };
  const five_hour = { ...sample, reset: new Date(now + 3_600_000).toISOString() };
  const absent = { provider: "claude", sample: null, weekly_absent_at: observed };
  for (const source of ["manual", "automatic"]) {
    const full = { provider: "claude", sample, sample_source: source, five_hour, five_hour_source: source };
    for (const at of ["2026-12-11T08:59:59Z", observed]) {
      const quota = weeklyReading("1", at);
      quota.signals["Anthropic-Ratelimit-Unified-5h-Reset"] = String(Date.parse(five_hour.reset) / 1000);
      quota.signals["Anthropic-Ratelimit-Unified-5h-Utilization"] = "1";
      const latest = ui.mergeQuotaWindows(full, { quota }, now);
      assert.equal(latest.weekly, sample);
      assert.equal(latest.weekly_source, source);
      assert.equal(latest.five_hour, five_hour);
      assert.equal(latest.five_hour_source, source);
      assert.equal(ui.mergeQuotaWindows(absent, { quota }, now).weekly, null);
    }
    const next = new Date(now + 1000).toISOString();
    const newer = { quota: weeklyReading("0.5", next) };
    assert.equal(ui.mergeQuotaWindows(absent, newer, now + 1000).weekly.used, 50);
    assert.equal(ui.mergeQuotaWindows(full, newer, now + 1000).weekly_source, "passive");
  }
});

test("window and pool estimates survive identical host readings but expire with the original sample", () => {
  const sample = { at: observed, reset, used: 40 };
  const estimate = { at: observed, reset, rate: 1.5, unused: 31.5 };
  const a = { provider: "claude", sample, forecast: { weekly: estimate } };
  const pool = { accounts: 1, estimated: 1, complete: true };
  const merged = (quota, when = now) => ({ ...a, ...ui.mergeQuotaWindows(a, { quota }, when) });
  assert.equal(merged().weekly_estimate, estimate);
  assert.equal(ui.poolForecast(pool, [merged()], now), "No quota gap projected");
  const later = new Date(now + 1000).toISOString();
  const same = weeklyReading("0.4", later);
  assert.equal(merged(same, now + 1000).weekly_estimate, estimate);
  for (const diff of [-2, -1, 1, 2]) {
    const adjusted = weeklyReading("0.4", later);
    adjusted.signals["Anthropic-Ratelimit-Unified-7d-Reset"] = String(Number(resetSeconds) + diff);
    assert.equal(merged(adjusted, now + 1000).weekly_estimate, Math.abs(diff) === 1 ? estimate : undefined);
  }
  for (const row of [
    merged(undefined, now + 300_000),
    merged(same, now + 300_000),
    merged(weeklyReading("0.8")),
    merged(weeklyReading("0.5", later), now + 1000),
    merged({ ...same, signals: { ...same.signals, "Anthropic-Ratelimit-Unified-7d-Status": "rejected" } }, now + 1000),
  ]) {
    assert.equal(row.weekly_estimate, undefined);
    assert.equal(ui.poolForecast(pool, [row], now), "Awaiting an updated forecast");
  }
  estimate.reset = new Date(Date.parse(reset) - 60_000).toISOString();
  assert.equal(merged().weekly_estimate, undefined);
});

test("a host window replacing an explicit absence invalidates the pool and new-session rank", () => {
  const pool = { accounts: 1, estimated: 1, complete: true };
  const next = new Date(now + 1000).toISOString();
  const sessionReset = new Date(now + 3_600_000).toISOString();
  for (const absent of ["weekly", "five_hour"]) {
    const present = absent === "weekly" ? "five_hour" : "weekly";
    const sample = { at: observed, used: 40, reset: present === "weekly" ? reset : sessionReset };
    const account = {
      provider: "claude",
      [present === "weekly" ? "sample" : "five_hour"]: sample,
      [absent + "_absent_at"]: observed,
      forecast: { rank: 1, class: "sufficient", [present]: { at: observed, reset: sample.reset, rate: 1 } },
    };
    const signals = absent === "weekly" ? weeklyReading("0.5").signals : {
      "Anthropic-Ratelimit-Unified-5h-Utilization": "0.5",
      "Anthropic-Ratelimit-Unified-5h-Reset": String(Date.parse(sessionReset) / 1000),
    };
    const merge = (observed_at) => ({
      ...account, ...ui.mergeQuotaWindows(account, { quota: { observed_at, signals } }, now + 1000),
    });
    const tied = merge(observed);
    assert.equal(ui.preferredAccount([tied], now + 1000), tied);
    assert.equal(ui.poolForecast(pool, [tied], now + 1000), "No quota gap projected");
    const newer = merge(next);
    assert.equal(newer[absent].used, 50);
    assert.equal(newer[present + "_estimate"], account.forecast[present]);
    assert.equal(ui.preferredAccount([newer], now + 1000), undefined);
    assert.equal(ui.poolForecast(pool, [newer], now + 1000), "Awaiting an updated forecast");
  }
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
