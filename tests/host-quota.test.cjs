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

test("a bad or expired host window cannot reopen a live 5h hold, while a new measurement can", () => {
  const reset = new Date(now + 3_600_000).toISOString();
  const hold = { reset, at: new Date(now - 40 * 60_000).toISOString(), used: 100 };
  const account = { provider: "claude", five_hour: hold, five_hour_missing_at: observed };
  const quota = (age, resetAt, used = "0.12", status = "allowed") => ({
    observed_at: new Date(now - age).toISOString(),
    signals: {
      "Anthropic-Ratelimit-Unified-5h-Utilization": used,
      "Anthropic-Ratelimit-Unified-5h-Reset": String(resetAt / 1000),
      "Anthropic-Ratelimit-Unified-5h-Status": status,
    },
  });
  const read = observation => ui.mergeQuotaWindows(account, { quota: observation }, now);
  assert.equal(read(quota(60_000, now)).five_hour, hold);
  assert.equal(read(quota(300_000, Date.parse(reset))).five_hour, hold);
  assert.equal(read(quota(1_000, Date.parse(reset), "bad")).five_hour, hold);
  const valid = read(quota(299_999, Date.parse(reset)));
  assert.equal(valid.five_hour.used, 12);
  assert.equal(valid.five_hour_fresh, true);
  assert.equal(valid.quota_changed, true);
  const rejected = read(quota(1_000, Date.parse(reset), "bad", "rejected"));
  assert.equal(rejected.five_hour.rejected, true);
  assert.equal(rejected.five_hour.used, null);
  const held = quota(40 * 60_000, Date.parse(reset), "1", "rejected");
  for (const later of [quota(60_000, now), quota(300_000, Date.parse(reset))]) {
    for (const [general, model] of [[held, later], [later, held]]) {
      const file = { quota: general, model_quotas: { opus: model } };
      const merged = ui.mergeQuotaWindows({ provider: "claude" }, file, now);
      assert.equal(merged.five_hour.rejected, true);
      assert.equal(merged.five_hour.at, held.observed_at);
    }
  }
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

const weeklyPlan = {
  start: observed, end: new Date(now + 7 * 86400000).toISOString(),
  windows: { primary: { reset, remaining: 60, limit: 100, next_limit: 100, priority: 1, weight: 1 } },
  remaining: 60, observed_hours: 50, points: [{ at: observed, remaining: 60 }], gaps: [], resets: [{ at: reset }],
};

test("window and pool estimates survive identical host readings but expire with the original sample and plan", () => {
  const sample = { at: observed, reset, used: 40 };
  const estimate = { at: observed, reset, rate: 1.5, unused: 31.5 };
  const a = { provider: "claude", priority: 1, sample, forecast: { weekly: estimate, pool_key: "primary" } };
  const pool = { accounts: 1, estimated: 1, complete: true };
  const merged = (quota, when = now) => ({ ...a, ...ui.mergeQuotaWindows(a, { quota }, when) });
  assert.equal(merged().weekly_estimate, estimate);
  const projected = (row, when) => ui.poolForecast(pool, [row], when, {}, weeklyPlan);
  assert.match(projected(merged(), now), /enough for 7 days/);
  const later = new Date(now + 1000).toISOString();
  const same = weeklyReading("0.4", later);
  assert.equal(merged(same, now + 1000).weekly_estimate, estimate);
  assert.match(projected(merged(same, now + 1000), now + 1000), /enough for 7 days/);
  for (const diff of [-2, -1, 1, 2]) {
    const adjusted = weeklyReading("0.4", later);
    adjusted.signals["Anthropic-Ratelimit-Unified-7d-Reset"] = String(Number(resetSeconds) + diff);
    const row = merged(adjusted, now + 1000);
    assert.equal(row.weekly_estimate, Math.abs(diff) === 1 ? estimate : undefined);
    assert.equal(projected(row, now + 1000).includes("enough for 7 days"), Math.abs(diff) === 1);
  }
  for (const [quota, when] of [
    [undefined, now + 300_000],
    [same, now + 300_000],
    [weeklyReading("0.8"), now],
    [weeklyReading("0.5", later), now + 1000],
    [{ ...same, signals: { ...same.signals, "Anthropic-Ratelimit-Unified-7d-Status": "rejected" } }, now + 1000],
  ]) {
    const row = merged(quota, when);
    assert.equal(row.weekly_estimate, undefined);
    assert.doesNotMatch(projected(row, when), /enough for 7 days|estimated to run out/);
  }
  estimate.reset = new Date(Date.parse(reset) - 60_000).toISOString();
  assert.equal(merged().weekly_estimate, undefined);
});

test("a new host window invalidates new-session rank while only a weekly change affects pool projections", () => {
  const pool = { accounts: 1, estimated: 1, complete: true };
  const next = new Date(now + 1000).toISOString();
  const sessionReset = new Date(now + 3_600_000).toISOString();
  for (const absent of ["weekly", "five_hour"]) {
    const present = absent === "weekly" ? "five_hour" : "weekly";
    const sample = { at: observed, used: 40, reset: present === "weekly" ? reset : sessionReset };
    const account = {
      provider: "claude", priority: 1,
      [present === "weekly" ? "sample" : "five_hour"]: sample,
      [absent + "_absent_at"]: observed,
      forecast: { pool_key: "primary", rank: 1, class: "sufficient", [present]: { at: observed, reset: sample.reset, rate: 1 } },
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
    const projected = (row) => ui.poolForecast(pool, [row], now + 1000, {}, weeklyPlan);
    assert.equal(projected(tied).includes("enough for 7 days"), present === "weekly");
    const newer = merge(next);
    assert.equal(newer[absent].used, 50);
    assert.equal(newer[present + "_estimate"], account.forecast[present]);
    assert.equal(ui.preferredAccount([newer], now + 1000), undefined);
    assert.equal(projected(newer).includes("enough for 7 days"), present === "weekly");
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
