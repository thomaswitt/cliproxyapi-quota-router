const assert = require("node:assert/strict");
const { readFileSync } = require("node:fs");
const path = require("node:path");
const { test } = require("node:test");
const vm = require("node:vm");

function element() {
  return {
    children: [], style: {}, dataset: {},
    querySelectorAll() { return []; },
    contains() { return false; },
    append(...nodes) { this.children.push(...nodes); },
    replaceChildren(...nodes) { this.children.splice(0, this.children.length, ...nodes); },
    setAttribute(name, value) { this[name] = String(value); },
    get childElementCount() { return this.children.length; },
  };
}
const dashboard = readFileSync(path.join(__dirname, "../web/dashboard.js"), "utf8");
function createDashboard(fetch) {
  const elements = {};
  const ui = vm.createContext({
    document: { getElementById: (id) => elements[id] ??= element(), createElement: element,
      createElementNS: element, createDocumentFragment: element },
    localStorage: { getItem: () => null },
    setInterval() {},
    Headers, fetch,
  });
  vm.runInContext(dashboard, ui);
  return { elements, ui };
}
const { elements, ui } = createDashboard();

test("dates use local ISO calendar days and optional seconds across midnight", () => {
  for (const [hour, expected] of [[0, "00"], [23, "23"]]) {
    const local = new Date(2027, 0, 3, hour, 4, 5);
    assert.equal(ui.date(local.toISOString()), `2027-01-03 ${expected}:04`);
    assert.equal(ui.date(+local, true), `2027-01-03 ${expected}:04:05`);
    assert.equal(ui.localDay(local), "2027-01-03");
  }
  assert.equal(ui.date("invalid"), "—");
});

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

test("a lower traffic header cannot hide the pool forecast after a weekly reserve was reached", () => {
  const sample = { at: new Date(now - 60_000).toISOString(), used: 81, reset };
  const reserved = connection("reserved", 5, { plan: { weight: 1 }, policy: { limit: 80 }, gate: "limit",
    sample, sample_source: "automatic", forecast: { pool_key: "reserved" } });
  const active = connection("active", 1, { plan: { weight: 1 }, sample: { used: 60, at, reset },
    five_hour: { used: 29, at: sample.at, reset }, forecast: { pool_key: "member" } });
  const usage = (used, delta = 0, rejected = false) => claude({
    "anthropic-ratelimit-unified-7d-utilization": String(used),
    "anthropic-ratelimit-unified-7d-reset": String(+seconds + delta),
    "anthropic-ratelimit-unified-7d-status": rejected ? "rejected" : "allowed",
  });
  const merge = reading => ui.mergeQuotaWindows(reserved, { model_quotas: { opus: reading } }, now);
  const merged = merge(usage(0.8, 1));
  assert.equal(merged.weekly, sample);
  assert.equal(merged.weekly_source, "automatic");
  assert.equal(merged.quota_changed, false);
  const visible = ui.mergeQuotaWindows(active, { quota: claude({
    "anthropic-ratelimit-unified-5h-utilization": "0.29",
    "anthropic-ratelimit-unified-5h-reset": seconds,
  }) }, now);
  assert.equal(visible.five_hour.used, 29);
  assert.equal(visible.quota_changed, false);
  const plan = projection();
  plan.windows.member.remaining = 40;
  plan.windows.reserved = { reset, remaining: 0, limit: 80, next_limit: 80, priority: 5, weight: 1 };
  const gap = { start: plan.points[1].at, end: reset };
  const pool = { accounts: 2, complete: true,
    short_term: { at, gaps: [gap], blocks: { member: { ...gap, confirmed: false } } } };
  const display = {};
  const forecast = r => ui.poolForecast(pool, [{ ...reserved, ...r }, { ...active, ...visible }], now, display, plan);
  assert.match(forecast(merged), /^~20%/);
  assert.match(display.warning, /5-hour limits may block requests/);
  assert.equal(display.capacity.short_term, pool.short_term);
  assert.equal(merge(usage(0.83)).weekly.used, 83);
  assert.equal(merge(usage(0.79, 0, true)).weekly.rejected, true);
  assert.match(forecast(merge(usage(0.79, 60))), /reserved.*reset/);
  assert.equal(display.capacity, undefined);
  reserved.gate = "";
  assert.equal(merge(usage(0.79)).weekly.used, 79);
  assert.match(forecast(merge(usage(0.79))), /reserved.*usage/);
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
  assert.match(ui.availability(row, now).blocked, /Retry after/);
  const timer = row.cooldowns[1];
  timer.reason = "credential_quota";
  timer.retry_at = new Date(Date.parse(reset) + 25_000).toISOString();
  assert.match(ui.availability(row, now).blocked, /^5-hour limit reached · retry .*:25$/);
  timer.retry_at = new Date(Date.parse(reset) + 3_600_000).toISOString();
  assert.match(ui.availability(row, now).blocked, /^Retry after/);
});

function connection(id, priority, fields = {}) {
  return { ...account, id, priority, active: {}, policy: {}, ...fields };
}

test("the connection dialog links to OAuth Login when the host requires sign-in", () => {
  const signIn = fields => {
    const row = connection("work", 1, { email: "work@example.test", ...fields });
    const header = ui.cardHeader(ui.routeOrder([row], now)[0], null, now);
    return header.children.flatMap(node => node.children).find(node => node.href);
  };
  for (const provider of ["claude", "codex"]) {
    const link = signIn({ provider, requiresSignIn: true, error: "Quota service returned HTTP 429" });
    assert.equal(link.href, "/management.html#/oauth");
    assert.equal(link.target, "_top");
    assert.equal(link["aria-label"], "Sign in via OAuth for work@example.test");
  }
  assert.equal(signIn({ error: "Quota service returned HTTP 429" }), undefined);
  assert.equal(signIn({ requiresSignIn: true, disabled: true }), undefined);
});

test("Claude access notices offer OAuth Login alongside Claude, unlike reviews and feedback", () => {
  const { ui, elements } = createDashboard();
  const notices = [
    connection("paused", 1, { auto_refresh_paused: true, auth_paused_at: at }),
    connection("denied", 1, { last_check_error_class: "authentication", last_check_error: at }),
    connection("hold", 1, { accountRestricted: true, disabled: true, requiresSignIn: true }),
    connection("refusal", 1, { last_refusal_at: at }),
  ];
  ui.drawClaudeNotices(notices, now);
  const [paused, denied, hold, refusal] = elements.claudeNotices.children;
  for (const row of [paused, denied]) {
    assert.equal(row.children[1].href, "https://claude.ai/");
    assert.equal(row.children[2].href, "/management.html#/oauth");
    assert.equal(row.children[2].target, "_top");
  }
  assert.equal(hold.children.length, 2);
  assert.equal(refusal.children.length, 2);
});

test("only disabled Claude credentials with an explicit host hold show the review link", async () => {
  const accounts = ["hold", "restart", "manual", "active", "unknown", "codex"].map(id =>
    connection(id, 1, { provider: id === "codex" ? "codex" : "claude", sample: { used: 100, reset, at } }));
  const files = [
    { id: "hold", disabled: true, refresh_error: { code: "account_on_hold", message: "private details" } },
    { id: "restart", status: "disabled", status_message: "account_on_hold" },
    { id: "manual", disabled: true, status_message: "not account_on_hold" },
    { id: "active", disabled: false, refresh_error: { code: "account_on_hold" } },
    { id: "codex", disabled: true, status_message: "account_on_hold" },
  ];
  const { ui, elements } = createDashboard(async path =>
    Response.json(path.endsWith("/status") ? { accounts } : { files }));
  const { accounts: merged } = await ui.readDashboard();
  assert.deepEqual(Array.from(merged.filter(a => a.accountRestricted), a => a.id), ["hold", "restart"]);
  assert.doesNotMatch(JSON.stringify(merged), /private details/);
  const held = merged[0];
  const route = ui.routeOrder([held], now)[0];
  assert.equal(route.availableAt, Infinity);
  assert.equal(ui.connectionCells(route, now)[1].textContent, "Restricted");
  assert.equal(ui.connectionCells(route, now)[4].textContent, "—");
  assert.equal(ui.claudeNotice(merged[2], now), undefined);
  ui.drawClaudeNotices(merged, now);
  const list = elements.claudeNotices;
  assert.equal(list.children.length, 2);
  const link = list.children[0].children[1];
  assert.equal(link.href, "https://claude.ai/restricted");
  assert.equal(link.rel, "noopener noreferrer");
  ui.drawClaudeNotices(merged, now);
  assert.equal(list.children[0].children[1], link);
  ui.drawClaudeNotices([merged.at(-1)], now);
  assert.equal(list.children.length, 0);
});

test("a reasoning refusal and a failed quota check are separate from an account hold", () => {
  const refused = connection("one", 0, { last_refusal_at: at, gate: "limit", policy: { limit: 100 } });
  const denied = { ...refused, last_check_error_class: "authentication", last_check_error: at };
  const recovered = { ...denied, last_check_success: reset };
  const day = 24 * 3600000;
  assert.equal(ui.claudeNotice(refused, now).title, "Claude declined a request");
  assert.equal(ui.claudeNotice(refused, now - 1), undefined);
  assert.equal(ui.claudeNotice(refused, now + day), undefined);
  assert.equal(ui.claudeNotice({ ...denied, provider: "codex" }, now), undefined);
  assert.equal(ui.claudeNotice({ ...denied, last_check_error_class: "rate_limited", last_refusal_at: null }, now), undefined);
  assert.equal(ui.claudeNotice(denied, now).title, "Check Claude access");
  assert.match(ui.claudeNotice(denied, now).detail, /Last flagged request/);
  assert.equal(ui.claudeNotice(denied, now + day).href, "https://claude.ai/");
  assert.doesNotMatch(ui.claudeNotice(denied, now + day).detail, /flagged/);
  assert.equal(ui.claudeNotice(recovered, Date.parse(reset)).title, "Claude declined a request");
  assert.equal(ui.claudeNotice(recovered, now + day), undefined);
  assert.equal(ui.claudeNotice({ ...denied, accountRestricted: true, disabled: true }, now).title, "Claude account restricted");
});

test("a paused Claude account keeps the denial time after an unrelated manual check failure", () => {
  const { ui } = createDashboard();
  const paused = connection("one", 0, { auto_refresh_paused: true, auth_paused_at: at, last_refusal_at: at,
    last_check_error_class: "unreachable", last_check_error: reset });
  const when = Date.parse(reset);
  const notice = ui.claudeNotice(paused, when);
  assert.equal(notice.title, "Automatic quota checks paused");
  assert.ok(notice.detail.startsWith("Quota check denied at " + ui.shortTime(now, when)));
  assert.match(notice.detail, /Last flagged request.*Sign in again or open this account and refresh its quota/);
  assert.equal(notice.href, "https://claude.ai/");
  assert.equal(ui.claudeNotice({ ...paused, accountRestricted: true, disabled: true }, when).title, "Claude account restricted");
  assert.equal(ui.claudeNotice({ ...paused, provider: "codex" }, when), undefined);
  vm.runInContext("snapshot.settings = { auto_refresh: false }", ui);
  assert.equal(ui.claudeNotice(paused, when).title, "Automatic quota checks are off");
});

function timeline(weekly, fields = {}, when = now, projection) {
  const { ui } = createDashboard();
  const row = connection("test", 1, { weekly, forecast: { pool_key: "member" }, ...fields });
  const plan = projection && { windows: { member: projection } };
  const [name, lane] = ui.accountCoverage(row, plan, ui.coverageScale(when, when + 7 * 86400000)).children;
  const segments = lane.children.filter(s => !["dayTick", "resetTick"].includes(s.className));
  return { balance: name.children[0], segments, marker: lane.children.find(s => s.className === "resetTick"),
    projection: segments.find((s) => s.className === "projected") };
}

test("known exhaustion marks the reset without assuming a usable week without a projection", () => {
  for (const w of [{ used: 100 }, { used: null, rejected: true }, { used: 96, rejected: true }]) {
    const row = timeline({ at, reset, ...w }, { weekly_estimate: { unused: 4 } }, now + 600_000);
    assert.equal(row.balance.textContent, "0%");
    assert.equal(row.segments.length, 2);
    assert.equal(row.segments[0].className, "depleted");
    assert.equal(row.segments[0].style.left, "0%");
    assert.equal(row.segments[1].className, "unestimated");
    assert.equal(row.segments[1].style.left, row.marker.style.left);
  }
  assert.equal(timeline(null, { weekly_blocked_until: reset }).marker.title, "Weekly reset " + ui.date(reset));
  assert.equal(timeline({ at, reset, used: 100 }, {}, Date.parse(reset)).marker, undefined);
  assert.equal(timeline({ at, reset: "invalid", used: 20 }).marker, undefined);
});

test("the next usable segment begins at reset and ends at the simulated second cutoff", () => {
  const weekly = { at, reset, used: 100 };
  const cutoff = new Date(now + 12 * 3600000).toISOString();
  const window = { reset, remaining: 0, limit_at: at, next_limit: 80, next_limit_at: cutoff };
  const row = timeline(weekly, {}, now, window);
  assert.equal(row.projection.style.left, row.marker.style.left);
  assert.ok(row.projection.title.includes(ui.date(reset)) && row.projection.title.endsWith(ui.date(cutoff)));
  assert.ok(Math.abs(parseFloat(row.projection.style.width) - 100 * 9 / 168) < 1e-8);
  assert.equal(row.segments.at(-1).className, "depleted");
  assert.equal(timeline(weekly, {}, now, { ...window, next_limit: 0, next_limit_at: undefined }).projection, undefined);
  const survives = timeline(weekly, {}, now, { ...window, next_limit_at: undefined }).projection;
  assert.equal(parseFloat(survives.style.width) + parseFloat(survives.style.left), 100);
});

test("a weekly projection starts now and stops at the estimate or reset, respecting reserves", () => {
  const weekly = { at, reset, used: 80 };
  const fields = { policy: { limit: 80 }, weekly_estimate: { unused: 0 } };
  const reserved = timeline(weekly, fields);
  assert.equal(reserved.balance.textContent, "Reserve");
  assert.equal(reserved.segments[0].className, "depleted");
  const granted = timeline(weekly, { ...fields, override: true }, now, { reset, remaining: 20 });
  assert.equal(granted.balance.textContent, "20%");
  assert.equal(granted.projection.style.left, "0%");
  const early = timeline({ ...weekly, used: 77 }, { ...fields, five_hour: { used: 100, reset, at } },
    now, { reset, remaining: 3, limit_at: "2026-12-10T13:00:00Z" });
  assert.equal(early.balance.textContent, "3%");
  assert.ok(Math.abs(parseFloat(early.projection.style.width) * 3 - parseFloat(granted.projection.style.width)) < 1e-8);
  const red = early.segments.find((s) => s.className === "depleted");
  assert.ok(Math.abs(parseFloat(red.style.width) - parseFloat(early.projection.style.width) * 2) < 1e-8);
});

test("unmatched or stale estimates never imply green coverage until reset", () => {
  const weekly = { at, reset, used: 12 };
  for (const row of [timeline(weekly, { forecast: { weekly: { unused: 50 } } }),
    timeline(weekly, { weekly_estimate: { unused: 50 } }),
    timeline(weekly, { weekly_estimate: { unused: 50 } }, now + 300_000)]) {
    assert.equal(row.projection, undefined);
    assert.ok(row.segments.some((s) => s.className === "unestimated"));
  }
});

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

test("the Up next badge can sit beside Preferred without repeating the routing line", () => {
  for (const provider of ["Claude", "Codex"]) {
    const [next] = ui.routeOrder([connection("team", 1, { provider: provider.toLowerCase() })], now);
    const preferred = ui.routeBadge("Preferred", "preferred", "Preview");
    const header = ui.cardHeader(next, preferred, now);
    const [preview, badge] = header.children[0].children[1].children;
    assert.equal(preview, preferred);
    assert.equal(badge.textContent, "Up next");
    assert.equal(badge["data-hint"], "Up next for " + provider);
    assert.equal(badge["aria-label"], badge["data-hint"]);
    assert.equal(badge.tabIndex, 0);
    assert.equal(header.children.some((node) => node.className === "routing"), false);
  }
});

test("Active requests shorten Claude labels and keeps full model names on hover", () => {
  const active = { "claude-opus-5-5": 2 };
  const row = connection("team", 1, { active });
  const status = () => ui.cardHeader(ui.routeOrder([row], now)[0], null, now).children.at(-1);
  assert.equal(status().children[1].textContent, "opus-5-5");
  active["claude-sonnet-5-5"] = 1;
  const [state, models] = status().children;
  assert.equal(state.textContent, "3 active requests");
  assert.equal(models.textContent, "2 × opus-5-5, 1 × sonnet-5-5");
  assert.equal(models.title, "2 × claude-opus-5-5, 1 × claude-sonnet-5-5");
  row.provider = "codex";
  row.active = { "gpt-5.5": 1 };
  assert.equal(status().children[1].textContent, "gpt-5.5");
});

test("model cooldowns affect availability without adding model messages to the card", () => {
  const team = connection("team", 10, {
    sample: { used: 100, reset, at },
    cooldowns: models.map((model_key) => ({ scope: "model", model_key, retry_at: reset })),
  });
  const [blocked] = ui.routeOrder([team], now);
  const status = ui.cardHeader(blocked, null, now).children.at(-1);
  assert.equal(status.children.length, 1);
  assert.match(status.children[0].textContent, /^Weekly quota exhausted · resets /);
  assert.equal(status.children[0].className, "weeklyExhausted");
  team.sample.used = 50;
  const [cooling] = ui.routeOrder([team], now);
  assert.match(cooling.blocked, /^All models temporarily unavailable/);
  assert.equal(ui.cardHeader(cooling, null, now).children.at(-1).children.length, 1);
});

test("Team daily rejection overrides the projected 5h gap while keeping both balances", () => {
  const now = +new Date(2026, 11, 19, 22, 36, 20);
  const iso = (hour, min, sec = 0) => new Date(2026, 11, 19, hour, min, sec).toISOString();
  const models = ["claude-opus-5-5", "claude-sonnet-5-5"];
  const cooldowns = (hour, min) => models.map((model_key, i) => ({
    scope: "model", model_key, reason: "quota", retry_at: iso(hour, min, i ? 28 : 5),
  }));
  const at = iso(22, 36);
  const team = connection("team", 10, { models: [...models, "claude-sonnet-5"], active: { [models[0]]: 1 },
    plan: { weight: 5 }, sample: { used: 39, at, reset: iso(30, 0) }, five_hour: { used: 49, at, reset: iso(27, 10) },
    cooldowns: cooldowns(24, 9), model_quotas: Object.fromEntries(models.map(m => [m, claude({
      "Anthropic-Ratelimit-Unified-Status": "rejected",
      "Anthropic-Ratelimit-Unified-Overage-Disabled-Reason": "team_daily_limit_reached",
      "Anthropic-Ratelimit-Unified-Reset": String(Date.parse(iso(24, 9)) / 1000),
    }, at)])) });
  const max = connection("max", 0, { models, plan: { weight: 20 }, cooldowns: cooldowns(22, 50),
    sample: { used: 72, at, reset: iso(40, 0) }, five_hour: { used: 100, at, reset: iso(22, 50) } });
  const accounts = [team, max];
  const display = {};
  ui.poolForecast({ accounts: 2, complete: true, short_term: { at, gaps: [{ start: iso(25, 49), end: iso(27, 10) }] } },
    accounts, now, display);
  const card = ui.shortForecastCard("claude", display, accounts, now);
  assert.equal(card.children[1].children[0].textContent, "Earliest retry 22:50");
  assert.match(card.children.at(-1).textContent, /Opus 5.5, Sonnet 5.5 · team daily limit, retry 00:09 tomorrow/);
  assert.equal(display.outlook.gaps[0].end, iso(22, 50, 5));
  const cells = ui.connectionCells(ui.routeOrder([team], now)[0], now);
  assert.equal(cells[1].textContent, "1 active · Daily limit");
  assert.equal(cells[4].textContent, "Retry 00:09 tomorrow");
  assert.equal(ui.timelineReset(team, undefined, now).at, Date.parse(iso(24, 9, 5)));
  assert.equal(ui.modelLimits(max, now).length, 0);
  assert.equal(ui.modelInterruption(accounts, Date.parse(iso(22, 51))).restricted, true);
  assert.equal(ui.modelInterruption(accounts, Date.parse(iso(24, 10))), undefined);
  assert.equal(team.five_hour.used, 49);
  assert.equal(team.sample.used, 39);
});

test("model holds only block the affected model and need matching evidence for a daily limit", () => {
  const held = connection("team", 10, { active: { other: 1 },
    cooldowns: models.map(model_key => ({ scope: "model", model_key, reason: "quota", retry_at: reset })),
    model_quotas: { sonnet: claude({
      "anthropic-ratelimit-unified-status": "rejected",
      "anthropic-ratelimit-unified-overage-disabled-reason": "team_daily_limit_reached",
      "anthropic-ratelimit-unified-reset": seconds,
    }) } });
  const backup = connection("backup", 1, { models: ["sonnet"] });
  const outlook = ui.modelInterruption([held, backup], now);
  assert.equal(outlook.modelNames, "opus");
  assert.equal(outlook.daily, undefined);
  assert.match(ui.connectionCells(ui.routeOrder([held], now)[0], now)[1].textContent, /1 active/);
  backup.models = models;
  assert.equal(ui.modelInterruption([held, backup], now).gaps.length, 0);
  backup.gate = "limit";
  assert.equal(ui.modelInterruption([held, backup], now).modelNames, "opus, sonnet");
  held.cooldowns[1].retry_at = new Date(Date.parse(reset) + 3600000).toISOString();
  assert.equal(ui.modelLimits(held, now).some(l => l.daily), false);
  held.cooldowns = [];
  assert.equal(ui.modelInterruption([held], now), undefined);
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

test("available by priority, then blocked by recovery time and priority even with requests active", () => {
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
  const order = (when) => Array.from(ui.routeOrder(accounts, when), r => r.account.id);
  assert.deepEqual(order(now),
    ["codex", "claude", "early-high", "early-low", "serving", "late", "disabled"]);
  assert.deepEqual(order(Date.parse(reset)),
    ["early-high", "codex", "claude", "early-low", "serving", "late", "disabled"]);
});

test("switching activity updates live counts without changing underlying routing priorities", () => {
  const accounts = [connection("b", 5), connection("a", 5), connection("c", 1)];
  for (const active of ["c", "a", "b", null, "c"]) {
    for (const a of accounts) a.active = a.id === active ? { opus: 2, sonnet: 1 } : {};
    const routes = ui.routeOrder(accounts, now);
    assert.deepEqual(Array.from(routes, r => r.account.id), ["a", "b", "c"]);
    for (const r of routes) assert.equal(r.count, r.account.id === active ? 3 : 0);
  }
});

test("display promotes active accounts first and holds each place until one minute after completion", () => {
  const { ui } = createDashboard();
  const first = connection("first", 1, { active: { opus: 1 } });
  const second = connection("second", 3, { last_active_at: new Date(now - 20_000).toISOString() });
  const third = connection("third", 5, { provider: "codex" });
  const accounts = [third, second, first, connection("preferred", 10)];
  const display = (elapsed, tab) => ui.displayRoutes(accounts, now + elapsed, {}, tab);
  const order = (elapsed, tab) => Array.from(display(elapsed, tab), r => r.account.id);
  assert.deepEqual(order(0), ["first", "second", "preferred", "third"]);
  first.active = {};
  first.last_active_at = at;
  second.active = { opus: 1 };
  third.active = { codex: 1 };
  assert.deepEqual(order(2_000, "codex"), ["third"]);
  assert.deepEqual(order(4_000, "claude"), ["first", "second", "preferred"]);
  assert.deepEqual(order(6_000), ["first", "second", "third", "preferred"]);
  assert.deepEqual(Array.from(display(6_000), r => r.light), ["fallback", "serving", "serving", "next"]);
  second.active = {};
  second.last_active_at = new Date(now + 8_000).toISOString();
  assert.deepEqual(order(59_999), ["first", "second", "third", "preferred"]);
  assert.deepEqual(order(60_000), ["second", "third", "preferred", "first"]);
  assert.deepEqual(order(68_000), ["third", "preferred", "second", "first"]);
});

test("a blocked or disabled account loses its held place when the last active request ends", () => {
  const { ui } = createDashboard();
  const a = connection("a", 1, { active: { opus: 1 } });
  const b = connection("b", 2, { last_active_at: at });
  const accounts = [connection("available", 9), a, b];
  const order = (elapsed) => Array.from(ui.displayRoutes(accounts, now + elapsed), r => r.account.id);
  assert.deepEqual(order(0), ["a", "b", "available"]);
  b.disabled = true;
  a.five_hour = { used: 100, reset, at };
  assert.deepEqual(order(2_000), ["a", "available", "b"]);
  a.active = {};
  a.last_active_at = new Date(now + 3_000).toISOString();
  assert.deepEqual(order(4_000), ["available", "a", "b"]);
});

test("connection rows show status and reset times without losing identity when traffic changes", () => {
  const accounts = [
    connection("a", 9, { email: "one@team.test", active: { opus: 2 } }),
    connection("b", 8, { email: "two@team.test" }),
    connection("c", 1, { provider: "codex", email: "three@other.test" }),
    connection("d", 3, { five_hour: { used: 100, reset } }),
    connection("e", 4, { disabled: true }),
  ];
  const render = () => Array.from(ui.routeOrder(accounts, now), r => ui.connectionCells(r, now));
  const rows = render();
  assert.deepEqual(rows.map(r => r[1].textContent), ["2 active", "5h unknown", "Next for Codex", "5h limit", "Disabled"]);
  assert.equal(rows[0][1].title, "2 active requests");
  assert.equal(rows[1][1].title, "First backup for Claude");
  assert.equal(rows[2][1].title, "Up next for Codex");
  assert.match(rows[3][4].textContent, /^5h · /);
  accounts[0].active = {};
  accounts[1].active = { opus: 1 };
  const names = new Map(render().map(r => [r[0].children[1].textContent, r[1].textContent]));
  assert.equal(names.get("one@team.test"), "Next for Claude");
  assert.equal(names.get("two@team.test"), "1 active");
});

test("the overnight 1% reading shows elapsed time and cannot support an idle availability claim or an ETA", () => {
  const at = "2026-12-20T02:23:14Z", now = Date.parse("2026-12-20T02:58:21Z");
  const reset = "2026-12-20T04:30:00Z";
  const a = connection("spare", 1, {
    five_hour: { at, reset, used: 99 }, five_hour_fresh: true,
    five_hour_estimate: { at, reset, rate: 10, limit_at: "2026-12-20T03:02:00Z" },
    forecast: { rank: 2, pool_key: "spare" },
  });
  const settings = { routing_supported: true, claude_routing: true };
  const route = () => ui.routeOrder([a], now, settings)[0];
  const cells = () => ui.connectionCells(route(), now);
  assert.equal(cells()[1].textContent, "5h unknown");
  assert.equal(cells()[2].children[0].textContent, "1% · 35m ago");
  assert.match(cells()[2]["aria-label"], /Last known · 1% left.*35m ago/);
  const modal = ui.quotaWindow(a, "five_hour", now, 60);
  assert.equal(modal.children[0].children[1].textContent, "Last known · 1% left · 35m ago");
  assert.equal(modal.children.length, 2);
  assert.equal(ui.accountRisk(a, null, now), undefined);
  assert.equal(ui.sessionOrder([route()], "opus", now).eligible[0], a);
  a.active = { opus: 3 };
  assert.equal(cells()[1].textContent, "3 active");
  a.five_hour.rejected = true;
  assert.equal(cells()[1].textContent, "3 active · 5h limit");
  assert.equal(cells()[2].children[1].textContent, "0%");
  assert.equal(ui.quotaWindow(a, "five_hour", now, 60).children[0].children[1].textContent, "Limit reached");
  assert.match(ui.cardHeader(route(), null, now).children.at(-1).children.at(-1).textContent, /5-hour limit reached.*for new requests/);
  a.active = {};
  assert.equal(cells()[1].textContent, "5h limit");
});

test("5h data expires at five minutes, including explicit no-window checks and their forecasts", () => {
  const settings = { routing_supported: true, claude_routing: true };
  const a = connection("member", 1, { five_hour_absent_at: at });
  const atTTL = now + 300_000;
  const cells = when => ui.connectionCells(ui.routeOrder([a], when, settings)[0], when);
  const pool = { accounts: 1, short_term: { at: new Date(now + 120_000).toISOString(), rate: 5 } };
  assert.equal(cells(atTTL - 1)[1].textContent, "No 5h window");
  assert.equal(cells(atTTL - 1)[2].textContent, "Not reported");
  assert.equal(ui.currentOutlook(pool, [a], atTTL - 1), pool.short_term);
  assert.equal(cells(atTTL)[1].textContent, "5h unknown");
  assert.equal(cells(atTTL)[2].textContent, "No window 5m ago");
  assert.equal(ui.currentOutlook(pool, [a], atTTL), undefined);
  delete a.five_hour_absent_at;
  a.five_hour = { at, reset, used: 16 };
  a.five_hour_invalid_at = new Date(now + 60_000).toISOString();
  assert.equal(cells(atTTL - 1)[1].textContent, "Available");
  assert.equal(cells(atTTL - 1)[2].children[1].textContent, "84%");
  assert.equal(cells(atTTL)[1].textContent, "5h unknown");
  assert.equal(cells(atTTL)[2].children[0].textContent, "84% · 5m ago");
  assert.equal(ui.quotaWindow(a, "five_hour", atTTL, 60).children.at(-1).textContent, "Invalid 5-hour reading · 4m ago");
  assert.equal(ui.currentOutlook(pool, [a], atTTL), undefined);
});

test("unreported, malformed and expired 5h checks use the latest nonfuture evidence", () => {
  const a = connection("member", 1);
  const render = () => ui.compactBalance(a, "five_hour", now);
  assert.equal(render().textContent, "No reading");
  a.five_hour_missing_at = new Date(now - 120_000).toISOString();
  a.five_hour_invalid_at = new Date(now + 1000).toISOString();
  assert.equal(render().textContent, "No reading 2m ago");
  assert.match(render().title, /missing from quota check/);
  a.five_hour_invalid_at = new Date(now - 60_000).toISOString();
  assert.equal(render().textContent, "Invalid reading 1m ago");
  a.five_hour_stale_at = at;
  assert.equal(render().textContent, "Stale at check <1m ago");
  assert.equal(ui.quotaWindow(a, "five_hour", now, 60).children[0].children[1].textContent, "Outdated 5-hour reading");
});

test("warnings name the active account while missing backup readings keep the pool forecast uncertain", () => {
  const crossing = new Date(now + 16 * 60_000).toISOString();
  const accounts = ui.connectionLabels([
    connection("a", 1, { email: "alerts@shared.test", active: { opus: 7 }, forecast: { pool_key: "a" },
      five_hour: { at, reset, used: 81 }, five_hour_estimate: { limit_at: crossing } }),
    connection("b", 2, { email: "one@unique.test", active: { opus: 2 }, forecast: { pool_key: "b" } }),
    connection("c", 3, { email: "two@SHARED.test", provider: "codex", disabled: true }),
    connection("d", 4, { name: "Non-email account" }),
  ]);
  assert.deepEqual(Array.from(accounts, a => a.shortLabel),
    ["alerts@shared.test", "unique.test", "two@SHARED.test", "Non-email account"]);
  const outlook = { at, unknown: 1, missing_keys: ["b"], rate: 42, possible_gaps: [{ start: crossing, end: reset }] };
  const render = () => ui.shortForecastCard("claude", { outlook }, accounts.slice(0, 2), now);
  const card = render();
  assert.match(card.className, /atRisk/);
  assert.doesNotMatch(card.className, /interrupted/);
  assert.equal(card.children[1].children[0].textContent, "alerts@shared.test");
  assert.equal(card.children[1].children[1].textContent, "5h limit ~" + ui.timeOfDay(crossing));
  assert.match(card.children[2].textContent, /7 of 9 active requests · 19% left/);
  assert.match(card.children[3].textContent, /1 other account needs a 5h update/);
  accounts[0].five_hour.at = new Date(now - 5 * 60_000).toISOString();
  assert.equal(render().children[1].children[0].textContent, "Serving now");
});

test("Claude model labels distinguish versions from dates in both naming schemes", () => {
  for (const [id, label] of [
    ["claude-3-5-haiku-20241022", "Haiku 3.5 · 2024-10-22"],
    ["claude-3-7-sonnet-20250219", "Sonnet 3.7 · 2025-02-19"],
    ["claude-opus-4-20250514", "Opus 4 · 2025-05-14"],
    ["claude-sonnet-4-20250514", "Sonnet 4 · 2025-05-14"],
    ["claude-opus-4-1-20250805", "Opus 4.1 · 2025-08-05"],
    ["claude-haiku-4-5-20251001", "Haiku 4.5 · 2025-10-01"],
    ["claude-opus-5", "Opus 5"],
    ["claude-opus-5-5", "Opus 5.5"],
    ["claude-sonnet-5-6", "Sonnet 5.6"],
    ["claude-opus-5-6-custom", "claude-opus-5-6-custom"],
    ["gpt-5-20250807", "gpt-5-20250807"],
  ]) assert.equal(ui.modelLabel(id), label);
});

test("routing preview keeps exact model IDs and the tab selection while grouping dated releases last", () => {
  const dated = "claude-opus-4-20250514", opus = "claude-opus-5-5", latest = "claude-opus-5-6";
  const routes = [{ account: connection("a", 1, {
    models: ["claude-3-7-sonnet-20250219", dated, opus, latest], active: { [latest]: 1 },
  }) }];
  const choose = select => ui.chooseModel(select, routes, routes[0].account.models);
  const select = element();
  select.dataset.savedModel = opus;
  assert.equal(choose(select), opus);
  const [first, second, group] = select.children;
  assert.deepEqual([first.value, second.value], [opus, latest]);
  assert.equal(group.label, "Dated releases");
  assert.equal(group.children[0].textContent, "Opus 4 · 2025-05-14");
  assert.equal(group.children[0].value, dated);
  assert.equal(group.children[1].textContent, "Sonnet 3.7 · 2025-02-19");
  select.value = dated;
  routes[0].account.models.push("claude-sonnet-5");
  assert.equal(choose(select), dated);
  assert.equal(choose(element()), latest);
  routes[0].account.active = {};
  assert.equal(choose(element()), opus);
  routes[0].account.models = [dated, "claude-3-7-sonnet-20250219"];
  assert.equal(choose(element()), dated);
});

test("a shared session order hides the picker and keeps the ranking independent of saved selections", () => {
  const { ui, elements } = createDashboard();
  vm.runInContext("snapshot.settings = { routing_supported: true, claude_routing: true }", ui);
  const accounts = [
    connection("a", 1, { forecast: { rank: 2 } }),
    connection("b", 2, { models: ["sonnet", "opus"], forecast: { rank: 1 } }),
    connection("off", 3, { disabled: true, models: ["old"] }),
    connection("login", 4, { requiresSignIn: true, models: ["other"] }),
  ];
  const refresh = () => {
    const routes = ui.routeOrder(accounts, now);
    ui.drawSessionOrder(routes, "claude", now);
    return routes.find(r => r.account.id === "b");
  };
  ui.document.getElementById("claudeModel").dataset.savedModel = "sonnet";
  const first = refresh();
  assert.equal(elements.claudeModel.hidden, true);
  assert.equal(elements.claudeOrderLabel.textContent, "Claude · New session order");
  assert.deepEqual(elements.claudeChoices.children.map(c => c.dataset.choice), ["b", "a"]);
  assert.equal(first.state, "Choice for new sessions · #1");
  vm.runInContext('provider = "claude"', ui);
  accounts[1].models = ["opus"];
  refresh();
  assert.equal(elements.claudeModel.hidden, false);
  assert.equal(elements.claudeOrderLabel.textContent, "Claude routing preview");
  assert.equal(elements.claudeModel.value, "sonnet");
  assert.deepEqual(elements.claudeChoices.children.map(c => c.dataset.choice), ["a"]);
  accounts[1].models = models;
  refresh();
  assert.equal(elements.claudeModel.hidden, true);
  assert.equal(elements.claudeOrderLabel.textContent, "New session order");
  assert.deepEqual(elements.claudeChoices.children.map(c => c.dataset.choice), ["b", "a"]);
});

test("Claude retry jitter after a shared quota reset does not create a model choice", () => {
  const { ui, elements } = createDashboard();
  vm.runInContext("snapshot.settings = { routing_supported: true, claude_routing: true }", ui);
  const retry = ms => new Date(Date.parse(reset) + ms).toISOString();
  const a = connection("limited", 2, {
    weekly_blocked_until: reset, unavailable: true, forecast: { rank: 1 },
    cooldowns: [
      { scope: "model", model_key: "opus", reason: "quota", retry_at: retry(5067) },
      { scope: "model", model_key: "sonnet", reason: "quota", retry_at: retry(29001) },
    ],
  });
  const b = connection("ready", 1, { forecast: { rank: 2 } });
  const hidden = () => {
    ui.drawSessionOrder(ui.routeOrder([a, b], now), "claude", now);
    return elements.claudeModel.hidden;
  };
  assert.equal(hidden(), true);
  assert.deepEqual(elements.claudeChoices.children.map(c => c.dataset.choice), ["ready"]);
  delete a.weekly_blocked_until;
  a.five_hour = { reset, used: 100, at };
  assert.equal(hidden(), true);
  a.cooldowns[1].reason = "model_not_supported";
  assert.equal(hidden(), false);
  a.cooldowns[1].reason = "quota";
  a.cooldowns[1].retry_at = retry(120_000);
  assert.equal(hidden(), false);
  a.cooldowns[1].retry_at = retry(29001);
  delete a.five_hour;
  assert.equal(hidden(), false);
});

test("the Codex picker follows effective model retry times, including expiry and overlapping limits", () => {
  const { ui, elements } = createDashboard();
  vm.runInContext("snapshot.settings = { routing_supported: true, codex_routing: true }", ui);
  const a = connection("a", 1, { provider: "codex", models: ["x", "y"], forecast: { rank: 1 } });
  const refresh = (at = now) => {
    ui.drawSessionOrder(ui.routeOrder([a], at), "codex", at);
    return elements.codexModel.hidden;
  };
  const later = new Date(Date.parse(reset) + 60_000).toISOString();
  a.cooldowns = [{ scope: "model", model_key: "x", retry_at: reset }];
  assert.equal(refresh(), false);
  assert.equal(elements.codexOrderLabel.textContent, "Codex routing preview");
  assert.equal(refresh(Date.parse(reset)), true);
  a.cooldowns.push({ scope: "model", model_key: "y", retry_at: reset });
  assert.equal(refresh(), true);
  assert.equal(elements.codexChoices.children[0], "Earliest retries");
  a.cooldowns[1].retry_at = later;
  assert.equal(refresh(), false);
  a.cooldowns.push({ scope: "credential", retry_at: later });
  assert.equal(refresh(), true);
  a.models = ["x"];
  a.cooldowns = [{ scope: "model", model_key: "x", retry_at: reset }];
  assert.equal(refresh(), true);
});

test("new sessions follow the selected model's eligible forecast ranks independently of active requests", () => {
  const { ui, elements } = createDashboard();
  const settings = { routing_supported: true, claude_routing: true };
  ui.settings = settings;
  vm.runInContext("snapshot.settings = settings", ui);
  const accounts = ui.connectionLabels([
    connection("a", 1, { email: "a@first.test", forecast: { rank: 1 },
      cooldowns: [{ scope: "model", model_key: "opus", reason: "quota", retry_at: reset }] }),
    connection("b", 2, { email: "b@second.test", forecast: { rank: 2 } }),
    connection("c", 3, { email: "c@third.test", active: { opus: 2 }, forecast: { rank: 3 } }),
    connection("d", 4, { models: ["sonnet"], forecast: { rank: 4 } }),
  ]);
  const refresh = () => {
    ui.drawConnections(ui.displayRoutes(accounts, now, settings), new Map(), new Map(), now);
    return elements.accounts.children[0].children.slice(1);
  };
  const choices = () => elements.claudeChoices.children.map(c => c.dataset.choice);
  const initial = refresh();
  assert.equal(elements.claudeModel.value, "opus");
  assert.deepEqual(choices(), ["b", "c"]);
  assert.equal(initial[0].dataset.id, "b");
  assert.equal(initial[0].children[0].children[1].textContent, "second.test");
  assert.match(initial.find(r => r.dataset.id === "a").children[1].textContent, /Model limit/);
  elements.connectionOrder.value = "active";
  assert.equal(refresh()[0].dataset.id, "c");
  assert.deepEqual(choices(), ["b", "c"]);
  elements.claudeModel.value = "sonnet";
  refresh();
  assert.deepEqual(choices(), ["a", "b", "c", "d"]);
  accounts[1].forecast.rank = 0;
  refresh();
  assert.deepEqual(elements.claudeChoices.children, ["Order unavailable"]);
  settings.claude_routing = false;
  refresh();
  assert.equal(elements.claudeOrder.hidden, true);
});

test("unknown availability cannot prove a model outage or a retry order", () => {
  const held = connection("held", 1, {
    cooldowns: [{ scope: "model", model_key: "opus", reason: "quota", retry_at: reset }],
  });
  const unknown = connection("unknown", 2, { gate: "unknown", policy: { limit: 80 } });
  const accounts = [held, unknown];
  assert.equal(ui.modelInterruption(accounts, now).restricted, true);
  const order = ui.sessionOrder(ui.routeOrder(accounts, now), "opus", now);
  assert.equal(order.unknown, true);
  assert.equal(order.eligible.length, 0);
  assert.equal(order.retries.length, 1);
  assert.equal(order.retries[0].account.id, "held");
});

test("weekly pool share weighs Max and Team balances after removing reserves", () => {
  const rows = [42, 68, 0, 0, 0, 19, 14].map((left, i) => connection("member" + i, 1, {
    plan: { weight: i === 1 ? 5 : 20 }, sample: { at, reset, used: 100 - left },
    policy: i >= 5 ? { limit: 80 } : {},
  }));
  const display = {};
  const text = ui.weeklyPool(rows, now, display);
  assert.equal(display.weightSum, 125);
  assert.equal(display.usable, 9.4);
  const card = ui.weeklyForecastCard("claude", display, text);
  assert.match(card.children[2].textContent, /2 of 7/);
  const table = ui.poolBreakdown("Claude", display).children[1];
  assert.deepEqual(table.children.slice(1).map(row => row.children.at(-1).textContent),
    ["6.72%", "2.72%", "0%", "0%", "0%", "0%", "0%"]);
  rows[0].sample.used = 100;
  rows[1].sample.used = 99;
  const tiny = ui.weeklyPool(rows, now, display);
  assert.match(tiny, /^<0.1%/);
  assert.match(ui.weeklyForecastCard("claude", display, tiny).children[1].children[0].textContent, /^<0.1%/);
  assert.match(ui.poolBreakdown("Claude", display).children[0].textContent, /<0.1%/);
});

test("5h forecast marks uncertainty, identifies stale accounts and distinguishes a simulated reduction", () => {
  const team = connection("team", 1, { five_hour: { at: new Date(now - 8 * 60_000).toISOString(), used: 99, reset },
    forecast: { pool_key: "member" } });
  const gap = { start: new Date(now + 12 * 60_000).toISOString(), end: reset };
  const render = outlook => ui.shortForecastCard("claude", { outlook: { at, ...outlook } }, [team], now);
  const possible = render({ unknown: 1, missing_keys: ["member"], possible_gaps: [gap], rate: 42 });
  assert.equal(possible.children[1].children[0].textContent, "No 5h estimate");
  assert.ok(!possible.children.some(c => c.className?.includes("lane")));
  assert.match(possible.children.at(-1).textContent, /team · Last 5h reading 8m ago/);
  team.five_hour_null_at = new Date(now - 6 * 60_000).toISOString();
  const updated = render({ unknown: 1, missing_keys: ["member"], possible_gaps: [gap], rate: 42 });
  assert.match(updated.children.at(-1).textContent, /team · No 5h window reported 6m ago/);
  assert.equal(updated.children[1].children[0].textContent, "No 5h estimate");
  const known = render({ rate: 42, options: { gaps: [gap], gap_free_factor: .85, reduce_until: reset } });
  assert.match(known.children.at(-1).textContent, /Reduce usage by 15% until/);
  assert.match(render({ rate: 0 }).children[2].textContent, /No recent 5h usage trend/);
});

test("active accounts with weekly percentages but no 5h trend show service and a confirmed reset", () => {
  const old = new Date(now - 66 * 60_000).toISOString();
  const accounts = ui.connectionLabels([
    connection("a", 5, { email: "worker@same.test", active: { opus: 2 }, sample: { at, reset, used: 3 },
      five_hour_absent_at: at, forecast: { pool_key: "a" } }),
    connection("b", 6, { email: "backup@second.test", active: { opus: 11 }, sample: { at, reset, used: 13 },
      five_hour_absent_at: old, forecast: { pool_key: "b" } }),
    connection("c", 0, { email: "other@third.test", sample: { at, reset, used: 89 }, forecast: { pool_key: "c" } }),
    connection("d", 10, { email: "team@same.test", active: { opus: 1 }, sample: { at, reset, used: 71 },
      five_hour: { at, reset, used: 100 }, forecast: { pool_key: "d" } }),
  ]);
  const outlook = { at, unknown: 3, missing_keys: ["b", "c"], blocks: { d: { start: at, end: reset, confirmed: true } } };
  const render = () => ui.shortForecastCard("claude", { outlook }, accounts, now);
  const card = render();
  assert.equal(card.children[1].children[0].textContent, "Serving now");
  assert.equal(card.children[1].children[1].textContent, "worker@same.test, second.test");
  assert.equal(card.children[2].textContent, "No 5-hour window reported · Oldest check 1h 6m ago");
  assert.equal(card.children[3].textContent, "team@same.test · 5h limit until " + ui.timeOfDay(reset));
  assert.doesNotMatch(card.className, /atRisk|interrupted/);
  assert.equal(ui.connectionCells(ui.routeOrder([accounts[0]], now)[0], now)[2].textContent, "Not reported");
  assert.equal(ui.connectionCells(ui.routeOrder([accounts[1]], now)[0], now)[2].textContent, "No window 1h 6m ago");
  outlook.blocks = {};
  assert.match(render().children[3].textContent, /second.test · No 5h window reported 1h 6m ago .*third.test · no 5h reading/);
  accounts[0].active = {};
  const staleOnly = ui.shortForecastCard("claude", {}, accounts, now);
  assert.equal(staleOnly.children[2].textContent, "No 5-hour window reported · Checked 1h 6m ago");
  assert.ok(!staleOnly.children.some(c => c.className?.includes("lane")));
  accounts[1].five_hour_missing_at = at;
  assert.match(render().children[2].textContent, /No current 5h usage readings/);
});

test("a missing spare only shades the unproven part of the five-hour forecast", () => {
  const after = minutes => new Date(now + minutes * 60_000).toISOString();
  const spare = connection("spare", 1, { forecast: { pool_key: "spare" } });
  const outlook = { at, unknown: 1, rate: 10, missing_keys: ["spare"], covered_until: after(120),
    possible_gaps: [{ start: after(120), end: after(300) }] };
  const render = () => ui.shortForecastCard("claude", { outlook }, [spare], now);
  const card = render();
  assert.equal(card.children[1].children[0].textContent, "Covered until ~" + ui.timeOfDay(after(120)));
  assert.equal(card.children[1].children[1].textContent, "Later availability unknown");
  assert.equal(card.children[3].children.find(c => c.className === "jointCoverage").style.width, "40%");
  assert.ok(!card.children[3].children.some(c => c.className.includes("Gap")));
  const summary = element();
  ui.coverageGaps(summary, { windows: {}, gaps: [], short_term: outlook }, ui.coverageScale(now, now + 300 * 60_000, outlook));
  const parts = summary.children[0].children[1].children;
  assert.equal(parts.find(c => c.className === "jointCoverage").style.width, "40%");
  assert.equal(parts.find(c => c.className === "unestimated").style.left, "40%");
  outlook.covered_until = after(300);
  outlook.possible_gaps = [];
  assert.equal(render().children[1].children[0].textContent, "Should last 5 hours");
  outlook.rate = 0;
  assert.equal(render().children[1].children[0].textContent, "No 5h estimate");
});

test("the joint 5h simulation takes precedence over overlapping weekly estimates at full demand", () => {
  const weeklyGap = { start: at, end: reset };
  const display = { capacity: { gaps: [weeklyGap] }, outlook: { at, gaps: [], rate: 12 } };
  const render = () => ui.shortForecastCard("claude", display, [], now);
  assert.equal(render().children[1].children[0].textContent, "Possibly blocked now");
  display.outlook.options = { gap_free_factor: 1 };
  assert.equal(render().children[1].children[0].textContent, "Should last 5 hours");
  assert.ok(render().children[3].children.every(c => c.className !== "poolGap"));
});

test("a confirmed 5-hour hold shows both resets, the remaining wait and the next risk, without advice to pause", () => {
  const local = (h, m, s = 0) => new Date(2026, 11, 19, h, m, s).toISOString();
  const at = local(20, 12, 29);
  const team = local(22, 10), max = local(22, 50), end = local(25, 12, 29);
  const accounts = ["Team", "Max 20x"].map(name => connection(name, 1, {
    plan: { name }, forecast: { pool_key: name },
  }));
  const gaps = [{ start: at, end: team }, { start: local(22, 43, 45), end: max }, { start: local(25, 5), end }];
  const blocks = {
    Team: { start: at, end: team, confirmed: true },
    "Max 20x": { start: at, end: max, confirmed: true },
  };
  const outlook = { at, gaps, blocks, rate: 7.11, options: { gaps, gap_free_factor: 0, reduce_until: end } };
  const render = () => ui.shortForecastCard("claude", { outlook, usable: 7.4 }, accounts, Date.parse(at));
  const card = render();
  assert.match(card.children[0].children[0].children[1], /Claude · 5-hour limit reached/);
  assert.equal(card.children[1].children[0].textContent, "Earliest retry 22:10");
  assert.equal(card.children[1].children[1].textContent, "Blocked now · 1h 58m left");
  assert.equal(card.children.at(-1).textContent, "Resets · Team 22:10 · Max 20x 22:50 · Possible interruption 22:43–22:50");
  outlook.options.gaps = [gaps[0], gaps[2]];
  assert.match(render().children.at(-1).textContent, /Possible interruption from 01:05 tomorrow$/);
  outlook.options.gap_free_factor = .5;
  assert.doesNotMatch(render().children.at(-1).textContent, /Reduce usage|Pause/);
  blocks.Team.confirmed = false;
  assert.equal(render().children[1].children[0].textContent, "Possibly blocked now");
});

test("the 5-hour horizon is not a promised reset and recovery times after midnight say tomorrow", () => {
  const now = +new Date(2026, 11, 19, 22, 30);
  const at = new Date(now).toISOString();
  const account = connection("team", 1, { forecast: { pool_key: "team" } });
  const render = (hours) => {
    const gap = { start: at, end: new Date(now + hours * 3600000).toISOString() };
    const outlook = { at, gaps: [gap], blocks: { team: { ...gap, confirmed: true } } };
    return ui.shortForecastCard("claude", { outlook }, [account], now).children[1].children;
  };
  assert.equal(render(2)[0].textContent, "Earliest retry 00:30 tomorrow");
  assert.equal(render(5)[0].textContent, "Blocked now");
  assert.equal(render(5)[1].textContent, "for at least 5h");
});

test("the compact weekly balance marks local midnight, not the forecast's start time", () => {
  const capacity = { ...projection(), gaps: [] };
  const card = ui.weeklyForecastCard("claude", { capacity, usableLabel: "7.4%", balances: [{ available: 12 }] });
  assert.equal(card.children[1].children[0].textContent, "7.4% left");
  assert.equal(card.children[1].children[1].textContent, "No weekly shortfall expected");
  const chart = card.children[2];
  const ticks = chart.children[1].children;
  const midnight = new Date(now);
  midnight.setHours(24, 0, 0, 0);
  const days = chart.children[0].children.filter(node => node.class === "day");
  assert.equal(ticks.length, days.length + 1);
  assert.ok(ticks.length >= 7);
  assert.equal(ticks[0].textContent, "Now");
  for (const [i, tick] of ticks.slice(1).entries()) {
    assert.equal(tick.dateTime, midnight.toISOString());
    assert.equal(tick.children[1].textContent, String(midnight.getDate()).padStart(2, "0"));
    assert.equal(+days[i].x1, 1008 * ((+midnight - now) / (7 * 86400000)));
    midnight.setDate(midnight.getDate() + 1);
  }
});

test("the weekly warning leads with the next gap and marks every affected local day", () => {
  const local = (day, hour, minute = 0) => new Date(2026, 11, day, hour, minute).toISOString();
  const start = local(21, 19, 33);
  const capacity = { ...projection(), start, end: local(28, 19, 33), resets: [],
    points: [{ at: start, remaining: 61.1 }, { at: local(28, 19, 33), remaining: 25 }],
    gaps: [{ start: local(27, 3, 34), end: local(27, 9) }, { start: local(27, 23), end: local(28, 2) }] };
  const card = ui.weeklyForecastCard("claude", { capacity, usableLabel: "61.1%", balances: [{ available: 12 }] }, "", +new Date(start));
  assert.match(card.children[0].children[0].children[1], /2 possible weekly gaps/);
  const [range, duration] = card.children[1].children;
  assert.equal(range.textContent, "Sun 27 · 03:34–09:00");
  assert.equal(duration.textContent, "5h 26m");
  assert.match(card.children[3].textContent, /^61.1% left after reserves/);
  const [chart, dates] = card.children[2].children;
  assert.equal(chart.children.filter(c => c.class === "gap").length, 2);
  assert.deepEqual(dates.children.filter(t => t.className === "gapDay").map(t => t.children[0].textContent), ["Sun", "Mon"]);
  const from = Date.parse(local(27, 23)), stop = Date.parse(local(28, 2));
  assert.equal(ui.gapLabel(from, stop, now, false).range, "Sun 27 23:00 – Mon 28 02:00");
  assert.equal(ui.gapLabel(from, stop, now, true).range, "From Sun 27 · 23:00");
  assert.equal(ui.gapLabel(from, stop, now, true).duration, "≥3h 00m");
  assert.equal(ui.gapLabel(from, stop, stop - 25_000, true).duration, "End unknown");
});

test("weekly exhaustion takes precedence over a five-hour limit without moving the retry time", () => {
  const week = { at, used: 100, reset: "2026-12-10T13:00:00Z" };
  const row = connection("limited", 1, { weekly: week, five_hour: { at, used: null, rejected: true, reset } });
  const route = (when) => ui.routeOrder([row], when)[0];
  assert.equal(route(now).light, "weeklyExhausted");
  assert.match(route(now).state, /Weekly quota exhausted.*5-hour limit reached/);
  assert.equal(route(now).availableAt, Date.parse(reset));
  assert.match(ui.quotaWindow(row, "weekly", now, 60).children[0].children[1].className, /weeklyExhausted/);
  assert.equal(ui.quotaWindow(row, "five_hour", now, 60).children[0].children[1].className, "fiveHourLimited");
  assert.equal(route(Date.parse(week.reset)).light, "fiveHourLimited");
  assert.equal(route(Date.parse(reset)).light, "next");
  row.weekly = { used: null, rejected: true, reset, at };
  row.cooldowns = [{ scope: "credential", reason: "quota", retry_at: "2026-12-10T15:00:25Z" }];
  assert.equal(route(Date.parse(reset)).light, "weeklyExhausted");
  assert.equal(route(Date.parse(reset) + 25_000).light, "next");
  const reserve = connection("reserve", 2, { gate: "limit", policy: { limit: 80 }, sample: { at, used: 80, reset } });
  assert.equal(ui.routeOrder([reserve], now)[0].light, "blocked");
  reserve.sample.used = 100;
  assert.equal(ui.routeOrder([reserve], now)[0].light, "weeklyExhausted");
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

test("a host balance cannot lift an unknown reserve gate after a plugin restart", () => {
  const row = connection("reserved", 1, {
    gate: "unknown", policy: { limit: 80 }, weekly: { used: 80, reset, at }, weekly_fresh: true,
  });
  assert.match(ui.availability(row, now).blocked, /Weekly reserve reached.*Refresh quota/);
  assert.equal(ui.availability(row, now).availableAt, Date.parse(reset));
  assert.match(ui.quotaWindow(row, "weekly", now, 60).children[0].children[1].textContent, /Last known/);
  row.policy.override_until = reset;
  assert.equal(ui.availability(row, now).blocked, "Refresh quota to check the reserve");
  row.next_auto_refresh = reset;
  assert.equal(ui.availability(row, now).blocked, "Weekly quota check scheduled");
  row.refreshing = true;
  assert.equal(ui.availability(row, now).blocked, "Checking weekly quota");
});

test("an older in-week reading stays routable and is presented as historical until reset", () => {
  const row = connection("reserved", 1, {
    gate: "", policy: { limit: 80 }, sample: { used: 2, reset, at }, fresh: false,
    sample_source: "automatic", five_hour_absent_at: at,
  });
  const later = now + 5 * 60_000;
  Object.assign(row, ui.mergeQuotaWindows(row, {}, later));
  assert.equal(ui.availability(row, later).blocked, "");
  const historical = ui.compactBalance(row, "weekly", later);
  assert.equal(historical.children[1].className, "historicalValue");
  assert.match(historical.title, /Last known · 98% left.*5m ago/);
  assert.equal(ui.compactBalance(row, "weekly", now).children[1].className, undefined);
  const details = ui.quotaWindow(row, "weekly", later, 60);
  assert.equal(details.className, "quotaWindow weekly");
  const weekly = details.children[0].children;
  assert.equal(weekly[1].textContent, "Last known · 98% left");
  assert.match(weekly[2].className, /historical/);
  assert.equal(weekly[2].children[0].style.width, "98%");
  assert.match(details.children[1].textContent, /^Measured .* · automatic$/);
  const session = ui.quotaWindow(row, "five_hour", later, 60);
  assert.equal(session.className, "quotaWindow five_hour");
  assert.equal(session.children[0].children[1].textContent, "No 5h window reported");
  assert.match(session.children[1].textContent, /^Last checked \d{4}-\d{2}-\d{2} \d\d:\d\d$/);
  row.gate = "unknown";
  assert.equal(ui.quotaWindow(row, "weekly", Date.parse(reset), 60).children[0].children[1].textContent, "No update since reset");
  assert.match(ui.availability(row, Date.parse(reset)).blocked, /Refresh quota/);
});

test("scheduled checks keep manual refresh available and never invent a timestamp", () => {
  const controls = (fields) => {
    const cell = element();
    ui.appendRefreshControls(cell, connection("team", 1, fields), now);
    return cell.children;
  };
  const ready = controls({ next_auto_refresh: reset });
  assert.equal(ready[0].disabled, false);
  assert.equal(ready.length, 1);
  assert.equal(ready[0].className, "refreshQuota");
  assert.equal(ready[0].textContent, "");
  assert.match(ready[0]["aria-label"], /Refresh quota for team/);
  assert.match(ready[0]["data-hint"], /Next automatic check \d{4}-\d{2}-\d{2} \d\d:\d\d$/);
  for (const next_auto_refresh of [null, undefined, "invalid", "0001-01-01T00:00:00Z"])
    assert.equal(controls({ next_auto_refresh })[0]["data-hint"], "Refresh quota");
  assert.match(controls({ next_auto_refresh: at })[0]["data-hint"], /Automatic check due now/);
  assert.equal(controls({ disabled: true, next_auto_refresh: reset }).length, 0);
  const busy = controls({ refreshing: true, next_auto_refresh: reset });
  assert.equal(busy[0].disabled, true);
  assert.equal(busy.length, 1);
  const cooldown = controls({ refresh_after: new Date(now + 25_000).toISOString(), next_auto_refresh: reset });
  assert.equal(cooldown[0].disabled, true);
  assert.match(cooldown[0]["data-hint"], /Refresh available in 25s/);
  assert.match(cooldown[0]["data-hint"], /Next automatic check/);
});

test("paused quota checks skip bulk refresh but allow a manual check for that account", async () => {
  const { ui } = createDashboard();
  const paused = connection("one", 1, { auto_refresh_paused: true, next_auto_refresh: reset, gate: "unknown" });
  const bulk = element(), cell = element();
  ui.drawBulkRefresh(bulk, [paused], now);
  assert.equal(bulk.disabled, true);
  ui.drawBulkRefresh(bulk, [paused, connection("two", 2)], now);
  assert.equal(bulk.disabled, false);
  assert.match(bulk["aria-label"], /skips paused accounts/);
  assert.equal(ui.availability(paused, now).blocked, "Refresh quota to check the reserve");
  ui.appendRefreshControls(cell, paused, now);
  const button = cell.children[0];
  assert.equal(button.disabled, false);
  assert.equal(button["data-hint"], "Refresh quota\nAutomatic quota checks paused");
  assert.match(button["aria-label"], /Automatic quota checks paused/);
  let scope;
  ui.refreshQuotas = request => { scope = request; };
  await button.onclick();
  assert.deepEqual({ ...scope }, { account_id: "one" });
  assert.equal(ui.canRefreshQuota({ ...paused, refresh_after: reset }, now), false);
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

test("a new release needs a reading under five minutes old, but an existing one can be restored", async () => {
  const { ui, elements } = createDashboard();
  const row = connection("reserve", 5, {
    policy: { limit: 80 }, sample: { used: 85, reset, at }, fresh: true,
  });
  const deadline = now + 5 * 60_000;
  const action = ui.reserveAction(row, deadline - 1);
  assert.equal(action.disabled, false);
  assert.equal(ui.reserveAction(row, deadline).disabled, true);
  vm.runInContext("Date.now = () => " + deadline, ui);
  await action.onclick();
  assert.match(elements.message.textContent, /Refresh quota before using the reserve/);
  row.fresh = false;
  row.override = true;
  row.policy.override_until = reset;
  const restore = ui.reserveAction(row, deadline);
  assert.equal(restore.textContent, "Restore reserve");
  assert.equal(restore.disabled, false);
});

test("the reserve dialog describes both opt-ins for a shared API key", () => {
  const html = readFileSync(path.join(__dirname, "../web/index.html"), "utf8");
  assert.match(html, /X-Override-Reserve: true<\/code> keeps the emergency reserve/);
  assert.match(html, /X-Override-Reserve: 10%<\/code> keeps the higher of 10% and the emergency reserve/);
});

function reserveDashboard() {
  const writes = [], previews = [], clients = ["Review", "OPS"];
  const { ui, elements } = createDashboard(async (path, options) => {
    if (path.endsWith("/reserve-preview")) {
      previews.push(JSON.parse(options.body));
      return Response.json({ next_reset: reset, added_seconds: 900, gap_seconds: 9900 });
    }
    assert.equal(path, "/v0/management/plugins/weekly-quota-router/reserve-access");
    assert.equal(options.method, "POST");
    const body = JSON.parse(options.body);
    writes.push(body);
    if (body.client === "OPS") return new Response("Refresh quota first", { status: 400 });
    return Response.json({ ok: true });
  });
  const a = connection("account", 1, {
    policy: { limit: 80 }, sample: { used: 81, reset, at }, fresh: true,
  });
  ui.account = a;
  ui.clients = clients;
  vm.runInContext(`Date.now = () => ${now}; rows = [account]; snapshot.reserve_clients = clients`, ui);
  elements.accessEditor = {
    showModal() { this.open = true; },
    close() { this.open = false; },
  };
  elements.accessKeep = { valueAsNumber: 5 };
  return { ui, elements, a, writes, previews, submit: () => elements.accessForm.onsubmit({ preventDefault() {} }) };
}

test("release without registered clients previews the next pool gap before offering to save", async () => {
  const { ui, elements, a, writes, previews } = reserveDashboard();
  await ui.reserveAction(a, now, []).onclick();
  assert.equal(elements.accessEditor.open, true);
  assert.equal(elements.accessTarget.hidden, true);
  assert.equal(elements.accessScope.hidden, true);
  assert.equal(elements.accessKeep.disabled, true);
  assert.deepEqual(previews, [{ account_id: a.id, mode: "all", keep: 0 }]);
  assert.deepEqual(writes, []);
  const [resetLine, times, note] = elements.accessPreview.children[0].children;
  assert.equal(resetLine.textContent, "Next weekly reset · " + ui.date(reset));
  assert.equal(times.children[0].children[1].textContent, "15m");
  assert.equal(times.children[1].children[1].textContent, "2h 45m");
  assert.equal(note.textContent, "Based on weekly quota only.");
});

test("scoped preview tracks changes to the floor, duration and audience without a grant", async () => {
  const { ui, a, elements, writes, previews } = reserveDashboard();
  await ui.reserveAction(a, now).onclick();
  assert.deepEqual(previews[0], { account_id: a.id, mode: "15m", keep: 5 });
  elements.accessKeep.valueAsNumber = 10;
  await elements.accessKeep.oninput();
  assert.equal(previews[1].keep, 10);
  elements.accessMode.value = "session";
  await elements.accessMode.onchange();
  assert.equal(previews[2].mode, "session");
  assert.match(elements.accessPreview.children[0].children[2].textContent, /one session sends all requests with the header/);
  elements.accessClient.selectedIndex = 2;
  await elements.accessClient.onchange();
  assert.deepEqual(previews[3], { account_id: a.id, mode: "all", keep: 0 });
  assert.deepEqual(writes, []);
});

test("late reserve previews cannot overwrite the latest result or invent missing forecasts", async () => {
  let release;
  const delay = new Promise((resolve) => { release = resolve; });
  const { ui, elements } = createDashboard(async (_, options) => {
    if (JSON.parse(options.body).mode === "all") return Response.json(null);
    await delay;
    return Response.json({ next_reset: reset, added_seconds: 900, gap_seconds: 0 });
  });
  const a = connection("review", 1, { policy: { limit: 80 }, sample: { used: 81 } });
  const first = ui.previewReserve(a, "15m", 5);
  await ui.previewReserve(a, "all", 0);
  release();
  await first;
  assert.match(elements.accessPreview.children[0].children[0].textContent, /No forecast/);
});

test("reserve access defaults to one named key, validates the floor and never edits the shared reserve", async () => {
  const { ui, elements, a, writes, submit } = reserveDashboard();
  assert.match(ui.reserveAction(a, now, []).textContent, /all this week/);
  const action = ui.reserveAction(a, now);
  assert.equal(action.textContent, "Reserve access…");
  await action.onclick();
  assert.equal(elements.accessEditor.open, true);
  assert.equal(elements.accessClient.value, "Review");
  assert.equal(elements.accessScope.hidden, false);
  assert.equal(elements.accessMode.value, "15m");
  assert.equal(elements.accessKeep.value, "5");
  for (const value of [0, 1.5, 19, 20, NaN]) {
    elements.accessKeep.valueAsNumber = value;
    await submit();
    assert.equal(elements.accessError.hidden, false);
  }
  assert.deepEqual(writes, []);
  elements.accessKeep.valueAsNumber = 5;
  elements.accessMode.value = "session";
  elements.accessMode.onchange();
  assert.match(elements.accessHint.textContent, /15 minutes.*1 hour/);
  await submit();
  assert.deepEqual(writes, [{ account_id: a.id, client: "Review", mode: "session", keep: 5 }]);
  assert.equal(elements.accessEditor.open, false);
  assert.deepEqual(a.policy, { limit: 80 });
  a.fresh = false;
  a.reserve_access = { client: "Review", mode: "session", keep: 5, until: reset, claimed: false };
  assert.match(ui.accessSummary(a.reserve_access), /Next session.*Review.*5%.*2026-12-/);
  assert.equal(ui.clientAccess(a, Date.parse(reset)), null);
  const revoke = ui.reserveAction(a, now);
  assert.equal(revoke.textContent, "Revoke access");
  await revoke.onclick();
  assert.deepEqual(writes[1], { account_id: a.id, mode: "revoke" });
});

test("the reserve dialog surfaces errors, warns about global release and blocks stale changes", async () => {
  const { ui, elements, a, writes, submit } = reserveDashboard();
  await ui.reserveAction(a, now).onclick();
  elements.accessClient.value = "OPS";
  elements.accessClient.onchange();
  assert.equal(elements.accessScope.hidden, false);
  elements.accessKeep.valueAsNumber = 5;
  await submit();
  assert.equal(elements.accessError.textContent, "Refresh quota first");
  assert.equal(elements.accessEditor.open, true);
  elements.accessClient.selectedIndex = 2;
  elements.accessClient.onchange();
  assert.equal(elements.accessKeep.disabled, true);
  assert.equal(elements.accessScope.hidden, true);
  assert.match(elements.grantAccess.textContent, /all this week/);
  assert.match(elements.accessHint.textContent, /Every client.*entire reserve/);
  a.fresh = false;
  await submit();
  assert.match(elements.accessError.textContent, /expired/);
  assert.equal(writes.length, 1);
});

test("weekly card warnings follow shared cutoffs and show the recent individual pace only on hover", () => {
  const sample = { at, reset, used: 78 };
  const weekly = { at, reset, rate: 4, limit_at: "2026-12-10T12:30:00Z" };
  const a = connection("first", 10, { sample, policy: { limit: 80 }, forecast: { weekly, at_risk: true } });
  Object.assign(a, ui.mergeQuotaWindows(a, {}, now));
  const projection = { remaining: 2, limit_at: "2026-12-10T12:15:00Z" };
  const forecast = () => ui.quotaWindow(a, "weekly", now, 60, projection).children.at(-1);
  assert.equal(forecast().textContent, "May reach the reserve in 15m");
  assert.match(forecast().title, /Recent usage on this account · 4 pts\/h/);
  assert.equal(forecast().className, "warn");
  assert.doesNotMatch(ui.quotaWindow(a, "weekly", now, 60).children.at(-1).textContent, /May reach/);
  assert.equal(ui.routeOrder([connection("second", 1), a], now)[0].account.id, "first");
  a.override = true;
  assert.match(forecast().textContent, /May reach the limit/);
  projection.limit_at = new Date(now + 60 * 60_000).toISOString();
  assert.notEqual(forecast().className, "warn");
  delete projection.limit_at;
  assert.equal(forecast().textContent, "Should last until reset");
  assert.notEqual(forecast().className, "warn");
  a.five_hour = sample;
  a.five_hour_fresh = true;
  a.five_hour_estimate = { at, reset, rate: 1.5, unused: 17.5 };
  assert.equal(ui.quotaWindow(a, "five_hour", now, 60).children.at(-1).textContent, "About 17.5% left at reset · 1.5 pts/h");
});

test("the dashboard combines native plan tiers without extrapolating from individual rates", async () => {
  const at = new Date().toISOString();
  const reset = new Date(Date.now() + 72 * 3_600_000).toISOString();
  const accounts = [
    connection("active", 10, { hostRequests: true, sample: { used: 80, at, reset }, forecast: { pool_rate: 5 } }),
    connection("idle", 8, { sample: { used: 2, at, reset }, policy: { limit: 80 } }),
    connection("team", 1, { sample: { used: 50, at, reset }, forecast: { pool_rate: 2 } }),
  ];
  const files = accounts.map(({ id }) => ({
    id, success: id === "active" ? 1 : 0,
    organization_type: id === "team" ? "claude_team" : "claude_max",
    rate_limit_tier: id === "team" ? "default_claude_max_5x" : "default_claude_max_20x",
  }));
  const calls = [];
  const { ui } = createDashboard(async (path) => {
    calls.push(path);
    return Response.json(path.endsWith("/status") ? { accounts } : { files });
  });
  vm.runInContext('key = "fixture"; draw = () => {}', ui);
  await ui.load();
  assert.equal(calls.length, 2);
  const rows = vm.runInContext("rows", ui);
  assert.equal(rows[0].plan.name, "Max 20x");
  assert.equal(rows[2].plan.name, "Team");
  assert.equal(rows[2].plan.weight, 5);
  const when = Date.parse(at);
  const pool = { accounts: 3, estimated: 1, complete: false };
  assert.equal(ui.poolForecast(pool, rows, when), "~49.1% of weekly quota usable · waiting for usage data");
  rows[1].override = true;
  assert.match(ui.weeklyPool(rows, when), /^~58%/);
  rows[1].override = false;
  rows[1].weekly.at = new Date(when - 70 * 60_000).toISOString();
  assert.match(ui.weeklyPool(rows, when), /^~49.1%/);
  assert.equal(ui.weeklyPool(rows, when + 6 * 60_000), "");
  rows[2].plan = ui.claudePlan({ organization_type: "claude_team" });
  assert.equal(ui.weeklyPool(rows, when), "");
});

test("weekly pool respects resets, paused accounts, rejections and actual quota gaps", () => {
  const plan = ui.claudePlan({ rate_limit_tier: "default_claude_max_20x" });
  const a = connection("one", 1, { plan, sample: { used: 60, at, reset }, forecast: { pool_rate: 1 } });
  const b = connection("two", 2, { plan, weekly: { used: 10, rejected: true, at, reset } });
  const rows = [a, b, connection("paused", 1, { policy: { limit: 0 } }), connection("off", 1, { disabled: true })];
  assert.equal(ui.weeklyPool(rows, now), "~20% of weekly quota usable · waiting for usage data");
  a.forecast.pool_seconds = 604_800;
  assert.doesNotMatch(ui.weeklyPool(rows, now), /observed/);
  assert.match(ui.poolForecast({ complete: true, empty_at: at, until: reset }, rows, now), /waiting for usage data/);
  b.weekly.used = null;
  assert.match(ui.weeklyPool(rows, now), /^~20%/);
  a.forecast.pool_rate = 0;
  assert.match(ui.weeklyPool(rows, now), /waiting for usage data/);
  a.weekly = { used: 61, at, reset: new Date(Date.parse(reset) + 60_000).toISOString() };
  assert.equal(ui.weeklyPool(rows, now), "");
  a.weekly = { used: 2, at, reset };
  assert.equal(ui.weeklyPool(rows, now), "");
  a.weekly.used = 100;
  assert.match(ui.weeklyPool(rows, now), /No usable weekly quota until/);
  assert.equal(ui.weeklyPool(rows, Date.parse(reset)), "");
});

function projection() {
  const hour = (n) => new Date(now + n * 3_600_000).toISOString();
  return {
    start: at, end: hour(168), mode: "hourly", observed_hours: 50, remaining: 20,
    windows: { member: { reset, remaining: 20, limit: 100, next_limit: 100, priority: 1, weight: 1 } },
    demand_per_day: 21, sustainable_per_day: 14.29, unmet: 27, unused: 7,
    gaps: [{ start: hour(138), end: hour(168), unmet: 27 }],
    resets: [{ at: reset, unused: 7, added: 100, remaining: 100 }],
    points: Array.from({ length: 169 }, (_, i) =>
      ({ at: hour(i), remaining: i < 3 ? 20 - i * 4 : Math.max(0, 100 - (i - 3) * 100 / 135) })),
  };
}

test("a later traffic reading keeps the seven-account simulation, warnings and timeline together", async () => {
  const plan = { ...projection(), remaining: 13.08, windows: {}, gaps: [] };
  const prior = new Date(now - 30_000).toISOString();
  const accounts = [17, 39, 81, 86, 100, 100, 100].map((used, i) => {
    const id = "p" + i, weight = i ? 20 : 5, limit = i === 2 || i === 3 ? 80 : 100;
    plan.windows[id] = { reset, remaining: Math.max(0, limit - used), limit, next_limit: limit, priority: i, weight };
    const sample = { at: prior, reset, used };
    return connection(id, i, { plan: { name: i ? "Max 20x" : "Team", weight }, policy: { limit },
      sample: i ? sample : undefined, forecast: { pool_key: id, pool_sample: i ? undefined : sample } });
  });
  accounts[1].five_hour = { at: prior, reset, used: 22 };
  const gap = { start: plan.points[1].at, end: reset };
  const pool = { accounts: 7, complete: true, short_term: { at, gaps: [gap], blocks: { p1: { ...gap, confirmed: false } } } };
  const capacity = { claude: plan }, forecast = { providers: { claude: pool } };
  const files = [
    { id: "p0", organization_type: "claude_team", success: 1, quota: claude({
      "anthropic-ratelimit-unified-7d-utilization": "0.18",
      "anthropic-ratelimit-unified-7d-reset": seconds,
    }) },
    { id: "p1", quota: claude({
      "anthropic-ratelimit-unified-5h-utilization": "0.23",
      "anthropic-ratelimit-unified-5h-reset": seconds,
    }) },
    { id: "p6", model_quotas: { opus: claude({
      "anthropic-ratelimit-unified-5h-status": "rejected",
      "anthropic-ratelimit-unified-5h-reset": String(now / 1000 - 3600),
    }, new Date(now - 6 * 3600000).toISOString()) } },
  ];
  const { ui, elements } = createDashboard(async path =>
    Response.json(path.endsWith("/status") ? { accounts, capacity, forecast } : { files }));
  vm.runInContext('key = "fixture"; Date.now = () => ' + now, ui);
  const render = async (when = now) => {
    const { data, accounts: rows } = await ui.readDashboard();
    const { plans } = ui.drawForecast(data.forecast, rows, when, settings, 0, {}, {}, data.capacity);
    ui.drawTimeline(rows, when, plans);
    return { rows, plan: plans.get("claude"), text: elements.forecastPools.children[0].children.map(n => n.textContent).join(" ") };
  };
  const result = await render();
  assert.match(result.text, /5-hour limits may block requests.*~13.1% of weekly quota usable · weekly quota should last 7 days/);
  assert.ok(elements.forecastPools.children[0].title.includes(ui.date(at, true)));
  assert.equal(result.rows[0].weekly.used, 18);
  assert.equal(result.rows[1].five_hour.used, 23);
  assert.equal(result.plan.short_term.gaps.length, 1);
  const timeline = elements.timeline.children[0].children;
  assert.equal(timeline[2].children[0].children[0].textContent, "83%");
  assert.equal(timeline.at(-1).className, "shortTimeline");
  assert.match((await render(now + 300000)).text, /forecast expired/);
  accounts[6].five_hour = { used: 100, at: new Date(now - 7 * 3600000).toISOString(),
    reset: new Date(now - 2 * 3600000).toISOString() };
  files[0].quota = claude({
    "anthropic-ratelimit-unified-7d-status": "rejected",
    "anthropic-ratelimit-unified-7d-reset": String(now / 1000 - 3600),
  }, new Date(now - 6 * 3600000).toISOString());
  assert.match((await render()).text, /5-hour limits may block requests/);
  files[1].quota = rejection;
  const changed = await render();
  assert.equal(changed.plan.remaining, 13.08);
  assert.equal(changed.plan.short_term, undefined);
  assert.doesNotMatch(changed.text, /5-hour limits.*block requests/);
});

test("a newer host reading cannot revive stale inputs or override a change of window or availability", async () => {
  const plan = projection();
  const a = connection("one", 1, { policy: { limit: 80 }, sample: { used: 60, at, reset },
    forecast: { pool_key: "member" } });
  Object.assign(plan.windows.member, { limit: 80, next_limit: 80 });
  const usage = (used, until = seconds) => claude({
    "anthropic-ratelimit-unified-7d-reset": until,
    ...(used == null ? { "anthropic-ratelimit-unified-7d-status": "rejected" }
      : { "anthropic-ratelimit-unified-7d-utilization": String(used) }),
  });
  const file = { id: "one", quota: usage(0.61) };
  const { ui } = createDashboard(async path =>
    Response.json(path.endsWith("/status") ? { accounts: [a], capacity: { claude: plan } } : { files: [file] }));
  vm.runInContext('key = "fixture"; Date.now = () => ' + now, ui);
  const project = async () => {
    const { data, accounts } = await ui.readDashboard();
    const display = {};
    ui.weeklyPool(accounts, now, display, data.capacity.claude);
    return display;
  };
  assert.ok((await project()).capacity);
  for (const q of [usage(null), usage(1), usage(0.8), usage(0.61, String(+seconds + 120))]) {
    file.quota = q;
    const result = await project();
    assert.equal(result.capacity, undefined);
    assert.match(result.waiting, /one.*(reset|reserve)/);
  }
  file.quota = usage(0.61);
  file.requires_sign_in = true;
  assert.equal((await project()).capacity, undefined);
  file.requires_sign_in = false;
  file.disabled = true;
  assert.equal((await project()).capacity, undefined);
  file.disabled = false;
  a.sample.at = new Date(now - 75 * 60000 - 1).toISOString();
  assert.equal((await project()).capacity, undefined);
});

test("the simulation looks past resets and keeps five-hour warnings separate from the weekly ETA", () => {
  const plan = projection();
  const a = connection("one", 1, { sample: { used: 80, at, reset }, forecast: { pool_key: "member", pool_rate: 10 } });
  const pool = { accounts: 1, complete: false };
  const display = {};
  const projected = () => ui.poolForecast(pool, [a], now, display, plan);
  assert.equal(projected(), "~20% of weekly quota usable · estimated to run out " +
    ui.date(plan.gaps[0].start) + " · 2d 2h observed");
  assert.equal(display.tone, "metric-warn");
  plan.gaps = [];
  assert.match(projected(), /enough for 7 days/);
  const shortTerm = { ...pool, complete: true, empty_at: plan.points[1].at, until: reset };
  assert.match(ui.poolForecast(shortTerm, [a], now, {}, plan), /enough for 7 days/);
  assert.match(ui.poolForecast({ ...shortTerm, five_hour_gap: true }, [a], now, display, plan), /enough for 7 days/);
  assert.match(display.warning, /5-hour limits/);
  const empty = { ...plan, remaining: 0, windows: { member: { ...plan.windows.member, remaining: 0, limit_at: at } },
    resets: [{at: reset, added: 0}, {at: plan.points[6].at, added: 50}] };
  assert.match(ui.weeklyPool([{...a, sample: {...a.sample, used: 100}}], now, {}, empty), new RegExp(ui.date(plan.points[6].at)));
  assert.match(ui.poolForecast({ ...pool, complete: true, empty_at: at, until: reset }, [a], now, {}, plan),
    /enough for 7 days/);
  a.weekly = { ...a.sample, used: 90 };
  assert.doesNotMatch(ui.poolForecast(pool, [a], now, {}, plan), /enough for 7 days/);
  ui.poolForecast({ ...shortTerm, five_hour_gap: true }, [a], now, display, plan);
  assert.equal(display.warning, "");
  delete a.weekly;
  assert.doesNotMatch(ui.poolForecast(pool, [a], now + 5 * 60_000, {}, plan), /enough for 7 days/);
  a.sample.reset = plan.end;
  assert.doesNotMatch(ui.poolForecast(pool, [a], now, {}, plan), /enough for 7 days/);
});

test("the last spendable bar ends at the pool gap after handover and disappears on a stale or missing plan", () => {
  const { ui, elements } = createDashboard();
  const plan = projection();
  const first = plan.points[1].at, last = plan.points[2].at;
  const a = connection("a", 5, { hostRequests: true, plan: { weight: 20 }, policy: { limit: 80 },
    weekly: { used: 70, at, reset }, forecast: { pool_key: "primary" } });
  const b = connection("b", 1, { plan: { weight: 20 }, policy: { limit: 80 },
    forecast: { pool_key: "fallback", pool_sample: { used: 50, at, reset } }, weekly_estimate: { unused: 15 } });
  const rows = [b, a];
  const pool = { accounts: 2, complete: false, estimated: 1 };
  plan.windows = {
    primary: { reset, remaining: 10, limit: 80, next_limit: 80, priority: 5, weight: 20, limit_at: first },
    fallback: { reset, remaining: 30, limit: 80, next_limit: 80, priority: 1, weight: 20, limit_at: last },
  };
  plan.gaps = [{ start: last, end: reset, unmet: 1 }];
  const render = (claude) => {
    const { plans } = ui.drawForecast({ providers: { claude: pool } }, rows, now,
      settings, 0, {}, {}, { claude });
    ui.drawTimeline(rows, now, plans);
    const lines = elements.timeline.children[0].children;
    return {
      bars: lines.filter(line => line.className === "timelineRow").map(line => line.children[1].children),
      poolRow: lines.find(line => line.className.includes("poolRow")),
      headline: elements.forecastPools.children[0].children[1].textContent,
      card: ui.quotaWindow(b, "weekly", now, 60, plans.get("claude")?.windows.fallback),
    };
  };
  const fresh = render(plan);
  assert.ok(fresh.headline.includes("estimated to run out " + ui.date(last)));
  assert.doesNotMatch(fresh.headline, /saved/);
  const poolGap = fresh.poolRow.children[1].children.find(s => s.className === "poolGap");
  assert.ok(poolGap.title.includes(ui.date(last)));
  assert.ok(fresh.card.children.at(-1).title.includes(ui.date(last)));
  assert.match(fresh.card.children[1].textContent, /saved balance/);
  for (const [i, cutoff] of [last, first].entries()) {
    const green = fresh.bars[i].find((s) => s.className === "projected");
    const red = fresh.bars[i].find((s) => s.className === "depleted");
    assert.ok(green.title.endsWith(ui.date(cutoff)));
    assert.ok(red.title.includes(ui.date(cutoff)) && red.title.endsWith(ui.date(reset)));
    assert.ok(Math.abs(parseFloat(green.style.left) + parseFloat(green.style.width) - parseFloat(red.style.left)) < 1e-8);
  }
  const noEstimate = (plan) => {
    const { bars, headline, card, poolRow } = render(plan);
    assert.equal(poolRow, undefined);
    assert.equal(bars.length, 2);
    assert.equal(elements.capacity.hidden, true);
    assert.doesNotMatch(headline, /estimated to run out|enough for/);
    assert.doesNotMatch(card.children.at(-1).textContent, /May reach|Should last until reset/);
    for (const bar of bars) {
      assert.ok(bar.some((s) => s.className === "unestimated"));
      assert.ok(bar.every((s) => s.className !== "projected"));
    }
  };
  noEstimate(undefined);
  for (const patch of [{ priority: 1 }, { weight: 5 }, { limit: 99 }, { reset: first }, { limit_at: at },
    { next_limit: 90 }, { next_limit_at: first }])
    noEstimate({ ...plan, windows: { ...plan.windows, primary: { ...plan.windows.primary, ...patch } } });
  noEstimate({ ...plan, windows: { ...plan.windows, extra: plan.windows.primary } });
  a.weekly.used = 50;
  b.forecast.pool_sample.used = 70;
  noEstimate(plan); // Same aggregate balance, different spendable windows.
});

test("capacity details stay open during polling and follow active provider filters", () => {
  const { ui, elements } = createDashboard();
  const plan = projection();
  const pool = { accounts: 1, complete: true };
  const a = connection("a", 1, { hostRequests: true, sample: { used: 80, at, reset }, forecast: { pool_key: "member" } });
  const b = { ...a, provider: "codex", hostRequests: false };
  const render = (rows) => ui.drawForecast({ providers: { claude: pool, codex: pool } }, rows, now,
    settings, 0, {}, {}, { claude: plan, codex: { ...plan, mode: "average" } });
  render([a, b]);
  const toggle = elements.capacity;
  assert.equal(toggle.hidden, false);
  ui.document.getElementById("coverageDialog").open = true;
  assert.equal(elements.capacityPlans.childElementCount, 1);
  const panel = elements.capacityPlans.children[0];
  assert.match(panel.children[0].textContent, /Claude · average usage by hour/);
  assert.equal(panel.children[1].children[0].children[1].className, "metric-warn");
  const svg = panel.children[2].children[1];
  assert.match(svg["aria-label"], /from 20% now to 0%/);
  assert.ok(svg.children.some((node) => node.class === "gap"));
  assert.ok(svg.children.some((node) => node.class === "reset"));
  assert.match(svg.children.find((node) => node.class === "balance").points, /18,93 18,0 /);
  assert.equal(panel.children.at(-2).children[2].textContent, "forecast end");
  assert.equal(panel.children.at(-2).children[4].textContent, "27% unmet");
  assert.match(panel.children.at(-1).children[0].children[2].textContent, /7% unused/);
  render([a, b]);
  assert.equal(elements.capacity, toggle);
  assert.equal(elements.coverageDialog.open, true);
  render([b]);
  assert.equal(toggle.hidden, true);
  b.hostRequests = true;
  render([b]);
  assert.match(elements.capacityPlans.children[0].children[0].textContent, /Codex · average/);
});

test("pool coverage separates providers and lists both a resolved and open-ended gap", () => {
  const { ui, elements } = createDashboard();
  const a = connection("pip", 9, { sample: { used: 100, at, reset }, forecast: { pool_key: "member" } });
  const b = connection("idle", 1, { provider: "codex", sample: { used: 20, at, reset } });
  const plan = projection();
  const next = plan.points[150].at;
  const win = plan.windows.member;
  Object.assign(win, { remaining: 0, priority: 9, limit_at: at, next_limit_at: next });
  plan.gaps = [{ start: at, end: reset }, { start: next, end: plan.end }];
  ui.drawTimeline([a, b], now, new Map([["claude", plan]]));
  const [claude, codex] = elements.timeline.children;
  const [header, pool, account, list] = claude.children;
  assert.equal(header.children[0].children[0].textContent, "Weekly quota runs out 2 times");
  assert.equal(list.children.length, 2);
  assert.equal(list.children[0].children[1].textContent, "Now → " + ui.date(reset));
  assert.equal(list.children[1].children[0].textContent, "≥18h 00m");
  assert.equal(list.children[1].children[1].textContent, ui.date(next) + " → forecast end");
  const green = row => row.children[1].children.find(s => s.className === "projected");
  assert.deepEqual(green(pool).style, green(account).style);
  assert.equal(green(codex.children[1]), undefined);
  assert.equal(codex.children[0].children[0].children[0].textContent, "No usage yet");
  assert.ok(ui.quotaWindow(a, "weekly", now, 60, win).children.at(-1).textContent.includes(ui.date(next)));
  plan.gaps = [];
  win.remaining = 20;
  delete win.limit_at;
  delete win.next_limit_at;
  ui.drawTimeline([a], now, new Map([["claude", plan]]));
  assert.equal(elements.timeline.children.length, 1);
  assert.equal(elements.timeline.children[0].children[0].children[0].children[0].textContent, "Weekly quota lasts 7 days");
  assert.equal(green(elements.timeline.children[0].children[1]).style.width, "100%");
});

test("inline coverage opens on 7 days, respects the five-hour horizon and keeps the selected range", () => {
  const { ui, elements } = createDashboard();
  const begin = +new Date(2026, 11, 19, 20, 12);
  const after = minutes => new Date(begin + minutes * 60_000).toISOString();
  const start = after(0);
  const returns = { team: 118, max: 158, weekly: 768 };
  const plan = { start, end: after(7 * 1440), windows: {}, gaps: [{ start: after(1800), end: after(2000) }] };
  const gaps = [{ start, end: after(118) }, { start: after(152), end: after(158) }];
  const short = plan.short_term = { at: start, rate: 7, unknown: 0, gaps, blocks: {}, options: { gaps } };
  short.available = {
    team: [{ start: after(118), end: after(152) }],
    max: [{ start: after(158), end: after(300) }],
  };
  const accounts = ["weekly", "max", "team"].map(id => {
    const reset = after(returns[id]);
    const row = connection(id, 1, { forecast: { pool_key: id } });
    const blocked = id === "weekly";
    row.sample = { at: start, reset: blocked ? reset : after(2400), used: blocked ? 100 : 50 };
    plan.windows[id] = { reset: row.sample.reset, remaining: 100 - row.sample.used, next_limit: 100 };
    if (!blocked) {
      row.five_hour = { at: start, reset, used: 100 };
      short.blocks[id] = { start, end: reset, confirmed: true };
    }
    return row;
  });
  const extra = connection("idle", 1, { provider: "codex" });
  const render = rows => {
    ui.drawConnections(ui.routeOrder(rows, begin), new Map(), new Map([["claude", plan]]), begin);
    return elements.accounts.children[0].children.filter(row => !row.className.includes("gapSummary"));
  };
  ui.document.getElementById("connectionOrder").value = "reset";
  ui.draw = () => render(accounts);
  const [defaultHeader] = render(accounts);
  assert.equal(elements.timelineWeek["aria-pressed"], "true");
  assert.equal(elements.timelineShort["aria-pressed"], "false");
  assert.ok(defaultHeader.children[5].children.some(tick => tick.children.map(c => c.textContent).join(" ") === "Mon 21"));
  elements.timelineShort.onclick();
  const initial = render([...accounts, extra]);
  const summary = elements.accounts.children[0].children[1];
  assert.match(summary.className, /gapSummary claude/);
  assert.equal(summary.children[0].children[1].textContent, "Now–22:10");
  assert.equal(summary.children[0].children[2].textContent, "Sat 19 · 22:44–22:50");
  assert.equal(summary.children[1].children.filter(node => node.className === "poolGap").length, 2);
  assert.equal(elements.timelineShort["aria-pressed"], "true");
  assert.deepEqual(initial.slice(1).map(row => row.dataset.id), ["team", "max", "weekly", "idle"]);
  const onBar = (row, cls) => row.children[5].children.filter(s => s.className === cls);
  assert.equal(onBar(initial[1], "projected").length, 0);
  assert.equal(onBar(initial[1], "blocked").length, 1);
  assert.equal(onBar(initial[1], "expected").length, 1);
  assert.equal(onBar(initial[4], "unestimated").length, 1);
  elements.timelineDay.onclick();
  const [header, team, max, weekly] = render(accounts);
  assert.equal(elements.timelineDay["aria-pressed"], "true");
  assert.ok(header.children[5].children.some(tick => tick.textContent === "Sun 00:00"));
  assert.match(team.children[4].textContent, /22:10/);
  assert.match(max.children[4].textContent, /22:50/);
  assert.match(weekly.children[4].textContent, /09:00/);
  const marker = onBar(team, "horizonTick")[0].style.left;
  assert.equal(onBar(team, "projected")[0].style.left, marker);
  assert.equal(onBar(max, "projected")[0].style.left, marker);
  const last = onBar(max, "expected")[0].style;
  assert.ok(Math.abs(parseFloat(last.left) + parseFloat(last.width) - parseFloat(marker)) < 1e-8);
  assert.ok(Math.abs(parseFloat(marker) - 100 * 5 / 24) < 1e-8);
  assert.equal(onBar(weekly, "resetTick")[0].style.left, onBar(weekly, "projected")[0].style.left);
  elements.timelineWeek.onclick();
  const [week, first] = render(accounts);
  assert.equal(elements.timelineWeek["aria-pressed"], "true");
  assert.ok(week.children[5].children.some(tick => tick.children.map(c => c.textContent).join(" ") === "Mon 21"));
  assert.ok(Math.abs(parseFloat(onBar(first, "horizonTick")[0].style.left) - 100 * 5 / 168) < 1e-8);
  const pool = ui.coverageGroup("claude", accounts, begin, plan).children[1].children[1];
  assert.equal(pool.children.filter(s => s.className === "poolGap").length, 1);
  assert.equal(pool.children.filter(s => s.className === "shortGap").length, 2);
  assert.deepEqual(onBar(first, "expected")[0].style, pool.children.find(s => s.className === "jointCoverage").style);
  elements.timelineDay.onclick();
  assert.equal(elements.timelineWeek["aria-pressed"], "false");
  render([]);
  assert.equal(elements.quotaTimeline.hidden, true);
});

test("the summary merges overlapping forecasts and only clips the bar to the selected range", () => {
  const after = h => new Date(now + h * 3600000).toISOString();
  const gap = (a, b) => ({ start: after(a), end: after(b) });
  const plan = { end: after(168), gaps: [gap(4, 8), gap(23, 28), gap(35, 40)], short_term: { at, rate: 1 } };
  const day = ui.coverageScale(now, Date.parse(after(24)), plan.short_term);
  const short = ui.coverageScale(now, Date.parse(after(5)), plan.short_term);
  const periods = axis => Array.from(ui.projectedGaps(plan, axis), p => [(p.start - now) / 3600000, (p.stop - now) / 3600000, p.open]);
  assert.deepEqual(periods(day), [[4, 8, false], [23, 28, false]]);
  const render = axis => ui.gapSummary("codex", plan, axis, ui.projectedGaps(plan, axis));
  const summary = render(day);
  const bars = summary.children[1].children.filter(s => s.className === "poolGap");
  assert.ok(Math.abs(parseFloat(bars[1].style.width) - 100 / 24) < 1e-8);
  assert.match(bars[1].title, /5h 00m$/);
  assert.equal(summary.children[0].children[2].children[0].textContent, "5h 00m");
  assert.match(render(ui.coverageScale(now, Date.parse(after(168)))).children[0].children.at(-1).textContent, /\+1 more/);
  plan.short_term.gaps = [gap(3, 5)];
  assert.deepEqual(periods(short), [[3, 8, false]]);
  plan.short_term.options = { gaps: [gap(1, 2), gap(4, 5)] };
  assert.deepEqual(periods(short), [[1, 2, false], [4, 8, false]]);
  plan.short_term.options = {};
  assert.deepEqual(periods(short), []);
  assert.deepEqual(periods(day), [[5, 8, false], [23, 28, false]]);
  assert.doesNotMatch(render(day).children[0].children[1].textContent, /Now/);
  plan.short_term = { at, modelNames: "Opus", gaps: [gap(0, 3)] };
  plan.gaps = [];
  assert.deepEqual(periods(short), []);
});

test("uncertain five-hour data shows stale and missing readings without green coverage", () => {
  const { ui, elements } = createDashboard();
  const plan = projection();
  const row = connection("a", 1, { forecast: { pool_key: "member" }, sample: { used: 80, reset, at } });
  plan.short_term = { at, rate: 2, unknown: 1, missing_keys: ["member"], possible_gaps: [{ start: at, end: reset }] };
  for (const stale of [false, true]) {
    if (stale) row.five_hour = { at: new Date(now - 300000).toISOString(), used: 99, reset };
    ui.drawConnections(ui.routeOrder([row], now), new Map(), new Map([["claude", plan]]), now);
    const [, summary, member] = elements.accounts.children[0].children;
    assert.equal(summary.children[1].children.filter(s => s.className === "poolGap").length, 1);
    assert.equal(summary.children[0].children[0].textContent, "Claude · Possible weekly gap");
    const segments = member.children[5].children;
    assert.ok(!segments.some(s => s.className === "jointCoverage" || s.className === "shortGap"));
    assert.ok(segments.some(s => s.className === "unestimated"));
    if (stale) assert.match(member.children[2].title, /Last known/);
    else assert.equal(member.children[2].textContent, "No reading");
  }
});

test("provider forecasts show coverage, gap times and storage fallback on the selected tab", () => {
  const claude = { complete: true, accounts: 2, estimated: 2, empty_at: at, until: reset, five_hour_gap: true };
  const codex = { complete: false, accounts: 3, estimated: 1 };
  const forecast = { storage: "unavailable", providers: { claude, codex } };
  const other = { provider: "codex", usage: { success: 1 } };
  ui.drawForecast(forecast, [{ ...account, last: { at } }, other], now);
  assert.equal(elements.forecast.hidden, false);
  const lines = elements.forecastPools.children;
  assert.equal(lines.length, 2);
  assert.match(lines[0].children[2].textContent, /5-hour limits may interrupt service now until \d{4}-\d{2}-\d{2} \d\d:\d\d/);
  assert.equal(lines[1].children[1].textContent, "Partial forecast · 1 of 3 accounts");
  assert.match(elements.forecastStorage.textContent, /storage unavailable/i);
  ui.drawForecast({ ...forecast, storage: "sqlite" }, [other], now);
  assert.equal(lines.length, 1);
  assert.equal(lines[0].children[0].textContent, "Codex pool (3 accounts)");
  assert.equal(elements.forecastStorage.hidden, true);
  ui.drawForecast(undefined, [account], now);
  assert.equal(elements.forecast.hidden, true);
});

const settings = { claude_routing: true, codex_routing: false, history_enabled: true, auto_refresh: true, routing_supported: false };
test("quota checks alone never put an unused provider in the forecast", async () => {
  const dormant = {
    id: "unused", provider: "codex", usage: { success: 0, failed: 0 }, active: {},
    sample: { used: 15, at, reset }, sample_source: "automatic", next_auto_refresh: reset,
  };
  const active = { ...account, id: "work", active: { opus: 1 } };
  const pool = { accounts: 1, complete: false, estimated: 0 };
  const forecast = { providers: { claude: pool, codex: pool } };
  const native = { id: dormant.id, success: 0, failed: 0 };
  const { ui, elements } = createDashboard(async (path) =>
    Response.json(path.endsWith("/status")
      ? { accounts: [active, dormant], forecast, settings }
      : { files: [native] }));
  vm.runInContext(`key = "fixture"; draw = () => drawForecast(snapshot.forecast, rows, Date.now(), snapshot.settings)`, ui);
  await ui.load();
  const providers = () => elements.forecastPools.children.map((line) => line.children[0].textContent);
  assert.deepEqual(providers(), ["Claude"]);
  assert.equal(vm.runInContext("rows.length", ui), 2);
  ui.drawForecast(forecast, [{ ...dormant, sample_source: "manual" }], now, { ...settings, codex_routing: true });
  assert.equal(elements.forecast.hidden, true);
  assert.equal(elements.forecastDetails.hidden, false);
  native.success = 1;
  await ui.load();
  assert.deepEqual(providers(), ["Claude", "Codex"]);
  assert.match(elements.forecastPools.children[1].children[1].textContent, /Partial forecast/);
  native.success = 0;
  native.failed = 1;
  await ui.load();
  assert.deepEqual(providers(), ["Claude", "Codex"]);
});

test("usage gaps remain visible alongside storage errors and clear on a new run", () => {
  const { ui, elements } = createDashboard();
  ui.drawForecast({ storage: "unavailable" }, [], now, settings, 12);
  assert.match(elements.forecastStorage.textContent, /unavailable.*skipped during this run: 12/);
  assert.equal(elements.forecastStorage.className, "warn");
  ui.drawForecast({ storage: "sqlite" }, [], now, settings, 0);
  assert.equal(elements.forecastStorage.hidden, true);
});

test("routing counters only appear for supported and enabled providers", () => {
  const { ui } = createDashboard();
  const counters = {
    claude: { evaluated: 12, suggested: 4, lower_priority: 2 },
    codex: { evaluated: 5, suggested: 3, lower_priority: 1 },
  };
  const active = { ...settings, routing_supported: true };
  assert.match(ui.routingHint(settings, counters), /Forecast only/);
  assert.equal(ui.routingHint(active, counters),
    "Claude · 12 routing checks · 4 recommendations · 2 for a lower priority since plugin start.");
  assert.match(ui.routingHint({ ...active, claude_routing: false }, counters), /routing is off/);
});

test("routing outcomes show only host reports and keep partial totals separate per provider", () => {
  const { ui, elements } = createDashboard();
  const active = { ...settings, routing_supported: true, binding_outcomes_supported: true };
  const counters = {
    claude: { evaluated: 12, suggested: 6, lower_priority: 2, applied: 3, superseded: 1, unbound: 1 },
    codex: { evaluated: 2, suggested: 1, lower_priority: 0, applied: 1 },
  };
  ui.drawForecast({}, [], now, active, 0, counters);
  const hint = elements.routingHint;
  assert.equal(hint.textContent,
    "Claude · 12 routing checks · 6 recommendations (2 lower priority) · Proxy reports · 3 used the plugin choice, 1 kept another assignment, 1 left unassigned since plugin start.");
  assert.match(hint.title, /delayed or missing/);
  assert.match(ui.routingHint({ ...active, binding_restore_supported: true }, {}, { claude: 2 }), /2 session assignments restored since plugin start/);
  const both = ui.routingHint({ ...active, codex_routing: true }, counters);
  assert.match(both, /\nCodex .*1 used the plugin choice, 0 kept another assignment, 0 left unassigned/);
  ui.drawForecast({}, [], now, { ...active, binding_outcomes_supported: false }, 0, counters);
  assert.doesNotMatch(hint.textContent, /used the plugin choice|kept another assignment|left unassigned/);
  assert.equal(hint.title, "");
});

test("the preferred badge explains the routing preview on the correct card without changing fill-first", () => {
  const rows = [
    connection("normal", 10, { forecast: { rank: 3 } }),
    connection("blocked", 20, { forecast: { rank: 1 }, five_hour: { used: 100, reset } }),
    connection("serving", 5, { active: { opus: 1 }, forecast: { rank: 2 } }),
    connection("other", 1, { provider: "codex", forecast: { rank: 1 }, usage: { failed: 1 } }),
  ];
  const forecast = { providers: { claude: { accounts: 3, complete: true }, codex: { accounts: 1, complete: true } } };
  let badges = ui.drawForecast(forecast, rows, now, settings).badges;
  assert.match(elements.routingHint.textContent, /Forecast only/);
  const lines = elements.forecastPools.children;
  assert.deepEqual(lines.map((line) => line.children.length), [2, 2]);
  assert.equal(lines[0].children[0].textContent, "Claude pool (3 accounts)");
  assert.equal(lines[0].children[1].textContent, "Waiting for an update · normal · no weekly quota data yet");
  assert.equal(badges.size, 1);
  assert.equal(badges.get("serving").textContent, "Preferred");
  assert.equal(badges.get("serving")["data-hint"], "New Claude sessions would prefer serving if the model is available.");
  assert.equal(ui.routeOrder(rows, now).find((r) => !r.count && !r.blocked).account.id, "normal");
  badges = ui.drawForecast(forecast, rows, now, { ...settings, routing_supported: true, codex_routing: true }).badges;
  assert.doesNotMatch(elements.routingHint.textContent, /Forecast only/);
  assert.match(badges.get("other")["data-hint"], /New Codex sessions prefer other/);
  rows[2].forecast.weekly = { at, reset };
  assert.equal(ui.drawForecast(forecast, rows, now, settings).badges.size, 0);
  assert.equal(lines[0].children.length, 2);
  ui.drawForecast(forecast, [], now, settings);
  assert.equal(elements.forecast.hidden, true);
  assert.equal(elements.forecastDetails.hidden, false);
});

async function configurationDashboard(config, routing = new Response(null, { status: 404 })) {
  const state = { config, writes: [], etag: '"version"', result: 200, routingReads: [] };
  const { ui, elements } = createDashboard(async (path, options) => {
    if (path.endsWith("/status")) {
      const status = { settings: { ...settings, ...state.config }, accounts: [] };
      await state.delay;
      return Response.json(status);
    }
    if (path.endsWith("/credentials")) return Response.json({ files: [] });
    if (path === "/v8/management/config/routing") {
      state.routingReads.push([options.method ?? "GET", options.headers.Authorization]);
      return routing;
    }
    if (path !== "/v8/management/config/plugins/configs/weekly-quota-router") throw Error(path);
    if (options.method !== "PUT") return Response.json(state.config, { headers: { ETag: state.etag } });
    state.writes.push(options.headers["If-Match"]);
    if (state.result === 200) state.config = JSON.parse(options.body);
    return new Response(null, { status: state.result });
  });
  vm.runInContext(`key = "fixture"; draw = () => drawForecast(snapshot.forecast, rows, Date.now(), snapshot.settings)`, ui);
  await ui.load();
  return { ui, elements, state };
}

test("configured grants can be revoked while stale and concurrent edits are preserved", async () => {
  const grant = { client: "Review", keep: 5, until: reset, reset };
  const policy = { limit: 80, reserve_access: grant };
  const a = connection("review", 1, { policy, fresh: false });
  const { ui, state } = await configurationDashboard({ accounts: { review: policy } });
  const revoke = ui.reserveAction(a, now);
  assert.equal(revoke.textContent, "Revoke access");
  for (const changed of [{ keep: 6 }, { client: "other" }, { reset: at }, { until: at }]) {
    state.config.accounts.review = { ...policy, reserve_access: { ...grant, ...changed } };
    await revoke.onclick();
    assert.equal(state.writes.length, 0);
  }
  state.config.accounts.review = { ...policy, reserve_access: { ...grant, reset: new Date(reset).toISOString() } };
  await revoke.onclick();
  assert.deepEqual(state.config.accounts.review, { limit: 80 });
});

test("only explicit All clients persists a shared release through the weekly reset", async () => {
  const policy = { limit: 80 };
  const a = connection("review", 1, { policy, fresh: true, sample: { used: 81, reset, at } });
  const { ui, elements, state } = await configurationDashboard({ accounts: { review: policy } });
  ui.account = a;
  vm.runInContext(`Date.now = () => ${now}; rows = [account]; snapshot.reserve_clients = ["Review"]`, ui);
  elements.accessEditor = { showModal() {}, close() {} };
  await ui.reserveAction(a, now).onclick();
  assert.deepEqual(state.writes, []);
  elements.accessClient.selectedIndex = 1;
  elements.accessClient.onchange();
  await elements.accessForm.onsubmit({ preventDefault() {} });
  assert.deepEqual(state.config.accounts.review, { limit: 80, override_until: reset });
});

test("Claude advice flags only differing host settings including implicit defaults", () => {
  const recommended = { "session-affinity": true, "session-affinity-rebind-on": "quota" };
  for (const ttl of [undefined, "1h", "60m", "3600s", "1h0m0s"])
    assert.equal(ui.routingAdvice({ ...recommended, "session-affinity-ttl": ttl }), "");
  const advice = ui.routingAdvice({ ...recommended, "session-affinity-ttl": "2h" });
  assert.match(advice, /session-affinity-ttl to 1h/);
  assert.doesNotMatch(advice, /rebind-on|session-affinity to true/);
  assert.match(ui.routingAdvice({}), /session-affinity to true.*session-affinity-rebind-on to quota/);
  assert.equal(ui.routingAdvice(null), "");
});

test("the optional routing read is scoped, authenticated, infrequent and silent on denial", async () => {
  const response = Response.json({ "session-affinity": false, "session-affinity-rebind-on": "any" });
  const { ui, elements, state } = await configurationDashboard({ claude_routing: false }, response);
  assert.equal(state.routingReads.length, 0);
  state.config.claude_routing = true;
  await ui.load();
  await ui.load();
  assert.deepEqual(state.routingReads, [["GET", "Bearer fixture"]]);
  assert.match(elements.routingAdvice.textContent, /session-affinity to true.*rebind-on to quota/);
  assert.equal(elements.routingAdvice.hidden, false);
  state.config.claude_routing = false;
  await ui.load();
  assert.equal(elements.routingAdvice.hidden, true);
  const denied = await configurationDashboard({}, new Response(null, { status: 403 }));
  await denied.ui.load();
  assert.equal(denied.elements.routingAdvice.hidden, true);
  assert.equal(denied.elements.dashboard.hidden, false);
  assert.equal(denied.elements.message?.textContent, undefined);
});

test("switches preserve other config and ignore double clicks and stale polls", async () => {
  const original = { accounts: { first: { limit: 80 } }, history_path: "history.db", future: { mode: "custom" } };
  const { ui, elements, state } = await configurationDashboard(original);
  const claude = elements.claude_routing;
  assert.equal(claude["aria-checked"], "true");
  assert.equal(elements.codex_routing["aria-checked"], "false");
  assert.equal(elements.history_enabled["aria-checked"], "true");
  assert.equal(elements.auto_refresh["aria-checked"], "true");
  assert.match(elements.refreshHint.textContent, /enabled Claude and Codex accounts/);
  assert.match(elements.refreshHint.textContent, /denies two checks in a row/);
  assert.match(elements.refreshHint.textContent, /retry after about 30 seconds/);
  let release;
  state.delay = new Promise((resolve) => { release = resolve; });
  const poll = ui.load();
  delete state.delay;
  const saving = claude.onclick();
  assert.equal(claude["aria-disabled"], "true");
  await claude.onclick();
  await saving;
  release();
  await poll;
  assert.equal(claude["aria-disabled"], "false");
  assert.equal(claude["aria-checked"], "false");
  await elements.codex_routing.onclick();
  await elements.history_enabled.onclick();
  assert.match(elements.forecastStorage.textContent, /stays in memory.*stays on disk/);
  await elements.auto_refresh.onclick();
  assert.equal(elements.auto_refresh["aria-checked"], "false");
  assert.match(elements.refreshHint.textContent, /Automatic checks are off/);
  assert.deepEqual(state.writes, Array(4).fill('"version"'));
  const updated = { ...original, claude_routing: false, codex_routing: true, history_enabled: false, auto_refresh: false };
  assert.deepEqual(state.config, updated);
  await ui.save(connection("first", 1, { policy: { limit: 80 } }), { limit: null });
  assert.deepEqual(state.config, { ...updated, accounts: {} });
});

test("stale preferences, missing ETags and rejected writes leave controls usable", async () => {
  const { elements, state } = await configurationDashboard({});
  state.config.claude_routing = false;
  await elements.claude_routing.onclick();
  assert.match(elements.message.textContent, /setting has changed/);
  assert.equal(elements.claude_routing["aria-checked"], "false");
  state.etag = "";
  await elements.claude_routing.onclick();
  assert.match(elements.message.textContent, /Missing configuration version/);
  assert.equal(state.writes.length, 0);
  state.etag = '"new"';
  state.result = 412;
  await elements.claude_routing.onclick();
  assert.match(elements.message.textContent, /Another edit/);
  assert.equal(elements.claude_routing["aria-checked"], "false");
  assert.equal(elements.claude_routing["aria-disabled"], "false");
  assert.deepEqual(state.writes, ['"new"']);
});

test("usage breakdown distinguishes measured zero counts from absent telemetry", () => {
  const usage = { success: 12, failed: 0, ttft_samples: 0, models: [],
    tracked_requests: 9, session_switches: 0, cache_read_tokens: 300, cache_creation_tokens: 120 };
  const cells = ui.usageDetails(usage).children.at(-1).children[0].children;
  assert.deepEqual(cells.map((cell) => cell.textContent), [
    "Tokens read from cache", "300", "Tokens written to cache", "120",
    "Tracked requests", "9", "Account switches", "0",
  ]);
});

test("expired logins explain a quota 401 and the host retry without guessing at other failures", async () => {
  const a = connection("work", 5, { error: "Quota service returned HTTP 401" });
  const native = { id: a.id, access_token_expires_at: at, next_refresh_after: reset };
  const { ui } = createDashboard(async (path) =>
    Response.json(path.endsWith("/status") ? { accounts: [a] } : { files: [native] }));
  vm.runInContext('key = "fixture"; draw = () => {}', ui);
  await ui.load();
  const row = vm.runInContext("rows[0]", ui);
  assert.equal(ui.quotaWarning(row, now), "Sign-in expired · HTTP 401 · retry " + ui.date(reset));
  assert.equal(ui.quotaWarning({ ...row, auto_refresh_paused: true }, now), "Sign-in expired · HTTP 401 · sign-in retry " + ui.date(reset));
  assert.match(ui.poolForecast({ complete: false, accounts: 1, estimated: 0 }, [row], now),
    /^Weekly forecast unavailable · work · Sign-in expired · HTTP 401/);
  assert.equal(ui.quotaWarning(row, now - 1), a.error);
  assert.equal(ui.quotaWarning({ ...row, requiresSignIn: true }, now), "Sign in again · HTTP 401");
  assert.equal(ui.quotaWarning({ ...row, error: "Network error" }, now), "Network error");
  assert.equal(ui.quotaWarning({ ...row, error: "" }, now), "");
});

test("an exhausted account retains its pool weight through reset even when renewal fails", () => {
  const old = new Date(now - 90 * 60_000).toISOString();
  const a = connection("work", 5, { plan: { weight: 20 }, policy: { limit: 80 }, sample: { used: 57, at, reset } });
  const empty = { at: old, reset, used: 100 };
  const b = connection("team", 10, { plan: { weight: 5 }, weekly: empty, error: "Quota service returned HTTP 401" });
  const pool = { accounts: 2, complete: false, estimated: 0 };
  assert.match(ui.poolForecast(pool, [a, b], now), /^~18.4% of weekly quota usable/);
  b.weekly = null;
  b.forecast = { pool_sample: empty };
  const display = {};
  assert.match(ui.poolForecast(pool, [a, b], now, display), /^~18.4% of weekly quota usable/);
  assert.deepEqual(Array.from(display.saved), [b]);
  b.weekly_absent_at = at;
  assert.equal(ui.weeklyPool([a, b], now), "");
  delete b.weekly_absent_at;
  b.weekly = { at: old, used: 99, reset, rejected: true };
  assert.equal(ui.weeklyPool([a, b], now), "");
  b.weekly = { ...empty, reset: at };
  assert.equal(ui.weeklyPool([a, b], now), "");
  b.weekly = { ...empty, reset: new Date(now + 7 * 86400000).toISOString() };
  assert.equal(ui.weeklyPool([a, b], now), "");
});

test("weekly fallback uses a recent saved reading only for the pool", () => {
  const members = Array.from({ length: 6 }, (_, index) =>
    connection("member-" + index, index, {
      plan: { weight: 20 },
      sample: index < 3 ? { used: 50, at, reset } : null,
      forecast: { pool_rate: 1, pool_sample: index < 3 ? null : { used: 50, at, reset } },
    }));
  const partial = { complete: false, estimated: 1, accounts: 6 };
  const display = {};
  const summary = ui.poolForecast(partial, members, now, display);
  assert.match(summary, /^~50% of weekly quota usable/);
  assert.doesNotMatch(summary, /saved/);
  assert.deepEqual(Array.from(display.saved), members.slice(3));
  assert.equal(display.tone, "metric-good");
  const a = members[5];
  assert.equal(a.sample, null);
  assert.equal(ui.freshReading(a.sample, now), false);
  a.weekly = { used: 100, at: new Date(now - 1000).toISOString(), reset, rejected: true };
  assert.match(ui.weeklyPool(members, now, display), /^~41.7% /);
  assert.equal(display.saved.length, 2);
  a.weekly = { ...a.weekly, rejected: false };
  assert.match(ui.weeklyPool(members, now, display), /^~50% /);
  assert.equal(display.saved.length, 3);
  a.weekly = null;
  a.weekly_absent_at = at;
  assert.equal(ui.weeklyPool(members, now), "");
  delete a.weekly_absent_at;
  a.forecast.pool_sample.at = new Date(now - 75 * 60000).toISOString();
  assert.match(ui.weeklyPool(members, now, display), /^~50% /);
  assert.equal(display.saved.length, 3);
  assert.equal(ui.weeklyPool(members, now + 1, display), "");
  assert.equal(display.saved.length, 0);
  assert.equal(ui.weeklyPool(members, Date.parse(reset)), "");
});

test("saved weekly balances are disclosed only in the footer and follow the visible accounts", () => {
  const { ui, elements } = createDashboard();
  const old = new Date(now - 90 * 60_000).toISOString();
  const a = connection("team", 1, { hostRequests: true, forecast: { pool_sample: { used: 100, at: old, reset } } });
  const b = connection("personal", 2, { provider: "codex", hostRequests: true,
    policy: { limit: 80 }, forecast: { pool_sample: { used: 25, at, reset } } });
  const pool = { accounts: 1, complete: false };
  const draw = (rows) => ui.drawForecast({ providers: { claude: pool, codex: pool } }, rows, now, settings);
  draw([a, b]);
  const { savedBalances, savedBalancesRows, savedBalancesTitle, forecastPools } = elements;
  assert.equal(savedBalances.hidden, false);
  assert.match(savedBalancesTitle.textContent, /2 accounts$/);
  assert.equal(savedBalancesRows.childElementCount, 2);
  assert.equal(savedBalancesRows.children[0].textContent,
    "Claude · team · Measured " + ui.date(old) + " · Exhausted until " + ui.date(reset));
  assert.equal(savedBalancesRows.children[1].textContent,
    "Codex · personal · Measured " + ui.date(at) + " · 75% left before reserves");
  for (const p of forecastPools.children) assert.doesNotMatch(p.children[1].textContent, /saved/);
  draw([a, b]);
  assert.equal(savedBalances.hidden, false);
  draw([b]);
  assert.match(savedBalancesTitle.textContent, /1 account$/);
  assert.equal(savedBalancesRows.childElementCount, 1);
  assert.match(savedBalancesRows.children[0].textContent, /Codex · personal/);
  draw([{ ...b, sample: { used: 25, at, reset } }]);
  assert.equal(savedBalances.hidden, true);
  assert.equal(savedBalancesRows.childElementCount, 0);
});

test("traffic lights distinguish spendable balance and the rate of adverse events", () => {
  assert.equal(ui.remainingTone(26), "metric-good");
  assert.equal(ui.remainingTone(25), "metric-warn");
  assert.equal(ui.remainingTone(30, 20), "metric-bad");
  assert.equal(ui.remainingTone(null), "");
  assert.equal(ui.failureTone(0, 0), "");
  assert.equal(ui.failureTone(0, 20), "metric-good");
  assert.equal(ui.failureTone(1, 21), "metric-warn");
  assert.equal(ui.failureTone(1, 20), "metric-bad");
  const row = { policy: { limit: 80 }, weekly: { used: 72, at, reset }, weekly_fresh: true };
  const tone = () => ui.quotaWindow(row, "weekly", now, 60).children[0].children[1].className;
  assert.match(tone(), /metric-bad/);
  row.override = true;
  assert.match(tone(), /metric-good/);
  row.weekly.used = 100;
  assert.match(tone(), /weeklyExhausted/);
});

test("the 5-hour headline, daily detail and enlarged strip use the same gap and clear on a newer host reading", () => {
  const { ui, elements } = createDashboard();
  const a = connection("team", 1, {
    hostRequests: true, sample: { used: 80, at, reset }, forecast: { pool_key: "member" },
    five_hour: { rejected: true, at: "2026-12-10T11:00:00Z", reset },
  });
  const plan = { ...projection(), gaps: [] };
  const gap = { start: at, end: reset };
  const pool = { accounts: 1, complete: true, five_hour_gap: true, empty_at: at, until: reset,
    short_term: { at, blocks: { member: { ...gap, confirmed: true } }, gaps: [gap], unknown: 0 } };
  const render = () => {
    const { plans } = ui.drawForecast({ providers: { claude: pool } }, [a], now, settings, 0, {}, {}, { claude: plan });
    ui.drawTimeline([a], now, plans);
    return elements.forecastPools.children[0].children;
  };
  const line = render();
  assert.equal(line[1].className, "metric-bad");
  assert.doesNotMatch(line[1].textContent, /enough for/);
  assert.equal(line[1].textContent, "5-hour limits block requests now · earliest return " + ui.date(reset));
  assert.match(line[2].textContent, /weekly quota should last 7 days/);
  const [header, bar, member, strip] = elements.timeline.children[0].children;
  assert.equal(header.children[0].children[0].textContent, "5h limits interrupt service");
  const mark = row => row.children[1].children.find(s => s.className === "shortGap");
  assert.equal(mark(bar).title, line[1].textContent);
  assert.match(mark(member).title, /5-hour limit/);
  assert.equal(mark(strip).title, line[1].textContent);
  assert.equal(mark(strip).style.width, "60%");
  assert.equal(strip.children[2].textContent, line[1].textContent);
  const svg = elements.capacityPlans.children[0].children[2].children[1];
  assert.ok(svg.children.some(s => s.class === "shortGap"));
  assert.equal(plan.gaps.length, 0);

  plan.gaps = [{ start: new Date(now + 30 * 60_000).toISOString(), end: reset, unmet: 1 }];
  const overlap = render();
  assert.equal(overlap[1].textContent, line[1].textContent);
  assert.match(overlap[2].textContent, /weekly quota may run out at current usage on/);
  assert.match(elements.timeline.children[0].children[3].textContent, /make the weekly quota last longer/);
  plan.gaps = [];

  const observed = claude({
    "anthropic-ratelimit-unified-5h-reset": seconds,
    "anthropic-ratelimit-unified-5h-utilization": "0.5",
  });
  Object.assign(a, ui.mergeQuotaWindows(a, { quota: observed }, now));
  assert.equal(a.quota_changed, true);
  assert.doesNotMatch(render()[1].textContent, /limits.*block requests/);
  assert.equal(elements.forecastPools.children[0].children[2].textContent, "Waiting for a new 5-hour quota check");
  assert.equal(mark(elements.timeline.children[0].children[1]), undefined);
  assert.equal(elements.timeline.children[0].children.length, 3);
});

test("the first interruption takes precedence and an overlapping limit survives the weekly reset", () => {
  const { ui, elements } = createDashboard();
  const after = minutes => new Date(now + minutes * 60_000).toISOString();
  const a = connection("team", 1, {
    hostRequests: true, sample: { used: 100, at, reset: after(30) }, forecast: { pool_key: "member" },
    five_hour: { used: 100, at, reset: after(120) },
  });
  const plan = projection();
  plan.windows.member.remaining = plan.remaining = 0;
  plan.windows.member.reset = plan.resets[0].at = after(30);
  plan.gaps = [{ start: at, end: after(30), unmet: 1 }];
  const pool = { accounts: 1, complete: true, five_hour_gap: true, empty_at: at, until: after(120),
    short_term: { at, blocks: { member: { start: at, end: after(120), confirmed: true } },
      gaps: [{ start: after(30), end: after(120) }] } };
  const render = () => {
    ui.drawForecast({ providers: { claude: pool } }, [a], now, settings, 0, {}, {}, { claude: plan });
    return elements.forecastPools.children[0].children;
  };
  const joined = render();
  assert.equal(joined[1].textContent, "Weekly and 5-hour limits now · earliest return " + ui.date(after(120)));
  assert.equal(joined[1].className, "metric-bad");
  a.sample.used = 80;
  plan.windows.member.remaining = plan.remaining = 20;
  plan.gaps[0].start = pool.empty_at = after(6);
  pool.until = after(30);
  pool.five_hour_gap = false;
  a.five_hour.used = 90;
  pool.short_term.blocks.member.confirmed = false;
  pool.short_term.gaps[0].start = pool.short_term.blocks.member.start = after(44);
  const separate = render();
  assert.match(separate[1].textContent, new RegExp("weekly quota may run out at current usage on " + ui.date(after(6))));
  assert.match(separate[2].textContent, new RegExp("5-hour limits may block requests from " + ui.date(after(44))));
});

test("incomplete or expired five-hour coverage never promises uninterrupted service", () => {
  const plan = { ...projection(), gaps: [] };
  const pool = { accounts: 1, complete: true, short_term: { at, unknown: 1 } };
  const a = connection("backup", 1, { sample: { used: 80, at, reset }, forecast: { pool_key: "member" } });
  const display = {};
  ui.poolForecast(pool, [a], now, display, plan);
  assert.match(display.warning, /No recent 5h usage trend/);
  assert.equal(display.tone, "metric-warn");
  const older = new Date(now - 4 * 60_000).toISOString();
  a.five_hour = { at: older, reset, used: 65 };
  pool.short_term = { at, blocks: { member: { start: plan.points[1].at, end: reset, confirmed: false } }, mixed: true };
  ui.poolForecast(pool, [a], now, display, plan);
  assert.match(display.warning, /backup · may hit the 5-hour limit at .*different plan sizes/);
  ui.poolForecast(pool, [a], now + 60_000, display, plan);
  assert.match(display.warning, /Waiting for a new/);
  assert.equal(display.capacity.short_term, undefined);
  ui.poolForecast(pool, [a], now + 300_000, display, plan);
  assert.equal(display.warning, "");
  assert.equal(display.capacity, undefined);
});

test("worker wait shows only active, fresh, scoped queue reports", () => {
  const worker_pacing = { observed_at: now / 1000, expires_at: now / 1000 + 90,
    waiting: 2, next_check: now / 1000 + 30, mode: "active" };
  const display = (selected, at = now) => ui.workerWait({ worker_pacing }, selected, at);
  assert.match(display("all"), /^2 worker starts waiting · Next check /);
  assert.equal(display("codex"), "");
  assert.equal(display("claude", now + 90000), "");
  assert.equal(display("claude", now - 1), "");
  worker_pacing.waiting = 1;
  assert.equal(display("claude", now + 30000), "1 worker start waiting · Check due");
  worker_pacing.mode = "observe";
  assert.equal(display("claude"), "");
  worker_pacing.mode = "active";
  worker_pacing.waiting = 0;
  assert.equal(display("claude"), "");
});

test("passive model holds fill missing native timers but preserve the exact host deadline", () => {
  const holds = [{ model: "opus", reason: "team_daily", retry_at: reset },
    { model: "sonnet", reason: "unknown", retry_at: reset },
    { model: "expired", reason: "model", retry_at: at }];
  const limits = native => ui.modelLimits({ ...account, cooldowns: ui.mergedCooldowns(native, holds, now) }, now);
  const passive = limits([]);
  assert.equal(passive.length, 1);
  assert.equal(passive[0].model, "opus");
  assert.ok(passive[0].daily);
  const native = [{ scope: "model", model_key: "opus", reason: "quota",
    retry_at: new Date(Date.parse(reset) + 5000).toISOString() }];
  assert.equal(limits(native)[0].retry, Date.parse(reset) + 5000);
  assert.ok(limits(native)[0].daily);
  assert.equal(native[0].daily, undefined);
});

test("weekly reserve labels match the effective limit, including a null limit from /status", () => {
  for (const [limit, override, label] of [
    [null, false], [undefined, false], [100, false], [80, true],
    [80, false, "Reserve 20%"], [0, false, "Reserve 100%"],
  ]) {
    const row = connection("max", 1, { policy: { limit }, override, sample: { used: 13, reset, at } });
    const week = ui.connectionCells(ui.routeOrder([row], now)[0], now)[3];
    assert.equal(week.children[2]?.textContent, label);
    assert.equal(week.children[0].children.length, label ? 2 : 1);
  }
});
