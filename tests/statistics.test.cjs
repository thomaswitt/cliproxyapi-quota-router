const assert = require("node:assert/strict");
const { readFileSync } = require("node:fs");
const path = require("node:path");
const { test } = require("node:test");
const vm = require("node:vm");

function setup(fetch, globals = {}) {
  const elements = {};
  function element() {
    const node = {
      children: [], dataset: {}, style: { setProperty(k, v) { this[k] = v; } },
      classList: { add(name) { node.className = [node.className, name].filter(Boolean).join(" "); } },
      focus() {},
      setAttribute(k, v) { this[k] = v; },
      removeAttribute(k) { delete this[k]; },
      append(...nodes) { this.children.push(...nodes); },
      replaceChildren(...nodes) { this.children = nodes; },
    };
    for (const create of ["createTHead", "createTBody", "createTFoot", "insertRow"]) {
      node[create] = () => {
        const child = element();
        node.append(child);
        return child;
      };
    }
    return node;
  }
  const ui = vm.createContext({
    AbortController, fetch, setTimeout, clearTimeout, setInterval() {}, localStorage: { getItem() {} },
    ...globals,
    document: { getElementById: id => elements[id] ??= element(), createElement: element },
  });
  for (const file of ["dashboard", "pricing", "statistics"])
    vm.runInContext(readFileSync(path.join(__dirname, "../web/" + file + ".js"), "utf8"), ui);
  return { ui, elements };
}

function planFixture(now) {
  const at = hours => new Date(now + hours * 3600000).toISOString();
  const start = at(0), reset = at(48);
  const accounts = [["Max 20x", 20], ["Team", 5]].map(([name, weight], i) => ({
    provider: "claude", priority: 1, hostRequests: true, id: name, plan: { name, weight },
    sample: { used: 40, at: start, reset }, policy: { limit: 80 }, forecast: { pool_key: "k" + i },
  }));
  const window = { limit: 80, next_limit: 80, priority: 1, reset, remaining: 40 };
  const plan = {
    start, end: at(168), remaining: 40, demand_per_day: 24, unmet: 80 + 1e-12,
    workweek: { demand_per_day: 120 / 7, unmet: 9, gaps: [{ start: at(39), end: at(48), unmet: 9 }] },
    gaps: [{ start: at(39), end: at(48), unmet: 9 }, { start: at(97), end: at(168), unmet: 71 }],
    windows: { k0: { ...window, weight: 20 }, k1: { ...window, weight: 5 } },
    points: [{ at: start }], resets: [{ at: reset }],
  };
  return { accounts, plan };
}

test("full backup plans cover all gaps together, with existing reserves and window-weighted history", () => {
  const { ui } = setup();
  const now = Date.now();
  const { accounts, plan } = planFixture(now);
  const history = [
    { plan: "Max 20x", weight: 20, windows: 1, total_seconds: 3600 },
    { plan: "Max 20x", weight: 20, windows: 2, total_seconds: 18000 },
    { plan: "Team", weight: 20, windows: 1, total_seconds: 7200 },
  ];
  accounts.push({ disabled: true, plan: { name: "Pro", weight: 1 } }, { policy: { limit: 0 } });
  const result = () => ui.statisticsPlans(history, accounts, plan, now).plans;
  const [max, retired, team] = result();
  assert.equal(result().length, 3);
  assert.equal(max.seconds / max.windows, 7200);
  assert.equal(max.daily.hours, 80);
  assert.equal(max.daily.extra, 1);
  assert.equal(max.workweek.hours, 112);
  assert.equal(max.workweek.extra, 1);
  assert.equal(retired.daily, undefined);
  assert.equal(retired.workweek, undefined);
  assert.equal(team.daily.hours, 20);
  assert.equal(team.daily.extra, 4);
  assert.equal(team.workweek.hours, 28);
  assert.equal(team.workweek.extra, 1);
  plan.unmet = 80.001;
  assert.equal(result()[0].daily.extra, 2);
  assert.equal(result()[2].daily.extra, 5);
  plan.workweek.unmet = 0;
  plan.workweek.gaps = [];
  assert.equal(result()[0].workweek.extra, 0);
  assert.equal(result()[0].daily.extra, 2);
  plan.unmet = 0;
  plan.gaps = [];
  assert.equal(result()[0].daily.extra, 0);
  accounts[0].weekly = { ...accounts[0].sample, used: 44 };
  assert.equal(result()[0].daily, undefined);
  assert.equal(result()[0].workweek, undefined);
});

test("a single plan uses its raw tier, and stale or unidentified pools get no sizing", () => {
  const { ui } = setup();
  const now = Date.now();
  const { accounts, plan } = planFixture(now);
  accounts.pop();
  delete plan.windows.k1;
  plan.windows.k0.weight = 1;
  const estimate = (at = now) => ui.statisticsPlans([], accounts, plan, at).plans[0];
  delete plan.workweek;
  assert.equal(estimate().daily.hours, 100);
  assert.equal(estimate().daily.extra, 1);
  assert.equal(estimate().workweek, undefined);
  assert.equal(estimate(now + 300000).daily, undefined);
  accounts[0].requiresSignIn = true;
  assert.equal(estimate().daily, undefined);
  accounts[0].requiresSignIn = false;
  accounts[0].hostRequests = false;
  assert.equal(estimate().daily, undefined);
  accounts[0].plan = { name: "Max", weight: 0 };
  assert.equal(estimate(), undefined);
});

test("sustainable pace uses each schedule's first local gap and rounds cuts up, including shortfalls under a minute", async () => {
  const { accounts, plan } = planFixture(Date.now());
  const first = new Date(Date.now() + 24 * 3600000);
  first.setHours(15, 7, 0, 0);
  plan.workweek.gaps = [{ start: first.toISOString(), end: new Date(+first + 30000).toISOString() }];
  plan.workweek.gap_free_factor = 5 / 12;
  plan.gap_free_factor = 5 / 22;
  const { ui, elements } = setup(async url => {
    const data = url.endsWith("/statistics") ? { enabled: true, available: true, usage: [], quota: [], plan_lifetimes: [] } :
      url.endsWith("/credentials") ? { files: [{ id: "Max 20x", success: 1 }] } : { accounts, capacity: { claude: plan } };
    return { ok: true, json: () => data };
  });
  const report = vm.runInContext('key = "fixture"; provider = "statistics"; usageReport', ui);
  const footer = async () => {
    await report.refresh();
    const rows = elements.statsPlanRows.children[1].children[2].children;
    return rows.map(row => row.children.map(cell => cell.textContent));
  };
  assert.deepEqual(await footer(), [
    ["Time without weekly quota", "1 gap · <0.1 h", "2 gaps · 80.0 h"],
    ["Weekly quota first runs out", ui.localDay(first) + " 15:07", ui.date(plan.gaps[0].start)],
    ["Usage the plans can support", "41.6%", "22.7%"],
    ["Usage cut needed", "58.4%", "77.3%"],
  ]);
  plan.gap_free_factor = 0;
  delete plan.workweek.gap_free_factor;
  assert.deepEqual((await footer()).slice(2), [
    ["Usage the plans can support", "—", "0%"],
    ["Usage cut needed", "—", "100%"],
  ]);
  plan.gap_free_factor = 0.0007;
  plan.workweek = { demand_per_day: 10, unmet: 0, gaps: [], gap_free_factor: 1.2489 };
  const rows = await footer();
  assert.equal(rows[1][1], "None");
  assert.deepEqual(rows.slice(2), [
    ["Usage the plans can support", "124.8%", "<0.1%"],
    ["Usage cut needed", "0%", "100%"],
  ]);
  delete plan.workweek;
  plan.gap_free_factor = 0.99999;
  assert.deepEqual((await footer()).map(row => row[1]), ["—", "—", "—", "—"]);
  assert.deepEqual((await footer()).slice(2), [
    ["Usage the plans can support", "—", "99.9%"],
    ["Usage cut needed", "—", "0.1%"],
  ]);
});

test("Statistics refreshes the same live forecast, retaining measured plan life if the live read fails", async () => {
  const { accounts, plan } = planFixture(Date.now());
  plan.unused = 0.003;
  plan.reset_first = { unmet: 0.003, unused: 0, gap_seconds: 30 };
  const history = [{ provider: "claude", plan: "Max 20x", weight: 20, windows: 1, total_seconds: 5400 }];
  let outage = false;
  let statusURL;
  const { ui, elements } = setup(async url => {
    if (url.endsWith("/statistics")) return { ok: true, json: () => ({
      enabled: true, available: true, usage: [], quota: [], plan_lifetimes: history,
      routing: [["same", 3], ["different", 1], ["native_same", 5], ["native_different", 2], ["tie", 4]]
        .map(([detail, events]) => ({ provider: "claude", kind: "reset_comparison", detail, events })),
    }) };
    if (outage) throw new Error("offline");
    if (url.includes("/status")) statusURL = url;
    const data = url.endsWith("/credentials") ? { files: [{ id: "Max 20x", success: 1 }] } :
      { accounts, capacity: { claude: plan } };
    return { ok: true, json: () => data };
  });
  const report = vm.runInContext('key = "fixture"; provider = "statistics"; usageReport', ui);
  await report.refresh();
  const rows = () => elements.statsPlanRows.children[1].children[1].children;
  assert.ok(statusURL.endsWith("/status?workweek=" + encodeURIComponent(Intl.DateTimeFormat().resolvedOptions().timeZone)));
  assert.equal(elements.statsPlans.hidden, false);
  assert.equal(elements.statsRouting.hidden, true);
  const reset = elements.statsResetRows.children;
  assert.match(reset[1].textContent, /1 of 4 plugin recommendations.*2 of 7.*4 priority ties/);
  const scenarios = reset[2].children[1].children;
  assert.equal(scenarios[0].children[1].textContent, "<0.01 pts");
  assert.deepEqual(scenarios[1].children.map(c => c.textContent), ["Earliest reset first", "0 pts", "<0.01 pts", "<1m"]);
  assert.equal(rows()[0].children[1].textContent, "1.5 h");
  assert.equal(rows()[0].children[2].textContent, "112.0 h");
  assert.equal(rows()[0].children[3].children[0].textContent, "+1");
  assert.equal(rows()[0].children[4].textContent, "80.0 h");
  assert.equal(rows()[1].children[0].textContent, "Team 5x");
  assert.equal(rows()[1].children[1].textContent, "—");
  assert.equal(rows()[1].children[3].children[0].textContent, "+1");
  assert.equal(rows()[1].children[5].children[0].textContent, "+4");
  const gaps = elements.statsPlanRows.children[1].children[2].children[0].children;
  assert.equal(gaps[1].textContent, "1 gap · 9.0 h");
  assert.equal(gaps[2].textContent, "2 gaps · 80.0 h");
  outage = true;
  await report.refresh();
  assert.equal(elements.statsContent.hidden, false);
  assert.equal(elements.statsPlanBasis.hidden, true);
  assert.equal(elements.statsResetRows.children[2].textContent, "7-day simulation unavailable.");
  assert.equal(rows()[0].children[1].textContent, "1.5 h");
  assert.equal(rows()[0].children[3].children[0].textContent, "—");
});

test("measured resets stay visible without advisor tracking or live simulation", async () => {
  let since = 0;
  const { ui, elements } = setup(async () => ({ ok: true, json: () => ({
    cache_health_since: since,
    enabled: true, available: true, usage: [], quota: [],
    quota_summary: [{ provider: "claude", account: "A", seconds: {}, resets: [
      { at: 1800000000, age_seconds: 50, unused_pct: 0 }, { at: 1800604800, age_seconds: 80, unused_pct: 8 },
    ] }],
  }) }));
  await vm.runInContext('key = "fixture"; provider = "statistics"; usageReport.refresh()', ui);
  assert.equal(elements.statsReset.hidden, false);
  const [heading, comparisons, simulation] = elements.statsResetRows.children;
  assert.equal(heading.children[1].textContent, "1 of 2 measured resets left quota unused");
  assert.equal(comparisons.textContent, "Comparisons were unavailable for this period.");
  assert.equal(simulation.textContent, "7-day simulation unavailable.");
  since = 1;
  await vm.runInContext('usageReport.refresh()', ui);
  assert.equal(elements.statsResetRows.children[1].textContent, "No decisions qualified for comparison.");
});

test("hourly and daily slots follow local days across both clock changes", () => {
  const tz = process.env.TZ;
  try {
    process.env.TZ = "Europe/Berlin";
    const { ui } = setup();
    const march = new Date(2026, 2, 29, 15);
    const october = new Date(2026, 9, 25, 16);
    assert.equal(ui.statisticsEdges("today", march).length, 24);
    assert.equal(ui.statisticsEdges("today", october).length, 26);
    assert.deepEqual(ui.statisticsEdges("yesterday", new Date(2026, 2, 30)), ui.statisticsEdges("today", march));
    const source = readFileSync(path.join(__dirname, "../web/index.html"), "utf8");
    const presets = source.match(/id="statsRange">([\s\S]*?)<\/div>/)[1];
    const dayRanges = Array.from(presets.matchAll(/value="(\d+)"/g), match => Number(match[1]));
    assert.deepEqual(dayRanges, [7, 30, 90]);
    for (const days of dayRanges) {
      const edges = ui.statisticsEdges(String(days), october);
      assert.equal(edges.length, days + 1);
      assert.equal(edges.at(-1) - edges[0], days * 86400 + 3600);
      assert.ok(edges.every(d => new Date(d * 1000).getHours() === 0));
    }
  } finally {
    if (tz === undefined) delete process.env.TZ;
    else process.env.TZ = tz;
  }
});

const base = {
  slot: 0, success: 1, failed: 0, missing_tokens: 0, provider: "claude", model: "claude-opus-5-5",
  input_tokens: 20, output_tokens: 5, cache_read_tokens: 80, cache_creation_tokens: 10,
  cache_creation_5m_tokens: 6, cache_creation_1h_tokens: 4, reasoning_tokens: 2,
  total_tokens: 115, session_switches: 1, continuations: 1, switch_cache_creation_tokens: 10,
};

test("calendar week starts on Monday, month and inclusive custom dates follow local boundaries", () => {
  const { ui } = setup();
  const now = new Date(2026, 11, 16, 11, 55);
  const start = value => new Date(value * 1000).getDate();
  assert.equal(start(ui.statisticsEdges("week", now)[0]), 14);
  assert.equal(start(ui.statisticsEdges("month", now)[0]), 1);
  assert.equal(ui.statisticsEdges("week", new Date(2026, 11, 20)).length, 8);
  const edges = ui.statisticsEdges("custom", now, "2026-12-10", "2026-12-15");
  assert.equal(edges.length, 7);
  assert.equal(start(edges.at(-1)), 16);
  assert.deepEqual(ui.statisticsEdges("custom", now, "2026-12-16", "2026-12-16"), ui.statisticsEdges("today", now));
  for (const [from, to] of [["", ""], ["2026-12-01", "2026-12-17"], ["2026-12-16", "2026-12-15"],
    ["2026-09-01", "2026-09-05"], ["2026-11-31", "2026-12-15"]])
    assert.equal(ui.statisticsEdges("custom", now, from, to).length, 0);
});

test("heatmap merges repeated local hours and preserves missing coverage", () => {
  const tz = process.env.TZ;
  try {
    process.env.TZ = "Europe/Berlin";
    const { ui } = setup();
    const edges = ui.statisticsEdges("today", new Date(2026, 9, 25));
    const attempts_5m = Array(25 * 12).fill(0);
    attempts_5m[24] = 4;
    attempts_5m[36] = 7;
    const map = ui.statisticsHeatmap({ edges, attempts_5m, coverage: [[edges[2], edges[3]]] }, edges.at(-1));
    const repeated = map[6 * 24 + 2];
    assert.equal(repeated.attempts, 11);
    assert.equal(repeated.elapsed, 7200);
    assert.equal(repeated.covered, 3600);
    assert.equal(map[0].elapsed, 0);
  } finally {
    if (tz === undefined) delete process.env.TZ;
    else process.env.TZ = tz;
  }
});

test("CSV uses UTC slot bounds and quotes multiline text and spreadsheet formulas", () => {
  const { ui } = setup();
  const usage = [{ ...base, account: ' =1+1,"x"\n@next', model: "@formula" }];
  const csv = ui.statisticsCSV({ edges: [0, 3600], usage });
  assert.ok(csv.includes('"1970-01-01T00:00:00.000Z","1970-01-01T01:00:00.000Z"'));
  assert.ok(csv.includes(`"' =1+1,""x""\n@next","'@formula"`));
  assert.ok(csv.endsWith('"115","0","","1","1"\r\n'));
});

test("filters are submitted together, provider resets narrower choices and quota stays account-wide", async () => {
  const calls = [];
  const { ui, elements } = setup(async (_url, options) => {
    calls.push(JSON.parse(options.body));
    return { ok: true, json: () => ({
      enabled: true, available: true, usage: [base], quota: [], timing: [],
      accounts: { A: "claude", B: "codex" }, models: [base.model],
      five_hour: [{ account: "A", used: 100, slot: 0, at: 1, reset: 100 }],
    }) };
  });
  const report = vm.runInContext('key = "fixture"; provider = "statistics"; usageReport', ui);
  await report.refresh();
  const pick = async (id, value) => {
    elements[id].onchange({ target: { value } });
    await new Promise(resolve => setImmediate(resolve));
  };
  await pick("statsProvider", "claude");
  assert.equal(elements.statsAccount.children.length, 2);
  await pick("statsAccount", "A");
  await pick("statsModel", base.model);
  assert.deepEqual(calls.at(-1), { edges: calls[0].edges, provider: "claude", account: "A", model: base.model });
  assert.match(elements.statsFootnote.textContent, /all models/);
  assert.equal(elements.statsFiveHourRows.children[0].children[2].className, "metric-warn");
  assert.equal(elements.statsExport.disabled, false);
  await pick("statsProvider", "codex");
  assert.equal(calls.at(-1).account, "");
  assert.equal(calls.at(-1).model, "");
  report.close();
  assert.equal(elements.statsExport.disabled, true);
});

test("model and account totals preserve raw totals, cache categories and pricing coverage", () => {
  const { ui } = setup();
  const sum = ui.usageTotals([
    base,
    { ...base, provider: "codex", model: "gpt-6.2-astra", input_tokens: 110 },
    { ...base, model: "unpriced", success: 1, failed: 1, missing_tokens: 1 },
  ]);
  assert.equal(sum.total, 345);
  assert.equal(sum.input, 60);
  assert.equal(sum.read, 240);
  assert.equal(sum.write, 30);
  assert.equal(sum.attempts, 4);
  assert.equal(sum.priced, 2);
  assert.equal(sum.pricedTokens, 230);
  assert.equal(sum.unknown, 1);
  assert.equal(sum.missing, 1);
  assert.equal(sum.switchWrites, 30);
  assert.equal(sum.cost, (80 + 100 + 16 + 30 + 32) / 1e6 + (160 + 200 + 32 + 60 + 80) / 1e6);
  const mixed = ui.usageTotals([{ ...base, success: 2, total_tokens: 120, unitemized: 1 }]);
  assert.equal(mixed.priced, 1);
  assert.equal(mixed.pricedTokens, 115);
  assert.equal(mixed.missing, 1);
  assert.equal(mixed.total, 120);
});

test("usage gaps differ from idle and future hours, allowing for the writer heartbeat", () => {
  const { ui } = setup();
  const coverage = ui.statisticsCoverage([0, 3600, 7200, 10800, 14400, 18000],
    [[0, 3000], [3500, 3600], [7200, 12600]], 12625);
  assert.deepEqual([...coverage], ["partial", "missing", "full", "full", "future"]);
});

test("a timeout releases the pending statistics read for the next refresh", async () => {
  let expires;
  const { ui, elements } = setup((_url, options) => new Promise((_resolve, reject) => {
    options.signal.addEventListener("abort", () => reject(new Error("aborted")));
  }));
  ui.setTimeout = fn => { expires = fn; };
  const report = vm.runInContext('key = "fixture"; provider = "statistics"; usageReport', ui);
  const read = report.refresh();
  expires();
  await read;
  assert.match(elements.statsNotice.textContent, /timed out/);
  assert.equal(elements.statisticsPanel["aria-busy"], undefined);
});

test("P95 uses merged bin counts with a 20-sample minimum", () => {
  const { ui } = setup();
  const timing = [{ bin: 16, ttft: 19, latency: 18 }, { bin: 64, ttft: 0, latency: 2 }];
  assert.equal(ui.usagePercentile(timing, "ttft").ms, null);
  assert.equal(ui.usagePercentile(timing, "latency").ms, 16);
  timing[1].ttft = 1;
  assert.equal(ui.usagePercentile(timing, "ttft").ms, 2);
});

test("statistics only load on demand and a stale response cannot replace a newer range", async () => {
  const calls = [];
  const { ui, elements } = setup((url, options) => new Promise(resolve => {
    calls.push({ url, options, finish: data => resolve({ ok: true, json: () => data }) });
  }));
  const report = vm.runInContext('key = "fixture"; usageReport', ui);
  await report.refresh();
  assert.equal(calls.length, 0);
  vm.runInContext('provider = "statistics"', ui);
  const old = report.refresh();
  const current = report.refresh();
  assert.equal(calls[0].options.signal.aborted, true);
  assert.equal(calls[1].url, "/v0/management/plugins/weekly-quota-router/statistics");
  assert.equal(calls[1].options.method, "POST");
  assert.ok(JSON.parse(calls[1].options.body).edges.length >= 24);
  const empty = { usage: [], quota: [], timing: [], enabled: false, available: true };
  calls[1].finish(empty);
  await current;
  calls[0].finish({ ...empty, enabled: true });
  await old;
  assert.match(elements.statsNotice.textContent, /paused/);
  assert.equal(elements.statsUsage.hidden, true);
  assert.equal(elements.statsQuota.hidden, true);
  assert.equal(elements.statsEvents.hidden, true);
  assert.equal(elements.statsBindings.hidden, true);
  assert.equal(elements.statisticsPanel["aria-busy"], undefined);
  const last = report.refresh();
  report.close();
  assert.equal(calls[2].options.signal.aborted, true);
  calls[2].finish(empty);
  await last;
  assert.equal(elements.statsContent.hidden, true);
});

test("saved bindings stay visible without usage and distinguish unsupported restores from zero", async () => {
  const now = new Date(2026, 11, 16, 11, 24).getTime() / 1000;
  const data = {
    usage: [], quota: [], timing: [], enabled: false, available: true, restore_supported: true,
    bindings: [
      { account: "A", saved: 5, restored: 2, last_used: now },
      { account: "B", saved: 7, restored: 0, last_used: now - 60 },
    ],
  };
  const { ui, elements } = setup(async () => ({ ok: true, json: () => data }));
  const report = vm.runInContext('key = "fixture"; provider = "statistics"; usageReport', ui);
  await report.refresh();
  assert.match(elements.statsNotice.textContent, /paused/);
  assert.equal(elements.statsUsage.hidden, true);
  assert.equal(elements.statsBindings.hidden, false);
  const row = (section, index) => elements.statsBindingRows.children[0].children[section]
    .children[index].children.map(cell => cell.textContent);
  assert.deepEqual(row(1, 1), ["B", "7", "0", "2026-12-16 11:23"]);
  assert.deepEqual(row(2, 0), ["Total", "12", "2", "2026-12-16 11:24"]);
  data.restore_supported = false;
  await report.refresh();
  assert.equal(row(1, 0)[2], "—");
  assert.equal(row(2, 0)[2], "—");
  data.bindings = [];
  await report.refresh();
  assert.equal(elements.statsBindingRows.children.length, 0);
  assert.match(elements.statsBindingNote.textContent, /No account choices saved/);
});

test("binding events combine accounts by slot and preserve earlier restores across an upgrade", async () => {
  const data = {
    usage: [], quota: [], timing: [], enabled: true, available: true,
    restores: [{ slot: 0, restored: 2 }, { slot: 0, restored: 3 }, { slot: 1, restored: 1 }],
    restore_since: Math.floor(new Date().setHours(13, 0, 0, 0) / 1000),
  };
  const { ui, elements } = setup(async () => ({ ok: true, json: () => data }));
  const report = vm.runInContext('key = "fixture"; provider = "statistics"; usageReport', ui);
  await report.refresh();
  assert.equal(elements.statsEvents.hidden, false);
  assert.match(elements.statsEventNote.textContent, /may be incomplete/);
  const totals = () => elements.statsEventLegend.children.map(item => item.children[0].textContent);
  assert.deepEqual(totals(), ["6", "0"]);
  const columns = () => elements.statsEventPlot.children[1].children;
  assert.match(columns()[0]["aria-label"], /Restored choices · 5/);
  assert.equal(columns()[0]["aria-label"], columns()[0]["data-hint"]);
  assert.equal(columns()[0].tabIndex, 0);
  const btn = { value: "7", getAttribute() {} };
  elements.statsRange.onclick({ target: { closest: () => btn } });
  await new Promise(resolve => setImmediate(resolve));
  assert.equal(columns().length, 7);
  assert.equal(elements.statsEventTitle.textContent, "Account restores and switches by day");
  data.usage = [{ ...base, failed: 1 }, { ...base, success: 2, failed: 2, session_switches: 2, continuations: 2 }];
  data.quota = [{ account: "A", slot: 0, used: 100, at: data.restore_since, reset: data.restore_since + 3600 }];
  await report.refresh();
  assert.doesNotMatch(elements.statsNotice.textContent, /Could not load/);
  assert.match(columns()[0]["aria-label"], /Account switches · 3/);
  assert.deepEqual(totals(), ["6", "3"]);
  assert.equal(elements.statsTotals.children[1].children[2].className, "metric-bad");
  assert.equal(elements.statsQuotaRows.children[0].children[2].className, "metric-bad");
  data.usage = [{ ...base, session_switches: 0 }];
  data.restores = [];
  data.restore_since = 0;
  await report.refresh();
  assert.deepEqual(totals(), ["—", "0"]);
  assert.match(elements.statsEventPlot.children[0].textContent, /No restores or account switches/);
});

test("final proxy outcomes include recovered requests once and exclude cancellations and unknowns from the error rate", async () => {
  const data = {
    enabled: true, available: true, usage: [{ ...base, failed: 97 }], quota: [], timing: [],
    request_outcome_since: Math.floor(new Date().setHours(13, 0, 0, 0) / 1000),
    routing: [
      ["succeeded", 900], ["succeeded_after_gate", 50], ["weekly_reserve_429", 10], ["weekly_reserve_429", 5],
      ["weekly_exhausted_429", 10], ["quota_unknown_503", 5], ["other_429", 10], ["other_503", 5],
      ["rejected", 2], ["failed", 3], ["canceled", 8], ["unknown", 4],
    ].map(([detail, events]) => ({ kind: "request_outcome", detail, provider: "claude", events })),
  };
  data.routing.push({ provider: "codex", kind: "request_outcome", detail: "canceled", events: 3 });
  const { ui, elements } = setup(async () => ({ ok: true, json: () => data }));
  const report = vm.runInContext('key = "fixture"; provider = "statistics"; usageReport', ui);
  await report.refresh();
  assert.equal(elements.statsRequests.hidden, false);
  assert.match(renderedText(elements.statsOutcomeSummary), /50 requests failed 15 blocked by the weekly reserve/);
  assert.equal(elements.statsRouting.hidden, true);
  assert.equal(elements.statsRecovery.hidden, true);
  assert.match(elements.statsRequestNote.textContent, /Tracking since/);
  const [table, claude] = elements.statsRequestRows.children;
  assert.equal(table["aria-labelledby"], "statsRequestTitle");
  const rows = table.children[1].children;
  assert.deepEqual(rows[0].children.map(c => c.textContent), ["Claude", "1,012", "950", "50", "5%", "8", "4"]);
  assert.equal(rows[0].children[4].className, "metric-bad");
  assert.equal(rows[0].children[4]["data-label"], "Failure rate");
  assert.deepEqual(rows[1].children.map(c => c.textContent), ["Codex", "3", "0", "0", "—", "3", "0"]);
  assert.match(claude.textContent, /15 blocked by the weekly reserve.*10 blocked because weekly quota ran out.*5 blocked because quota could not be checked/);
  assert.match(claude.textContent, /10 hit another rate limit \(429\).*5 failed because the service was unavailable \(503\).*2 rejected for other reasons.*3 failed for other reasons.*50 succeeded after a quota block/);
  assert.equal(elements.statsTotals.children[1].children[0].textContent, "Provider attempts");
  assert.equal(elements.statsTotals.children[1].children[2].textContent, "97 failed");
});

test("final proxy outcomes remain visible with only rejections and distinguish empty, partial and legacy history", async () => {
  const data = {
    enabled: true, available: true, usage: [], quota: [], timing: [], request_outcome_since: 1,
    routing: [{ provider: "claude", kind: "request_outcome", detail: "weekly_reserve_429", events: 1 }],
  };
  const { ui, elements } = setup(async () => ({ ok: true, json: () => data }));
  const report = vm.runInContext('key = "fixture"; provider = "statistics"; usageReport', ui);
  await report.refresh();
  assert.equal(elements.statsUsage.hidden, true);
  assert.equal(elements.statsRequestRows.hidden, false);
  assert.match(renderedText(elements.statsOutcomeSummary), /1 request failed 1 blocked by the weekly reserve/);
  assert.match(elements.statsNotice.textContent, /No provider attempts/);
  assert.match(elements.statsRequestNote.textContent, /part of this period/);
  const row = () => elements.statsRequestRows.children[0].children[1].children[0].children;
  assert.deepEqual(row().map(c => c.textContent), ["Claude", "1", "0", "1", "100%", "0", "0"]);
  data.routing.push({ provider: "claude", kind: "request_outcome", detail: "succeeded", events: 100000 });
  await report.refresh();
  assert.equal(row()[4].textContent, "<0.01%");
  assert.equal(row()[4].className, "metric-warn");
  data.coverage = [[1, 4102444800]];
  await report.refresh();
  assert.equal(elements.statsRequestNote.textContent, "");
  data.request_outcome_partial = true;
  await report.refresh();
  assert.match(elements.statsRequestNote.textContent, /part of this period/);
  data.routing = [];
  await report.refresh();
  assert.equal(elements.statsRequestRows.hidden, true);
  assert.equal(elements.statsRequestRows.children.length, 0);
  assert.match(elements.statsRequestNote.textContent, /No requests recorded/);
  delete data.request_outcome_since;
  await report.refresh();
  assert.match(elements.statsRequestNote.textContent, /unavailable/);
});

test("recovery counts completed waits separately from retries, coverage and reset exclusions", async () => {
  const data = {
    enabled: true, available: true, usage: [], quota: [], timing: [],
    routing: [
      ["quota_wait", "succeeded", 5], ["quota_wait", "fallback_succeeded", 2], ["quota_wait", "rejected", 1],
      ["retry_success", "rate_limit", 2], ["retry_success", "rate_limit", 1],
      ["five_hour_reading", "measured", 4], ["five_hour_reading", "absent", 2], ["five_hour_reading", "unknown", 3],
      ["reserve_reading", "under_5m", 2], ["reserve_reading", "missing", 1], ["reserve_reading", "at_least_1h", 1],
      ["reset_excluded", "only_one", 8], ["reset_excluded", "weekly_stale", 3],
    ].map(([kind, detail, events]) => ({ kind, detail, provider: "claude", events })),
  };
  data.routing.push({ provider: "codex", kind: "five_hour_reading", detail: "absent", events: 1 });
  const { ui, elements } = setup(async () => ({ ok: true, json: () => data }));
  const report = vm.runInContext('key = "fixture"; provider = "statistics"; usageReport', ui);
  await report.refresh();
  assert.equal(elements.statsRouting.hidden, true);
  assert.equal(elements.statsRecovery.hidden, false);
  const [table, claude] = elements.statsRecoveryRows.children;
  const rows = table.children[1].children.map(row => row.children.map(cell => cell.textContent));
  assert.deepEqual(rows[0], ["Claude", "5 of 8", "2 of 8", "3", "3 of 9", "2 of 4"]);
  assert.deepEqual(rows[1], ["Codex", "—", "—", "0", "0 of 1", "—"]);
  assert.match(claude.textContent, /rejected 1.*rate limit 3.*no window reported 2.*≥1 hour 1.*missing 1/);
  for (const [detail, events] of [["measured", 4], ["stale", 2], ["invalid", 3], ["missing", 5], ["unknown", 1]])
    data.routing.push({ provider: "claude", account: "A", kind: "five_hour_reading", detail, events });
  data.routing.push({ provider: "claude", account: "B", kind: "five_hour_reading", detail: "absent", events: 3 });
  await report.refresh();
  assert.equal(elements.statsFiveChecks.hidden, false);
  assert.match(renderedText(elements.statsFiveCheckRows), /A 4 0 2 5 3 1 B 0 3 0 0 0 0/);
  assert.match(renderedText(elements.statsRecoveryRows), /14 of 27/);
  assert.match(elements.statsResetRows.children[2].textContent, /8 only one account available.*3 outdated weekly/);
  data.routing = [];
  await report.refresh();
  assert.equal(elements.statsRecovery.hidden, true);
  assert.equal(elements.statsFiveChecks.hidden, true);
  assert.equal(elements.statsReset.hidden, true);
});

test("routing summaries keep reports, successful returns and failures separate", async () => {
  const data = {
    enabled: true, available: true, usage: [], quota: [], timing: [],
    routing: [
      { kind: "evaluation", detail: "lower_priority", provider: "claude", events: 3 },
      { kind: "outcome", detail: "applied", provider: "claude", events: 2 },
      { kind: "return", detail: "same_account", provider: "claude", events: 1 },
      { kind: "return", detail: "changed", provider: "claude", events: 2 },
    ],
  };
  const { ui, elements } = setup(async () => ({ ok: true, json: () => data }));
  const report = vm.runInContext('key = "fixture"; provider = "statistics"; usageReport', ui);
  await report.refresh();
  assert.equal(elements.statsRouting.hidden, false);
  assert.match(elements.statsRouteSummary.textContent, /3 plugin recommendations · Proxy used the plugin choice in 2 of 2 reports · 1 of 3 session returns/);
  assert.match(renderedText(elements.statsRouteRows), /Plugin review Recommended lower priority.*Proxy decision Used plugin choice/);
  assert.match(renderedText(elements.statsRouteRows), /Session resumed Same account.*Session resumed Different account/);
  data.outcome_coverage = "partial";
  await report.refresh();
  assert.match(elements.statsRouteNote.textContent, /only part/);
  data.outcome_coverage = "unavailable";
  data.routing = data.routing.filter(row => row.kind !== "outcome");
  await report.refresh();
  assert.match(elements.statsRouteNote.textContent, /could not report/);
  assert.doesNotMatch(elements.statsRouteSummary.textContent, /Proxy used the plugin choice in 0/);
  data.routing = [];
  await report.refresh();
  assert.equal(elements.statsRouting.hidden, true);
});

test("availability separates brief limits, missing coverage and measured reset balances", async () => {
  const data = {
    enabled: true, available: true, usage: [], quota: [], timing: [],
    quota_summary: [{account: "A", seconds: {available: 7200, weekly: 40},
      resets: [{at: 1797412800, unused_pct: 12, age_seconds: 900}]}],
  };
  const { ui, elements } = setup(async () => ({ ok: true, json: () => data }));
  const report = vm.runInContext('key = "fixture"; provider = "statistics"; usageReport', ui);
  await report.refresh();
  assert.equal(elements.statsAvailability.hidden, false);
  const cells = elements.statsAvailabilityRows.children[0].children[1].children[0].children;
  assert.deepEqual(cells.slice(0, 4).map(n => n.textContent), ["A", "2h", "—", "<1m"]);
  assert.match(cells.at(-1).children[0].textContent, /12%/);
  assert.match(cells.at(-1).children[0].title, /15 min/);
  data.quota_summary = [];
  await report.refresh();
  assert.equal(elements.statsAvailability.hidden, true);
});

test("pool accuracy shows only measured horizons and hides unavailable history", async () => {
  const data = {
    enabled: true, available: true, usage: [], quota: [], timing: [],
    pool_history: [{ provider:"claude", at:1797412800, remaining:70 }],
    forecast_scores: [{ provider:"claude", hours:6, mae:1.55, bias:-0.8, samples:12 }],
  };
  const { ui, elements } = setup(async () => ({ ok: true, json: () => data }));
  const report = vm.runInContext('key = "fixture"; provider = "statistics"; usageReport', ui);
  await report.refresh();
  assert.equal(elements.statsForecast.hidden, false);
  assert.match(elements.statsForecastRows.children[0].children[1].textContent, /6h · 1.6 pts .*12/);
  assert.equal(elements.statsAdaptive.hidden, true);
  assert.equal(elements.statsForecastRows.children[0].children.length, 3);
  data.pool_history = [];
  await report.refresh();
  assert.equal(elements.statsForecast.hidden, true);
});

test("first weekly gap accuracy separates warning time, timing error and incomplete duration", async () => {
  const start = 1797412800, warning = start - 5400;
  const data = {
    enabled: true, available: true, usage: [], quota: [], pool_history: [],
    outage_scores: [{
      provider: "claude", warned: 1, missed: 1, false_alarms: 1, optimistic: 1, pessimistic: 0,
      mae_seconds: 1800, lead_seconds: 5400, recent: [
        { warning, projected: start + 1800, gap_end: start + 7200, start, through: start + 3600 },
        { start, through: start + 30, recovered: true },
        { warning, projected: start },
      ],
    }],
  };
  const { ui, elements } = setup(async () => ({ ok: true, json: () => data }));
  const report = vm.runInContext('key = "fixture"; provider = "statistics"; usageReport', ui);
  await report.refresh();
  assert.equal(elements.statsForecast.hidden, false);
  const detail = elements.statsForecastRows.children[0].children.at(-1);
  const [summary, accuracy, scroll] = detail.children;
  assert.match(summary.children[0].textContent, /30m mean timing error · 1h 30m mean warning/);
  assert.equal(summary.children[2].className, "metric-bad");
  assert.match(accuracy.textContent, /1 too optimistic/);
  const rows = scroll.children[0].children[1].children;
  assert.deepEqual(rows[0].children.map(c => c.textContent), [
    "30m late", ui.date(warning * 1000), ui.date((start + 1800) * 1000), ui.date(start * 1000), "1h 30m", "1h 30m", "≥ 1h",
  ]);
  assert.equal(rows[1].children[0].textContent, "Missed");
  assert.equal(rows[1].children.at(-1).textContent, "<1m");
  assert.equal(rows[2].children[0].textContent, "False alarm");
  assert.equal(rows[2].children.at(-1).textContent, "—");
  assert.equal(rows[0].children[3]["data-label"], "Observed start");
  assert.equal(detail.open, undefined);
  await report.refresh();
  assert.equal(elements.statsForecastRows.children[0].children.at(-1).open, undefined);
  data.outage_scores = null;
  await report.refresh();
  assert.equal(elements.statsForecast.hidden, true);
});

test("adaptive scores distinguish full fallback, waiting for pairs and missing history", async () => {
  const sample = { provider: "claude", at: 1797412800, remaining: 70, adaptive_coverage: 0 };
  const data = { enabled: true, available: true, usage: [], quota: [], pool_history: [sample], adaptive_scores: null };
  const { ui, elements } = setup(async () => ({ ok: true, json: () => data }));
  const report = vm.runInContext('key = "fixture"; provider = "statistics"; usageReport', ui);
  const summary = () => elements.statsForecastRows.children[0].children;
  await report.refresh();
  assert.equal(elements.statsAdaptive.hidden, false);
  assert.match(summary()[2].textContent, /24h test share 0% \(live forecast only\)/);
  assert.match(summary()[3].textContent, /Waiting for both forecasts/);
  assert.equal(elements.statsAdaptiveRows.children.length, 0);

  const pair = { provider: "claude", hours: 6, samples: 1, baseline_mae: 0, candidate_mae: 0,
    baseline_bias: 0, candidate_bias: 0, coverage: 0, first_at: 1797391200, last_at: 1797391200 };
  data.adaptive_scores = ["all", "weekday"].map(period => ({ ...pair, period }));
  delete sample.adaptive_coverage;
  await report.refresh();
  assert.doesNotMatch(summary()[2].textContent, /test share/);
  assert.match(summary()[3].textContent, /6h 0 → 0 pts \(n=1 · live forecast only\)/);
  const rows = elements.statsAdaptiveRows.children[0].children[1].children;
  assert.deepEqual(rows[1].children.map(c => c.textContent),
    ["Weekdays", "6h", "1", "0% (live forecast only)", "0 → 0", "0 → 0", ui.date(1797391200000)]);
  assert.deepEqual(rows[2].children.map(c => c.textContent), ["Weekends", "No matching forecasts"]);
  data.adaptive_scores = [];
  await report.refresh();
  assert.equal(elements.statsAdaptive.hidden, true);
  assert.equal(elements.statsAdaptiveRows.children.length, 0);
});

test("adaptive comparison uses matched errors by provider, UTC origin group and horizon with local timestamps", async () => {
  const friday = Date.parse("2026-12-18T23:30:00Z") / 1000, saturday = friday + 3600;
  const score = { provider: "claude", period: "all", samples: 2, baseline_mae: 1.7, candidate_mae: 1.3,
    baseline_bias: -0.5, candidate_bias: 0.6, coverage: 0.75, first_at: friday, last_at: saturday };
  const data = {
    enabled: true, available: true, usage: [], quota: [],
    pool_history: [{ provider: "claude", at: saturday + 86400, remaining: 70, adaptive_coverage: 0.625 },
      { provider: "codex", at: saturday + 86400, remaining: 10 }],
    forecast_scores: [{ provider: "claude", hours: 6, samples: 40, mae: 3.1, bias: 0 }],
    adaptive_scores: [
      ...[6, 12, 24].flatMap(hours => [
        { ...score, hours },
        { ...score, hours, period: "weekday", samples: 1, last_at: friday, coverage: 0.5 },
        { ...score, hours, period: "weekend", samples: 1, first_at: saturday, coverage: 1 },
      ]),
      { ...score, hours: 24, provider: "codex", baseline_mae: 0.0025, candidate_mae: 0 },
    ],
  };
  const { ui, elements } = setup(async () => ({ ok: true, json: () => data }));
  await vm.runInContext('key = "fixture"; provider = "statistics"; usageReport.refresh()', ui);
  const [claude, codex] = elements.statsForecastRows.children;
  assert.match(claude.children[1].textContent, /6h · 3.1 pts .*40/);
  assert.match(claude.children[2].textContent, /24h test share 62.5%/);
  assert.match(claude.children[3].textContent, /6h 1.7 → 1.3 pts \(n=2\).*12h.*24h/);
  assert.match(codex.children[3].textContent, /24h 0.0025 → 0 pts/);
  const [table, other] = elements.statsAdaptiveRows.children;
  assert.match(other["aria-label"], /Codex/);
  const rows = table.children[1].children.map(row => row.children.map(cell => cell.textContent));
  assert.equal(rows.length, 9);
  assert.deepEqual(rows[0], ["All", "6h", "2", "75%", "1.7 → 1.3", "-0.5 → +0.6",
    ui.date(friday * 1000) + " – " + ui.date(saturday * 1000)]);
  assert.deepEqual(rows[3].slice(0, 4), ["Weekdays", "6h", "1", "50%"]);
  assert.deepEqual(rows[8].slice(0, 4), ["Weekends", "24h", "1", "100%"]);
  assert.equal(rows[8].at(-1), ui.date(saturday * 1000));
});

test("Claude cache health compares matched pause groups and separates no data from measured zero", async () => {
  const data = {
    enabled: true, available: true, usage: [base], quota: [], timing: [],
    cache_health_since: Math.floor(new Date().setHours(13, 0, 0, 0) / 1000),
    cache_health: [
      { idle: true, switched: true, eligible: 3, large: 1, written_tokens: 1200, large_tokens: 900 },
      { idle: false, switched: false, eligible: 7, large: 0, written_tokens: 120, large_tokens: 0 },
      { idle: true, switched: false, eligible: 45000, large: 1, written_tokens: 3000, large_tokens: 500 },
    ],
  };
  const { ui, elements } = setup(async () => ({ ok: true, json: () => data }));
  const report = vm.runInContext('key = "fixture"; provider = "statistics"; usageReport', ui);
  await report.refresh();
  assert.equal(elements.statsCacheHealth.hidden, false);
  assert.equal(elements.statsCacheTTL.hidden, true);
  assert.match(elements.statsCacheNote.textContent, /Tracking started/);
  const table = elements.statsCacheRows.children[0];
  assert.equal(table["aria-labelledby"], "statsCacheTitle");
  const row = i => table.children[1].children[i].children.map(c => c.textContent);
  assert.deepEqual(row(0), ["Under 5 min · Same account", "7", "0", "0", "120", "0"]);
  assert.deepEqual(row(1), ["Under 5 min · Switched", "No comparable follow-ups"]);
  assert.equal(row(2)[3], "<0.01");
  assert.deepEqual(row(3), ["5 to <60 min · Switched", "3", "1", "33.33", "1,200", "900"]);
  data.cache_health = [];
  await report.refresh();
  assert.equal(elements.statsCacheRows.children.length, 0);
  assert.match(elements.statsCacheNote.textContent, /No comparable Claude/);
  delete data.cache_health_since;
  await report.refresh();
  assert.match(elements.statsCacheNote.textContent, /unavailable/);
  data.usage = [{ ...base, provider: "codex" }];
  await report.refresh();
  assert.equal(elements.statsCacheHealth.hidden, true);
});

test("cache TTL reports gap share and possible expiry without treating 5m as a problem", async () => {
  const child = { child: true, eligible: 10, large: 1, large_tokens: 50000, short_tokens: 50000, long_tokens: 0,
    previous_ttl: "5m", evidence: "possible_expiry", idle: true };
  const data = {
    enabled: true, available: true, usage: [base], quota: [], timing: [], cache_health_since: 1,
    cache_health: [{ idle: true, switched: false, eligible: 24, large: 3, written_tokens: 120000, large_tokens: 120000 }],
    cache_contexts: [
      { ...child, model: "opus" }, { ...child, model: "sonnet" },
      { ...child, child: false, eligible: 4, model: "opus", short_tokens: 5000, long_tokens: 15000, large_tokens: 20000 },
    ],
  };
  const { ui, elements } = setup(async () => ({ ok: true, json: () => data }));
  const report = vm.runInContext('key = "fixture"; provider = "statistics"; usageReport', ui);
  await report.refresh();
  const panel = elements.statsCacheTTL;
  assert.equal(panel.hidden, false);
  const rows = () => panel.children[0].children[1].children.map(row => row.children.map(cell => cell.textContent));
  assert.deepEqual(rows()[0], ["Subagent or fork", "20", "100,000", "—", "0%", "20 · 100%", "2 · 100,000 tokens"]);
  assert.deepEqual(rows()[1], ["No parent session reported", "4", "5,000", "15,000", "75%", "4 · 100%", "1 · 20,000 tokens"]);
  assert.equal(panel.children.some(c => c.className === "metric-warn"), false);
  assert.match(panel.children[1].textContent, /Only follow-ups count.*subagent or fork.*known cache lifetime/);
  const sample = data.cache_contexts[0];
  Object.assign(sample, { evidence: "same_account", idle: false, long_tokens: 1 });
  await report.refresh();
  assert.deepEqual(rows()[0].slice(4), ["<0.01%", "10 · 50%", "1 · 50,000 tokens"]);
  data.cache_contexts = [{ ...child, evidence: "overlap", idle: false, short_tokens: 0 }];
  await report.refresh();
  assert.deepEqual(rows()[0], ["Subagent or fork", "10", "—", "—", "—", "0 · 0%", "0"]);
  assert.deepEqual(rows()[1], ["No parent session reported", "No comparable follow-ups"]);
  delete data.cache_contexts;
  await report.refresh();
  assert.equal(panel.hidden, true);
});

test("Claude write context separates parent links, prior TTL and the current write split", async () => {
  const now = Math.floor(Date.now() / 1000);
  const data = {
    enabled: true, available: true, usage: [base], quota: [], timing: [],
    cache_health_since: now - 3600, cache_context_since: now,
    cache_health: [{ idle: true, switched: false, eligible: 12, large: 3, written_tokens: 3000, large_tokens: 2500 }],
    cache_contexts: [
      { idle: true, model: "opus", child: true, previous_ttl: "5m", evidence: "possible_expiry",
        eligible: 8, large: 2, large_tokens: 2000, short_tokens: 100, long_tokens: 2200 },
      { idle: false, model: "sonnet", child: false, previous_ttl: "mixed", evidence: "previous_auth_failure",
        eligible: 1, large: 1, large_tokens: 500, short_tokens: 0, long_tokens: 0 },
      { idle: false, model: "opus", child: false, previous_ttl: "unknown", evidence: "unknown",
        eligible: 3, large: 0, large_tokens: 0, short_tokens: 0, long_tokens: 0 },
    ],
  };
  const { ui, elements } = setup(async () => ({ ok: true, json: () => data }));
  const report = vm.runInContext('key = "fixture"; provider = "statistics"; usageReport', ui);
  await report.refresh();
  const details = () => elements.statsCacheRows.children[1];
  assert.equal(details().open, undefined);
  assert.match(details().children[0].textContent, /80% of tokens in large writes came from follow-ups on the same account/);
  const rows = details().children[1].children[1].children;
  assert.deepEqual(rows[0].children.map(c => c.textContent),
    ["Same account · cache may have expired", "opus · Subagent or fork", "5 to <60 min", "5m", "2 / 8", "2,000", "100 / 2,200"]);
  assert.deepEqual(rows[1].children.map(c => c.textContent),
    ["Switched · Access denied (401 or 403)", "sonnet · No parent reported", "Under 5 min", "mixed", "1 / 1", "500", "— / —"]);
  assert.equal(rows[2].children[0].textContent, "Switched · No clear signal");
  assert.equal(rows[2].children[4]["data-label"], "Large writes / follow-ups");
  await report.refresh();
  assert.equal(details().open, undefined);
  delete data.cache_contexts;
  await report.refresh();
  assert.equal(details(), undefined);
  assert.match(elements.statsCacheNote.textContent, /No cache write details/);
});

function equivalentSample(points = 40) {
  return {
    provider: "claude", account: "A", plan: "Max 20x", weight: 20, delta_points: points,
    usage: [
      { provider: "claude", model: "claude-opus-5-5", input_tokens: 75000000 },
      { provider: "claude", model: "claude-sonnet-5-5", output_tokens: 10000000 },
    ],
  };
}

test("weekly plan equivalent uses the entire model mix, medians and offline USD rates", () => {
  const { ui } = setup();
  // $300 input plus $100 output consumed 40 points. External usage can reduce this estimate.
  const samples = [80, 20, 40].map(equivalentSample);
  const [tier] = ui.planEquivalents(samples);
  assert.equal(tier.n, 3);
  assert.equal(tier.median, 1000);
  assert.equal(tier.min, 500);
  assert.equal(tier.max, 2000);
  assert.deepEqual(Array.from(tier.mix, pair => Array.from(pair)), [["claude-opus-5-5", .75], ["claude-sonnet-5-5", .25]]);
  assert.equal(ui.planEquivalents([...samples, equivalentSample(80)])[0].median, 750);
});

test("only qualifying account-weeks contribute to early estimates and ranges", () => {
  const { ui } = setup();
  const valid = equivalentSample();
  const invalid = [{ model: "new-unpriced" }, { missing_tokens: 1 }, { unitemized: 1 }, { provider: "codex" },
    { input_tokens: 0 }].map(patch => ({ ...valid, usage: [...valid.usage, { ...valid.usage[0], ...patch }] }));
  const [empty] = ui.planEquivalents([...invalid, equivalentSample(19.99)]);
  assert.equal(empty.n, 0);
  assert.equal(empty.median, undefined);
  assert.equal(empty.mix, undefined);
  const [tier, team] = ui.planEquivalents([valid, ...invalid, equivalentSample(19.99), equivalentSample(80),
    { ...valid, plan: "Team", weight: 5 }]);
  assert.equal(tier.n, 2);
  assert.equal(tier.median, 750);
  assert.equal(tier.min, 500);
  assert.equal(tier.max, 1000);
  assert.equal(team.name, "Team 5x");
  assert.equal(team.n, 1);
  assert.equal(team.median, 1000);
  assert.equal(team.min, undefined);
  assert.equal(team.max, undefined);
  assert.deepEqual(Array.from(team.mix, pair => Array.from(pair)), [["claude-opus-5-5", .75], ["claude-sonnet-5-5", .25]]);
});

test("plan value uses the last 90 days even when the selected dates have no usage or different plan lifetimes", async () => {
  const { accounts } = planFixture(Date.now());
  accounts[0].email = "A";
  accounts[1].email = "B";
  const data = {
    enabled: true, available: true, usage: [], quota: [], timing: [],
    accounts: { A: "claude", B: "claude" }, plan_lifetimes: [], plan_equivalents: [equivalentSample()],
  };
  const { ui, elements } = setup(async url => ({
    ok: true, json: () => url.endsWith("/statistics") ? data : { accounts },
  }));
  await vm.runInContext('key = "fixture"; provider = "statistics"; usageReport.refresh()', ui);
  const progress = () => elements.statsEquivalentRows.children[0].children[1].children
    .map(row => row.children.slice(0, 2).map(cell => cell.textContent));
  assert.equal(elements.statsUsage.hidden, true);
  assert.equal(elements.statsEquivalent.hidden, false);
  assert.match(elements.statsEquivalentNote.textContent, /Last 90 days/);
  const expected = [["Max 20x", "1"], ["Team 5x", "0"]];
  assert.deepEqual(progress(), expected);
  data.plan_lifetimes.push({ provider: "claude", plan: "Pro", weight: 1, windows: 1, total_seconds: 3600 });
  elements.statsRange.onclick({ target: { closest: () => ({ value: "7", getAttribute() {} }) } });
  await new Promise(resolve => setImmediate(resolve));
  assert.match(elements.statsDates.textContent, / – /);
  assert.deepEqual(progress(), expected);
  data.plan_equivalents = [];
  elements.statsAccount.onchange({ target: { value: "B" } });
  await new Promise(resolve => setImmediate(resolve));
  assert.deepEqual(progress(), [["Team 5x", "0"]]);
  const empty = elements.statsEquivalentRows.children[0].children[1].children[0].children;
  assert.deepEqual(empty.slice(2).map(cell => cell.textContent), ["—", "—", "—"]);
  assert.equal(empty[2].children.length, 0);
  assert.match(elements.statsEquivalentNote.textContent, /Last 90 days/);
  elements.statsProvider.onchange({ target: { value: "codex" } });
  await new Promise(resolve => setImmediate(resolve));
  assert.equal(elements.statsEquivalent.hidden, true);
});

test("plan value shows the first estimate, adds a range at two and drops Preliminary at three", async () => {
  const data = {
    enabled: true, available: true, usage: [base], quota: [], timing: [],
    accounts: { A: "claude" }, models: [base.model], plan_equivalents: [equivalentSample()],
  };
  const { ui, elements } = setup(async () => ({ ok: true, json: () => data }));
  const report = vm.runInContext('key = "fixture"; provider = "statistics"; usageReport', ui);
  const row = () => elements.statsEquivalentRows.children[0].children[1].children[0].children;
  await report.refresh();
  assert.equal(elements.statsEquivalent.hidden, false);
  assert.equal(row()[1].textContent, "1");
  assert.equal(row()[2].textContent, "$1,000.00");
  assert.equal(row()[2].children[0].className, "preliminary");
  assert.equal(row()[2].children[0].textContent, "Preliminary");
  assert.equal(row()[3].textContent, "—");
  assert.equal(row()[4].children[1].textContent, "sonnet-5-5 25%");
  data.plan_equivalents.push(equivalentSample(80));
  elements.statsModel.onchange({ target: { value: base.model } });
  await new Promise(resolve => setImmediate(resolve));
  assert.equal(row()[1].textContent, "2");
  assert.equal(row()[2].textContent, "$750.00");
  assert.equal(row()[2].children[0].textContent, "Preliminary");
  assert.equal(row()[3].textContent, "$500.00 – $1,000.00");
  assert.equal(row()[4].children[1].textContent, "sonnet-5-5 25%");
  data.plan_equivalents.push(equivalentSample(20));
  await report.refresh();
  assert.equal(row()[1].textContent, "3");
  assert.equal(row()[2].textContent, "$1,000.00");
  assert.equal(row()[2].children.length, 0);
  assert.equal(row()[3].textContent, "$500.00 – $2,000.00");
  assert.equal(row()[4].children[1].textContent, "sonnet-5-5 25%");
  assert.match(elements.statsEquivalentNote.textContent, /All Claude models/);
  data.plan_equivalents = null;
  await report.refresh();
  assert.equal(elements.statsEquivalent.hidden, true);
});

function renderedText(node) {
  return [node.textContent, ...node.children.map(renderedText)].filter(Boolean).join(" ");
}

function reportTabs(ui, elements) {
  const tab = provider => {
    const node = ui.document.getElementById("tab-" + provider);
    node.dataset = { provider };
    node.lastChild = {};
    node.focus = () => {};
    return node;
  };
  const all = tab("all"), stats = tab("statistics"), projects = tab("projects");
  elements.providers.append(all, stats, projects);
  return { all, stats, projects };
}

function projectDimensions(ui, elements) {
  elements.projectsBack.focus = ui.document.getElementById("tab-projects").focus = () => {};
  return ["model", "group", "issue"].map(value => {
    const button = ui.document.createElement("button");
    button.value = value;
    button.getAttribute = key => button[key];
    elements.projectGroup.append(button);
    return button;
  });
}

test("Progress uses interpolated quartiles across complete, timed closures only", () => {
  const { ui } = setup();
  const rows = [0, 100, 200, 300, 500].map(seconds => ({ started_at: 20, completed_at: 20 + seconds }));
  rows.push({ started_at: 0, completed_at: 50 }, { started_at: 90, completed_at: 10 },
    { started_at: 5, completed_at: 90000, incomplete: true }, { started_at: 1 });
  assert.deepEqual({ ...ui.progressDurations(rows) }, {
    count: 5, min: 0, max: 500, mean: 220, median: 200, q1: 100, q3: 300,
  });
  assert.equal(ui.progressDurations(rows.slice(1, 5)).q1, 175);
  assert.equal(ui.progressDurations(rows.slice(1, 5)).median, 250);
  assert.equal(ui.progressDurations(rows.slice(5)).count, 0);
});

test("Epic time bounds use independently sorted medians and only completed sub-issue weights", () => {
  const { ui } = setup();
  const row = { completed_at: 300, started_at: 200, done: 2, dropped: 20 };
  const missing = { ...row, incomplete: true };
  assert.equal(ui.epicDurationBounds(missing), null);
  assert.equal(ui.epicDurationBounds({ ...missing, earliest_start: 220 }), null);
  assert.equal(ui.epicDurationBounds({ ...missing, started_at: 0, earliest_start: 50 }), null);
  assert.equal(ui.epicDurationBounds({ ...row, started_at: 301 }), null);
  const timed = [{ ...missing, earliest_start: 50 }, { ...row, started_at: 150, done: 3 },
    { ...row, started_at: 100, done: 5 }, { ...missing, done: 45 }]
    .map(r => ({ ...r, bounds: ui.epicDurationBounds(r) }));
  const { count, done, ends } = ui.epicDurations(timed);
  assert.equal(count, 3);
  assert.equal(done, 10);
  assert.deepEqual([...ends].map(x => [x.median, x.mean, x.weighted]), [[150, 150, 165], [200, 200, 195]]);
  assert.equal(ui.epicDurations([{ bounds: [90, 90], done: 0 }]).ends[0].weighted, undefined);
  assert.equal(ui.epicDurations([]).count, 0);
});

test("Completed epics show size and timing, preserving known-only selection on date changes", async () => {
  const day = 86400, end = 110 * day;
  const epic = (issue, done, days) => ({ issue, done, dropped: 1, remaining: 0,
    title: "Work " + issue, completed_at: end, started_at: end - days * day, completed: true });
  const partial = { ...epic(1, 21, 60), earliest_start: end - 80 * day, incomplete: true };
  const issue = { tracked: true, completed: true, started_at: end - 71040, completed_at: end };
  const progress = { project_id: "one", github_repo: "owner/repo", complete: true,
    issues: [issue, { ...issue, started_at: 0 }, { ...issue, tracked: false, started_at: end - day },
      { ...issue, completed: false, started_at: end - day }],
    epics: [partial, epic(2, 3, 2), epic(3, 4, 4), epic(4, 10, 6), epic(5, 11, 8), epic(6, 20, 10)] };
  const { ui, elements } = setup(async () => ({
    ok: true, json: () => ({ available: true, enabled: true, usage: [],
      projects: { available: true, rows: [], progress_projects: [progress], progress } }),
  }));
  const report = vm.runInContext('key = "fixture"; provider = "projects"; selectedProject = {id:"one",progress:true,scope:"completed"}; usageReport', ui);
  const click = async (id, value) => {
    elements[id].onclick({ target: { closest: () => ({ value, getAttribute() {} }) } });
    await new Promise(resolve => setImmediate(resolve));
  };
  await report.refresh();
  assert.equal(elements.progressTimingTitle.textContent, "Epic completion time");
  assert.match(renderedText(elements.progressDurations), /Median per epic 7.0 days 5 exact · 1 range/);
  assert.doesNotMatch(renderedText(elements.progressDurations), /Average per epic/);
  assert.match(renderedText(elements.progressDurations), /Average weighted by sub-issues 23.6 – 29.7 days/);
  assert.match(renderedText(elements.progressRows), /60.0 – 80.0 days XL 30.43%/);
  assert.equal(renderedText(elements.epicSizeRows), "Work Measured Median time Tracked issue 1 of 2 19h 44m " +
    "Small epic 1–3 sub-issues done 1 2.0 days Medium epic 4–10 sub-issues done 2 5.0 days " +
    "Large epic 11–20 sub-issues done 2 9.0 days XL epic 21+ sub-issues done 1 60.0 – 80.0 days");
  await click("epicStarts", "known");
  assert.match(renderedText(elements.progressDurations), /Average weighted by sub-issues 7.7 days/);
  assert.match(renderedText(elements.progressRows), /Large 41.67%/);
  assert.doesNotMatch(renderedText(elements.progressRows), /Partial history/);
  assert.match(renderedText(elements.epicSizeRows), /XL epic 21\+ sub-issues done 0 —/);
  progress.epics = [partial];
  await click("statsRange", "week");
  assert.equal(elements.epicStarts.hidden, false);
  assert.equal(elements.knownEpics["aria-pressed"], "true");
  assert.equal(elements.progressDurations.hidden, true);
  assert.match(renderedText(elements.epicSizeRows), /Tracked issue 1 of 2 19h 44m/);
  assert.match(renderedText(elements.progressRows), /No matches/);
  await click("epicStarts", "all");
  assert.equal(elements.progressDurations.hidden, false);
  assert.match(renderedText(elements.progressRows), /60.0 – 80.0 days XL 100%/);
  progress.epics = [];
  progress.issues = [issue];
  await click("statsRange", "yesterday");
  assert.equal(elements.progressTiming.hidden, false);
  assert.equal(elements.progressDurations.hidden, true);
  assert.equal(elements.epicStarts.hidden, true);
  assert.match(renderedText(elements.epicSizeRows), /Tracked issue 1 19h 44m/);
  assert.doesNotMatch(elements.progressContext.textContent, /Choose All epics/);
  await click("progressScope", "open");
  assert.equal(elements.progressTiming.hidden, true);
  assert.equal(elements.epicSizes.hidden, true);
});

test("Progress loads outside local usage, separates tracked and repo dates, and restores usage filters", async () => {
  const now = Math.floor(Date.now() / 1000);
  const repo = { project_id: "one", project: "example", github_repo: "owner/example" };
  const finished = { completed: true, reason: "COMPLETED", completed_at: now - 60, started_at: now - 90060 };
  const progress = {
    ...repo, complete: true, partial: false, as_of: now, checked_at: now - 60, first_activity: now - 30,
    dropped: 2, unresolved: 1,
    issues: [
      { issue: 1, title: "<b>Feature</b>", parent: 8, parent_title: "Epic", tracked: true, ...finished },
      { issue: 2, title: "Not tracked", ...finished, started_at: 0 },
      { issue: 3, title: "Tracked", open: true, tracked: true, in_progress: true, started_at: now - 600 },
    ],
    epics: [
      { issue: 8, title: "Epic", tracked: true, ...finished, done: 1, remaining: 0, dropped: 1, incomplete: true },
      { issue: 9, title: "Open", open: true, done: 3, remaining: 2, dropped: 0, active_issues: [31, 32],
        tracked: true, in_progress: true, tracked_in_progress: false },
    ],
  };
  const calls = [];
  const { ui, elements } = setup(async (_, options) => {
    const body = JSON.parse(options.body);
    calls.push(body);
    const projects = { available: true, rows: [], progress_projects: [repo] };
    if (body.progress_project) projects.progress = progress;
    return { ok: true, json: () => ({ available: true, enabled: true, usage: [], projects }) };
  });
  const report = vm.runInContext('key = "fixture"; provider = "projects"; usageReport', ui);
  const settle = () => new Promise(resolve => setImmediate(resolve));
  const click = async (control, value) => {
    const btn = { value, getAttribute() {} };
    elements[control].onclick({ target: { closest: () => btn } });
    await settle();
  };
  projectDimensions(ui, elements);
  await report.refresh();
  elements.statsAccount.onchange({ target: { value: "private" } });
  await settle();
  assert.equal(elements.projectsContent.hidden, false);
  assert.equal(elements.projectUsage.hidden, true);
  elements.progressProjects.children[1].onclick();
  await settle();
  assert.equal(calls.at(-1).progress_project, "one");
  assert.equal(calls.at(-1).account, undefined);
  assert.equal(elements.statsFilters.hidden, true);
  assert.equal(elements.projectViews.hidden, false);
  assert.match(elements.statsNotice.textContent, /Local activity since/);
  assert.match(renderedText(elements.progressRows), /#3 Tracked .*In progress 10m/);
  assert.equal(elements.progressCards.children.length, 4);
  assert.match(renderedText(elements.progressCards.children[0]), /0 epics/);
  elements.progressCards.children[3].onclick();
  assert.equal(elements.progressTimingTitle.textContent, "Issue completion time");
  assert.match(renderedText(elements.progressRows), /#8 .*#1 <b>Feature<\/b> .*1d/);
  assert.doesNotMatch(renderedText(elements.progressRows), /Not tracked/);
  assert.match(renderedText(elements.progressDurations), /Median 1d .*Measured 1 of 1/);
  const links = elements.progressRows.children[0].children[1].children[0].children[0].children[0].children;
  assert.equal(links[0].href, "https://github.com/owner/example/issues/8");
  assert.equal(links[2].href, "https://github.com/owner/example/issues/1");
  await click("progressScope", "repo");
  assert.equal(elements.progressCards.children.length, 3);
  assert.match(renderedText(elements.progressCards.children[0]), /1 epic/);
  assert.match(renderedText(elements.progressRows), /Not tracked/);
  assert.match(renderedText(elements.progressDurations), /Average · 1 of 2 1d .*Measured 1 of 2/);
  assert.match(elements.progressFootnote.textContent, /2 dropped · 1 unknown/);
  elements.progressGroups.children[1].onclick();
  assert.doesNotMatch(renderedText(elements.progressRows), /Not tracked/);
  assert.match(renderedText(elements.progressDurations), /Measured 1 of 1/);
  await click("progressScope", "open");
  assert.match(renderedText(elements.progressRows), /3 done · 2 open · 0 dropped .*#31 #32/);
  await click("progressScope", "completed");
  assert.match(renderedText(elements.progressRows), /Partial history .*≥ 1d/);
  assert.match(renderedText(elements.progressDurations), /Measured 0 of 1/);
  await click("statsRange", "7");
  assert.equal(calls.at(-1).edges.length, 8);
  assert.equal(calls.at(-1).progress_project, "one");
  progress.first_activity = 0;
  await click("progressScope", "tracked");
  assert.match(elements.statsNotice.textContent, /No issues linked .* Select Repository/);
  await click("projectViews", "usage");
  assert.equal(elements.statsFilters.hidden, false);
  assert.equal(calls.at(-1).account, "private");
  assert.equal(calls.at(-1).progress_project, undefined);
  assert.equal(elements.projectViews.hidden, false);
  elements.projectsBack.onclick();
  assert.equal(elements.projectViews.hidden, true);
  report.close();
  assert.equal(elements.progressRows.children.length, 0);
});

test("Projects stays out of the tab order until the plugin reports a configured source", () => {
  const { ui, elements } = setup();
  const { all, stats, projects } = reportTabs(ui, elements);
  ui.drawTabs();
  assert.equal(projects.hidden, true);
  let destination;
  ui.chooseTab = tab => { destination = tab; };
  const pressEnd = () => elements.providers.onkeydown({ target: all, key: "End", preventDefault() {} });
  pressEnd();
  assert.equal(destination, stats);
  vm.runInContext("snapshot.projects_enabled = true", ui);
  ui.drawTabs();
  pressEnd();
  assert.equal(destination, projects);
  vm.runInContext('provider = "projects"', ui);
  ui.drawTabs();
  assert.equal(projects.hidden, false);
  assert.equal(projects["aria-selected"], "true");
  assert.equal(elements.statisticsPanel["aria-labelledby"], "tab-projects");
  assert.equal(stats.tabIndex, -1);
});

async function loadView(storage, { enabled = true, removed = false } = {}) {
  const project = { project_id: "a".repeat(64), project: "Private repository", github_repo: "owner/repo" };
  const progress = { ...project, complete: true, issues: [], epics: [
    { issue: 1, title: "Private title", completed: true, started_at: 20, completed_at: 100, done: 2 },
    { issue: 2, completed: true, started_at: 30, completed_at: 100, done: 3, incomplete: true, earliest_start: 10 },
  ] };
  const queries = [], events = {};
  const { ui, elements } = setup(async (url, options) => {
    if (url.endsWith("/status")) return { ok: true, json: () => ({ accounts: [], projects_enabled: enabled }) };
    if (url.endsWith("/credentials")) return { ok: true, json: () => ({ files: [] }) };
    const body = JSON.parse(options.body);
    queries.push(body);
    return { ok: true, json: () => ({
      enabled: true, available: true, usage: [], quota: [], timing: [], accounts: { A: "claude", B: "codex" },
      projects: body.projects && { available: true, rows: removed ? [] : [{ ...base, ...project, issue: 1 }],
        progress_projects: removed ? [] : [project], progress: !removed && body.progress_project ? progress : undefined },
    }) };
  }, { sessionStorage: storage, addEventListener(name, handler) { events[name] = handler; } });
  const tabs = reportTabs(ui, elements);
  projectDimensions(ui, elements);
  for (const [id, values] of Object.entries({
    statsRange: ["today", "30"], statsTabs: ["overview", "routing"], statsMetric: ["total", "cost"],
    statsGroup: ["model", "day"], progressScope: ["tracked", "completed"],
  })) {
    for (const value of values) elements[id].append(Object.assign(ui.document.createElement("button"), { value }));
  }
  ui.draw = ui.drawTabs;
  vm.runInContext('key = "fixture-secret"', ui);
  await ui.load();
  await new Promise(resolve => setImmediate(resolve));
  return { ui, elements, tabs, queries, events };
}

test("hard reload restores the project, completed epics and filters using fresh data", async () => {
  const storage = { getItem() { return this.value; }, setItem(k, v) { this.value = v; } };
  const first = await loadView(storage);
  first.ui.chooseTab(first.tabs.projects);
  await new Promise(resolve => setImmediate(resolve));
  first.elements.projectRows.children[0].children[1].children[0].children[0].children[0].onclick();
  for (const [id, value] of [["statsRange", "30"], ["projectViews", "progress"], ["progressScope", "completed"], ["epicStarts", "known"]]) {
    first.elements[id].onclick({ target: { closest: () => ({ value, getAttribute() {} }) } });
    await new Promise(resolve => setImmediate(resolve));
  }
  first.events.pagehide();
  assert.doesNotMatch(storage.value, /fixture-secret|Private repository|Private title|owner\/repo/);
  const next = await loadView(storage);
  assert.equal(next.tabs.projects["aria-selected"], "true");
  assert.equal(next.elements.projectName.textContent, "Private repository");
  assert.equal(next.elements.progressHeading.textContent, "Completed epics · 1");
  assert.equal(next.elements.knownEpics["aria-pressed"], "true");
  assert.equal(next.elements.statsRange.children[1]["aria-pressed"], "true");
  assert.equal(next.queries.length, 1);
  assert.equal(next.queries[0].progress_project, "a".repeat(64));
  assert.equal(next.queries[0].edges.length, 31);
  const removed = await loadView(storage, { removed: true });
  assert.equal(removed.elements.projectsBack.hidden, true);
  assert.equal(removed.queries.at(-1).progress_project, undefined);
  const disabled = await loadView(storage, { enabled: false });
  assert.equal(disabled.tabs.all["aria-selected"], "true");
  assert.equal(disabled.queries.length, 0);
  next.elements.projectsBack.onclick();
  next.events.pagehide();
  assert.equal((await loadView(storage)).elements.projectsBack.hidden, true);
});

test("restored statistics keep custom dates and exclude a Codex account from Projects", async () => {
  const today = new Date();
  const from = new Date(today);
  from.setDate(today.getDate() - 3);
  const day = d => [d.getFullYear(), d.getMonth() + 1, d.getDate()].map(n => String(n).padStart(2, "0")).join("-");
  const stored = { provider: "statistics", report: { section: "routing", range: "custom",
    from: day(from), through: day(today), metric: "cost", group: "day", filters: { account: "B" }, accountProvider: "codex" } };
  const page = await loadView({ getItem: () => JSON.stringify(stored) });
  assert.equal(page.queries[0].edges.length, 5);
  assert.equal(page.elements.statsTabs.children[1]["aria-pressed"], "true");
  assert.equal(page.elements.statsMetric.children[1]["aria-pressed"], "true");
  assert.equal(page.queries[0].account, "B");
  page.ui.chooseTab(page.tabs.projects);
  assert.equal(page.queries.at(-1).account, "");
  stored.report.from = "2001-01-01";
  stored.report.section = { toString: null };
  const expired = await loadView({ getItem: () => JSON.stringify(stored) });
  assert.equal(expired.elements.statsRange.children[0]["aria-pressed"], "true");
  assert.equal(expired.tabs.stats["aria-selected"], "true");
  for (const storage of [{ getItem: () => "{" }, { getItem() { throw Error("disabled"); } }]) {
    const fallback = await loadView(storage);
    assert.equal(fallback.tabs.all["aria-selected"], "true");
    assert.doesNotThrow(fallback.events.pagehide);
  }
});

test("Projects remembers the selected project and grouping across tabs until the breadcrumb returns to the list", async () => {
  const rows = [
    { ...base, project_id: "one", project: "vendis", group: "bug", issue: 3555 },
    { ...base, project_id: "two", project: "workers", group: "epic" },
    { ...base, project_id: "three", project: "airfield-directory" },
  ];
  const { ui, elements } = setup(async (_, options) => ({ ok: true, json: () => ({
    enabled: true, available: true, usage: rows, timing: [], quota: [],
    projects: JSON.parse(options.body).projects && { available: true, rows },
  }) }));
  const { all, stats, projects } = reportTabs(ui, elements);
  const [model, group, issue] = projectDimensions(ui, elements);
  const report = vm.runInContext('key = "fixture"; provider = "all"; snapshot.projects_enabled = true; usageReport', ui);
  ui.draw = ui.drawTabs;
  ui.load = () => {};
  const visit = async tab => {
    ui.chooseTab(tab);
    await new Promise(resolve => setImmediate(resolve));
    assert.equal(tab["aria-selected"], "true");
  };
  const open = name => elements.projectRows.children[0].children[1].children
    .map(row => row.children[0].children[0]).find(button => button.textContent === name).onclick();
  const check = (name, dimension, title, content) => {
    assert.equal(elements.projectName.textContent, name);
    assert.equal(elements.projectsBack.hidden, false);
    assert.equal(elements.projectBreakdown.textContent, title);
    assert.equal(dimension["aria-pressed"], "true");
    assert.match(renderedText(elements.projectRows), content);
  };

  await visit(projects);
  open("vendis");
  elements.projectGroup.onclick({ target: { closest: () => group } });
  await visit(all);
  await visit(projects);
  check("vendis", group, "By worker group", /Bugs 1 115/);
  elements.projectGroup.onclick({ target: { closest: () => model } });
  await visit(stats);
  assert.equal(elements.projectsBack.hidden, true);
  assert.equal(elements.statsTitle.hidden, false);
  assert.equal(elements.projectRows.children.length, 0);
  await visit(projects);
  check("vendis", model, "By model", /Opus 5\.5 1 115/);
  await visit(all);
  await visit(stats);
  await visit(projects);
  check("vendis", model, "By model", /Opus 5\.5 1 115/);

  elements.projectsBack.onclick();
  await visit(stats);
  await visit(projects);
  assert.equal(elements.projectsBack.hidden, true);
  assert.equal(elements.projectBreakdown.textContent, "By project");
  open("vendis");
  check("vendis", issue, "By GitHub issue", /#3555/);
  delete rows[0].issue;
  await report.refresh();
  check("vendis", group, "By worker group", /Bugs 1 115/);
  rows[0].issue = 3555;
  await report.refresh();
  check("vendis", issue, "By GitHub issue", /#3555/);
  elements.projectsBack.onclick();
  open("workers");
  check("workers", group, "By worker group", /Epic tasks 1 115/);
  elements.projectGroup.onclick({ target: { closest: () => group } });
  rows[1].issue = 455;
  await report.refresh();
  check("workers", group, "By worker group", /Epic tasks 1 115/);
  elements.projectsBack.onclick();
  open("airfield-directory");
  check("airfield-directory", model, "By model", /Opus 5\.5 1 115/);

  vm.runInContext("snapshot.projects_enabled = false; drawTabs()", ui);
  assert.equal(projects.hidden, true);
  assert.equal(all["aria-selected"], "true");
  vm.runInContext("snapshot.projects_enabled = true; drawTabs()", ui);
  await visit(projects);
  assert.equal(elements.projectsBack.hidden, true);
  assert.equal(elements.projectBreakdown.textContent, "By project");
});

test("Projects shares Claude filters, hides private dimensions per repository and keeps CSV clean", async () => {
  const rows = [
    { ...base, project_id: "one", project: "vendis", github_repo: "owner/example", group: "epic", issue: 1042, parent: 1000 },
    { ...base, project_id: "one", project: "vendis", github_repo: "owner/example", group: "epic", issue: 1042, parent: 1000 },
    { ...base, project_id: "one", project: "vendis", group: "epic", issue: 1051 },
    { ...base, project_id: "one", project: "vendis" },
    { ...base, project_id: "two", project: "airfield-directory" },
    { ...base, project_id: "unassigned", project: "Unassigned" },
    { ...base, project_id: "unmeasured", project: "Not measured" },
  ];
  const calls = [];
  const { ui, elements } = setup(async (_, options) => {
    const body = JSON.parse(options.body);
    calls.push(body);
    return { ok: true, json: () => ({
      enabled: true, available: true, usage: rows, quota: [], timing: [],
      accounts: { A: "claude", B: "codex" }, models: [base.model],
      projects: body.projects && { available: true, first_bucket: body.edges[0] + 300, rows },
    }) };
  });
  const report = vm.runInContext('key = "fixture"; provider = "statistics"; usageReport', ui);
  const filter = async (id, value) => {
    elements[id].onchange({ target: { value } });
    await new Promise(resolve => setImmediate(resolve));
  };
  const dimensions = projectDimensions(ui, elements);
  await report.refresh();
  await filter("statsAccount", "A");
  await filter("statsModel", base.model);
  const initial = calls.at(-1);
  assert.equal(initial.projects, undefined);
  report.close();
  vm.runInContext('provider = "projects"', ui);
  await report.refresh();
  assert.deepEqual(calls.at(-1), { ...initial, provider: "claude", projects: true });
  assert.equal(elements.statsExport.hidden, true);
  assert.equal(elements.statsTabs.hidden, true);
  assert.equal(elements.statsProvider.disabled, true);
  assert.match(renderedText(elements.projectTotals), /Tokens 805 .*7 .*71.43%/);
  assert.match(elements.statsNotice.textContent, /Project data starts around .*Not measured/);
  assert.match(renderedText(elements.projectRows), /vendis .*airfield-directory .*Not measured .*Unassigned .*Total 7 805/);
  assert.doesNotMatch(ui.statisticsCSV({ edges: initial.edges, usage: rows }), /vendis|airfield|1042/);
  const open = i => elements.projectRows.children[0].children[1].children[i].children[0].children[0].onclick();
  open(0);
  assert.equal(elements.projectBreakdown.textContent, "By GitHub issue");
  assert.ok(elements.projectPricing.textContent.endsWith("Project data since " + ui.date((initial.edges[0] + 300) * 1000)));
  elements.projectGroup.onclick({ target: { closest: () => dimensions[1] } });
  assert.match(renderedText(elements.projectRows), /Epic tasks 3 345 .*No worker group 1 115/);
  elements.projectGroup.onclick({ target: { closest: () => dimensions[2] } });
  assert.match(renderedText(elements.projectRows), /#1000 › #1042 Epic task 2 230 .*#1051 Epic task .*No issue linked .*Total — 4 460/);
  const [linked, plain] = elements.projectRows.children[0].children[1].children;
  for (const [index, number] of [[0, 1000], [2, 1042]]) {
    const link = linked.children[0].children[0].children[index].children[0];
    assert.equal(link.href, "https://github.com/owner/example/issues/" + number);
    assert.equal(link.target, "_blank");
    assert.equal(link.rel, "noopener noreferrer");
  }
  assert.equal(plain.children[0].children.length, 0);
  rows[1].parent = 1001;
  await report.refresh();
  assert.match(renderedText(elements.projectRows), /Multiple parents › #1042/);
  const cached = { github_parent: 1002, github_parent_title: "New epic", github_title: "Task <b>title</b>" };
  for (const row of rows.slice(0, 2)) Object.assign(row, cached);
  await report.refresh();
  assert.match(renderedText(elements.projectRows), /#1002 New epic › #1042 Task <b>title<\/b> Epic task 2 230/);
  const path = elements.projectRows.children[0].children[1].children[0].children[0].children[0];
  assert.equal(path.children[0].children[0].href, "https://github.com/owner/example/issues/1002");
  assert.equal(path.children[2].children[1].textContent, cached.github_title);
  assert.equal(path.children[2].children[1].title, cached.github_title);
  const checkedAt = Math.floor(Date.now() / 1000);
  assert.equal(elements.issueLegend.hidden, true);
  for (const row of rows.slice(0, 2)) Object.assign(row, {
    github_state: "CLOSED", github_parent_state: "OPEN", github_checked_at: checkedAt - 3600, github_parent_checked_at: checkedAt,
  });
  await report.refresh();
  assert.match(renderedText(elements.projectRows), /#1002 New epic › #1042 Task <b>title<\/b> Epic task 2 230/);
  const issueLink = index => elements.projectRows.children[0].children[1].children[0].children[0].children[0].children[index].children[0];
  assert.equal(issueLink(0)["data-state"], "OPEN");
  assert.equal(elements.issueLegend.hidden, false);
  assert.equal(issueLink(0).title, "Open · GitHub checked " + ui.date(checkedAt * 1000) + "\n" + cached.github_parent_title);
  assert.equal(issueLink(2)["data-state"], "CLOSED");
  assert.equal(issueLink(2).title, "Closed · GitHub checked " + ui.date((checkedAt - 3600) * 1000) + "\n" + cached.github_title);
  assert.match(issueLink(2)["aria-label"], /#1042 Closed/);
  rows[0].github_state = "OPEN";
  await report.refresh();
  assert.equal(issueLink(0)["data-state"], "OPEN");
  assert.equal(issueLink(2)["data-state"], undefined);
  for (const row of rows.slice(0, 2)) Object.assign(row, {
    github_parent: 0, github_parent_title: "", github_title: "Renamed", github_state: "INVALID",
  });
  await report.refresh();
  assert.equal(issueLink(0)["data-state"], undefined);
  assert.match(renderedText(elements.projectRows), /#1042 Renamed Epic task 2 230/);
  assert.doesNotMatch(renderedText(elements.projectRows), /#100[012]|Multiple parents/);
  rows[1].github_repo = "other/project";
  rows[0].parent = rows[1].parent = 0;
  await report.refresh();
  assert.doesNotMatch(renderedText(elements.projectRows), /Parent epic|Unknown|Renamed/);
  assert.equal(elements.projectRows.children[0].children[1].children[0].children[0].children.length, 0);
  elements.projectsBack.onclick();
  open(1);
  assert.equal(elements.projectGroup.hidden, true);
  assert.equal(elements.projectBreakdown.textContent, "By model");
  assert.match(renderedText(elements.projectRows), /Opus 5.5 1 115/);
  rows[4].issue = 451;
  await report.refresh();
  assert.equal(dimensions[1].hidden, true);
  assert.equal(dimensions[2].hidden, false);
  assert.equal(elements.projectBreakdown.textContent, "By GitHub issue");
  assert.doesNotMatch(renderedText(elements.projectRows), /Worker group|Parent epic/);
  assert.match(renderedText(elements.projectRows), /#451 1 115/);
  report.close();
  vm.runInContext('provider = "statistics"', ui);
  await report.refresh();
  assert.deepEqual(calls.at(-1), initial);
  assert.equal(elements.projectRows.children.length, 0);
  assert.equal(elements.statsExport.hidden, false);
});

test("Projects separates missing measurement from zero usage and exposes partial pricing", async () => {
  const rows = [{ ...base, project_id: "unmeasured", project: "Not measured" }];
  const { ui, elements } = setup(async () => ({ ok: true, json: () => ({
    enabled: true, available: true, usage: rows, projects: { available: false, rows },
  }) }));
  const report = vm.runInContext('key = "fixture"; provider = "projects"; usageReport', ui);
  await report.refresh();
  assert.match(elements.statsNotice.textContent, /source unavailable.*Only new Claude usage/);
  assert.match(renderedText(elements.projectRows), /Not measured 1 115/);
  rows.push({ ...base, project_id: "private", project: "<script>", model: "unpriced" });
  await report.refresh();
  assert.match(renderedText(elements.projectRows), /<script> 1 115 .*Not measured .*Total 2 230 .*\*/);
  assert.match(renderedText(elements.projectRows), /Tokens priced .*<script> 1 115 50% 0% — .*Total 2 230 100% 50%/);
  assert.match(elements.projectPricing.textContent, /1 of 2 attempts priced .*Partial/);
  rows.length = 0;
  await report.refresh();
  assert.equal(elements.projectsContent.hidden, true);
  assert.match(elements.statsNotice.textContent, /No recorded Claude usage/);
});

test("Statistics keeps one menu and date selection across all five views, with a direct pool entry", async () => {
  const calls = [];
  const { ui, elements } = setup(async (url, options) => {
    calls.push(JSON.parse(options.body));
    return { ok: true, json: () => ({ enabled: true, available: true, usage: [base], quota: [], timing: [] }) };
  });
  const report = vm.runInContext('key = "fixture"; provider = "statistics"; usageReport', ui);
  const tabs = ["overview", "usage", "cache", "routing", "plans"];
  for (const value of tabs) {
    const button = ui.document.createElement("button");
    button.value = value;
    button.getAttribute = key => button[key];
    elements.statsTabs.append(button);
  }
  await report.refresh();
  const yesterday = ui.localDay(new Date(Date.now() - 24 * 3600000));
  elements.statsFrom.value = yesterday;
  elements.statsFrom.onchange();
  await new Promise(resolve => setImmediate(resolve));
  assert.equal(calls.at(-1).edges.length, 3);
  assert.equal(elements.statsFromLabel.textContent, yesterday);
  for (const button of elements.statsTabs.children) {
    elements.statsTabs.onclick({ target: { closest: () => button } });
    assert.equal(button["aria-pressed"], "true");
    assert.equal(elements.statsMore["aria-controls"], "more-" + button.value);
    assert.deepEqual(tabs.filter(tab => !elements["view-" + tab].hidden), [button.value]);
  }
  assert.equal(calls.length, 2);
  assert.equal(elements.statsFromLabel.textContent, yesterday);
  elements.statsProvider.onchange({ target: { value: "codex" } });
  await new Promise(resolve => setImmediate(resolve));
  report.close();
  report.show("plans", "claude");
  await report.refresh();
  assert.equal(calls.at(-1).provider, "claude");
  assert.equal(calls.at(-1).edges.length, 3);
  assert.equal(elements["view-plans"].hidden, false);
  assert.equal(elements.statsTabs.children.at(-1)["aria-pressed"], "true");
  const source = readFileSync(path.join(__dirname, "../web/index.html"), "utf8");
  const panel = source.slice(source.indexOf('id="statisticsPanel"'), source.indexOf('id="editor"'));
  for (const tab of tabs) {
    assert.match(panel, new RegExp('aria-controls="view-' + tab + '"'));
    assert.match(panel, new RegExp('id="more-' + tab + '"'));
  }
  assert.doesNotMatch(panel, /<(details|summary)\b/);
});

test("outcome bars normalize by actual coverage, show unrecorded periods and count recoveries only once", async () => {
  const start = Math.floor(new Date().setHours(13, 14, 0, 0) / 1000);
  const data = {
    enabled: true, available: true, usage: [], quota: [], timing: [],
    request_outcome_since: start, request_outcome_partial: true,
    request_intervals: [
      { start, end: start + 60, seconds: 60, outcomes: { succeeded: 6, succeeded_after_gate: 4 } },
      { start: start + 60, end: start + 360, seconds: 300, outcomes: { succeeded: 85, failed: 10, canceled: 5 } },
      { start: start + 360, end: start + 660, seconds: 0, outcomes: {} },
      { start: start + 660, end: start + 720, seconds: 30, outcomes: { unknown: 1 } },
    ],
  };
  data.routing = data.request_intervals.flatMap(i => Object.entries(i.outcomes).map(([detail, events]) =>
    ({ provider: "claude", kind: "request_outcome", detail, events })));
  const { ui, elements } = setup(async () => ({ ok: true, json: () => data }));
  const report = vm.runInContext('key = "fixture"; provider = "statistics"; usageReport', ui);
  await report.refresh();
  assert.match(elements.statsOutcomePeriod.textContent, /Tracking since/);
  const [info, plot] = elements.statsOutcomeSummary.children;
  assert.match(renderedText(info), /10 requests failed .*Total requests 111 Succeeded 95 .*After a quota block 4 Canceled 5 Result unknown 1/);
  const rows = plot.children.slice(1, -1);
  assert.deepEqual(rows.map(row => row.children[2].textContent), ["10", "20", "—", "2"]);
  assert.deepEqual(rows[0].children[1].children.map(fill => fill.style.width), ["30%", "20%"]);
  assert.match(rows[1]["aria-label"], /Failed · 10/);
  assert.match(rows[2].children[1].className, /missing/);
  assert.match(renderedText(plot), /Succeeded after a quota block/);
  data.routing = [];
  await report.refresh();
  assert.equal(elements.statsOutcomeSummary.children.length, 0);
  assert.match(elements.statsOutcomePeriod.textContent, /No requests recorded/);
});

test("usage, cache and routing views keep their own denominators and clear old summaries on empty data", async () => {
  const data = {
    enabled: true, available: true, usage: [{ ...base, success: 18, failed: 1, continuations: 8, session_switches: 1 }],
    quota: [], timing: [{ bin: 0, ttft: 21, latency: 21 }],
    routing: [["evaluation", "native", 2], ["evaluation", "preferred", 7], ["outcome", "applied", 3],
      ["outcome", "superseded", 1], ["retry_success", "rate_limit", 2]]
      .map(([kind, detail, events]) => ({ kind, detail, provider: "claude", events })),
    cache_health_since: 1,
    cache_health: [
      { idle: false, switched: false, eligible: 5, large: 1, written_tokens: 10, large_tokens: 4 },
      { idle: true, switched: false, eligible: 2, large: 1, written_tokens: 8, large_tokens: 4 },
      { idle: false, switched: true, eligible: 1, large: 1, written_tokens: 4, large_tokens: 4 },
    ],
  };
  const { ui, elements } = setup(async () => ({ ok: true, json: () => data }));
  const report = vm.runInContext('key = "fixture"; provider = "statistics"; usageReport', ui);
  await report.refresh();
  assert.match(renderedText(elements.statsCompactRows), /Opus 5.5 100%/);
  assert.match(renderedText(elements.statsCacheHead), /Account switches 12.5% 1 of 8/);
  assert.match(renderedText(elements.statsCacheBars), /Same account 28.57% 2 of 7 Switched account 100% 1 of 1/);
  assert.match(renderedText(elements.statsAttemptHead), /Provider attempts 19 Includes retries Failed attempts 1 5.26% of attempts Successful retries 2/);
  assert.match(renderedText(elements.statsRoutingHead), /Decisions reviewed 9 Plugin recommendations 7 Proxy reports 4 Used plugin choice 75% 3 of 4/);
  assert.deepEqual(elements.statsApplied.children[0].children.map(fill => fill.style.width), ["75%", "25%"]);
  data.usage = [];
  data.routing = [];
  await report.refresh();
  for (const name of ["statsAttempts", "statsRoutingSummary", "statsTotals", "statsCacheSummary", "statsUsage"])
    assert.equal(elements[name].hidden, true);
});

test("Routing separates completed requests, actual switches and checks from repeated host flags", async () => {
  const data = {
    enabled: true, available: true, usage: [{ ...base, success: 288, failed: 5, continuations: 251, session_switches: 20 }],
    quota: [], timing: [],
    routing: [
      ["request_outcome", "succeeded", 275], ["request_outcome", "succeeded_after_gate", 13, "B"],
      ["request_outcome", "canceled", 1], ["request_outcome", "unknown", 2],
      ["quota_recovery", "quota_unknown_503", 2, "B", "A"],
      ["switch", "unknown", 10, "B", "A"], ["switch", "unknown", 10, "A", "B"],
      ["switch_cache", "legacy", 10, "B", "A", 10], ["switch_cache", "large", 1, "A", "B"],
      ["switch_cache", "small", 8, "A", "B"], ["failover", "bound", 64],
      ["five_hour_check", "absent", 1], ["five_hour_headers", "missing", 275],
      ["five_hour_headers", "partial", 1], ["startup_wait", "verified", 1],
    ].map(([kind, detail, events, account = "A", previous = "", large]) => ({ kind, detail, events, provider: "claude", account, previous, large })),
  };
  const { ui, elements } = setup(async () => ({ ok: true, json: () => data }));
  const report = vm.runInContext('key = "fixture"; provider = "statistics"; usageReport', ui);
  await report.refresh();
  assert.match(renderedText(elements.statsResultHead), /Succeeded 288 13 after a quota block Failed 0 .*Canceled 1 .*Account switches 20 251 session follow-ups/);
  assert.match(elements.statsResultNote.textContent, /2 results unknown/);
  assert.match(renderedText(elements.statsRecoveries), /A Quota unknown B 2 Unknown Not recorded B 11/);
  assert.match(renderedText(elements.statsSwitchRows), /A → B 10 10 of 10 B → A 10 1 of 9 measured/);
  assert.match(renderedText(elements.statsFiveSourceRows), /A Quota check 0 1 0 .*A Request 0 0 275 1/);
  assert.match(renderedText(elements.statsRouteRows), /Quota check after restart Quota confirmed/);
  assert.doesNotMatch(renderedText(elements.statsRouteRows), /Backup succeeded|64|switch cache|quota recovery|five hour/);
  const start = Math.floor(Date.now() / 300000) * 300 - 900;
  data.host_started = start + 294;
  data.restart_windows = [
    { start, routing: data.routing, switches: 20, continuations: 251 },
    { start: start + 300, routing: [{ kind: "request_outcome", detail: "succeeded", events: 196 }], switches: 0, continuations: 172 },
  ];
  await report.refresh();
  assert.equal(elements.statsRestart.hidden, false);
  elements.statsRestartPeriods.children[1].onclick();
  assert.match(elements.statsResultNote.textContent, /Includes time before restart/);
  elements.statsRestartPeriods.children[2].onclick();
  assert.match(renderedText(elements.statsResultHead), /Succeeded 196 Failed 0/);
  assert.equal(elements.statsRecoveries.hidden, true);
  assert.equal(elements.statsSwitchRows.hidden, true);
  assert.match(elements.statsSwitchNote.textContent, /No switches in 172/);
  elements.statsRestartPeriods.children[0].onclick();
  assert.match(renderedText(elements.statsResultHead), /Succeeded 288/);
  data.restart_windows = [];
  data.routing = [{ kind: "failover", detail: "bound", events: 64 }];
  data.usage = [{ ...base, session_switches: 0, continuations: 172 }];
  await report.refresh();
  assert.equal(elements.statsResults.hidden, true);
  assert.equal(elements.statsRestart.hidden, true);
  assert.equal(elements.statsFiveSources.hidden, true);
  assert.equal(elements.statsRouting.hidden, true);
  assert.equal(elements.statsSwitchRows.hidden, true);
  assert.match(elements.statsSwitchNote.textContent, /No switches in 172/);
});

test("Usage identifies unpriced models and clears the warning after repricing", async () => {
  const data = { enabled: true, available: true, quota: [], timing: [], usage: [base, { ...base, model: "new-model" }] };
  const { ui, elements } = setup(async () => ({ ok: true, json: () => data }));
  const report = vm.runInContext('key = "fixture"; provider = "statistics"; usageReport', ui);
  await report.refresh();
  assert.match(renderedText(elements.statsPriceCoverage), /50% of tokens unpriced · No price for new-model/);
  assert.match(renderedText(elements.statsCompactRows), /new-model .*0% No price/);
  data.usage[1].model = "claude-opus-5-6";
  await report.refresh();
  assert.equal(elements.statsPriceCoverage.children.length, 0);
  assert.match(renderedText(elements.statsUsageHead), /100% of tokens priced/);
});

test("Plans keeps the weekly budget separate from pooled 5h sizing and withholds options for stale accounts", async () => {
  const now = Date.now(), at = minutes => new Date(now + minutes * 60000).toISOString();
  const { accounts, plan } = planFixture(now);
  const gap = { start: at(1), end: at(3) };
  const short = { at: at(0), rate: 10, unknown: 0, gaps: [], options: {
    gaps: [gap], extra_max: 1, extra_team: 3, team_weight: 5, gap_free_factor: .531, reduce_until: gap.end,
  } };
  const pool = { accounts: 2, short_term: short };
  const data = { enabled: true, available: true, usage: [], quota: [], plan_lifetimes: [] };
  const { ui, elements } = setup(async url => ({
    ok: true, json: () => url.endsWith("/statistics") ? data :
      url.endsWith("/credentials") ? { files: [{ id: "Max 20x", success: 1 }] } :
        { accounts, capacity: { claude: plan }, forecast: { providers: { claude: pool } } },
  }));
  const report = vm.runInContext('key = "fixture"; provider = "statistics"; usageReport', ui);
  const read = async () => {
    await report.refresh();
    assert.doesNotMatch(elements.statsNotice.textContent, /Could not load/);
    const [current, weekly] = elements.statsCapacity.children;
    assert.match(renderedText(weekly), /Weekly quota .*7 days .*\+1 Max 20x or \+4 Team 5x .*5 days/);
    return renderedText(current);
  };
  const projection = await read();
  assert.match(projection, /\+1 Max 20x .*3 Team 5x/);
  assert.match(projection, /Reduce usage by 47% .*53.1%/);
  assert.match(projection, /Assumed 5h capacity .* 25% of Max 20x/);
  pool.team_calibration = { applied: true, team_windows: 5, max_windows: 6 };
  short.options.team_weight = 4;
  assert.match(await read(), /Measured 5h capacity .* 20% of Max 20x/);
  short.options.gap_free_factor = 0;
  short.options.gaps = [{start: at(0), end: at(118)}, {start: at(293), end: at(300)}];
  const blocked = await read();
  assert.match(blocked, /Expected downtime · Now until .* through at least /);
  assert.doesNotMatch(blocked, /Reduce usage|Pause requests/);
  short.options = undefined;
  short.unknown = 1;
  short.possible_gaps = [gap];
  short.missing_keys = ["k1"];
  const uncertain = await read();
  assert.match(uncertain, /If Team is unavailable .*Possible downtime/);
  assert.match(uncertain, /Waiting for a 5h quota update/);
  assert.doesNotMatch(uncertain, /Reduce usage|Max 20x/);
  pool.team_calibration = { applied: false, weight: 5, team_windows: 2, max_windows: 4, at: at(0) };
  assert.match(await read(), /Assumed 5h capacity .* 25% of Max 20x .*2 Team \/ 4 Max windows/);
  short.at = at(-10);
  assert.match(await read(), /Waiting for updated quotas/);
});

test("Claude refusals stay separate from 429s and appear only for the selected project", async () => {
  const first = new Date(2026, 11, 21, 0, 3, 48).getTime() / 1000;
  const entry = { model: base.model, first_at: first, last_at: first + 36 * 60, attempts: 6, issue: 3809 };
  const data = {
    enabled: true, available: true, usage: [], quota: [], timing: [],
    refusals: [
      { ...entry, project_id: "one", project: "vendis", github_repo: "owner/example" },
      { ...entry, project_id: "two", project: "workers", github_repo: "owner/../../bad", attempts: 2 },
      { ...entry, project_id: "unmeasured", project: "Not measured", issue: 0 },
    ],
  };
  const { ui, elements } = setup(async () => ({ ok: true, json: () => data }));
  const report = vm.runInContext('key = "fixture"; provider = "statistics"; usageReport', ui);
  await report.refresh();
  assert.equal(elements.statsNoRouting.hidden, true);
  assert.equal(elements.statsRetries.hidden, true);
  assert.equal(elements.statsRefusals.hidden, false);
  const text = renderedText(elements.statsRefusalRows);
  assert.match(text, /Project & issue Model First declined Last declined Attempts/);
  assert.match(text, /vendis #3809 Opus 5\.5 Dec 21, 00:03 Dec 21, 00:39 6/);
  assert.match(text, /workers #3809 .* 2 Not measured Opus/);
  const [linked, plain] = elements.statsRefusalRows.children[0].children[1].children;
  const link = linked.children[0].children[0].children[0];
  assert.equal(link.href, "https://github.com/owner/example/issues/3809");
  assert.equal(link.target, "_blank");
  assert.equal(link.rel, "noopener noreferrer");
  assert.equal(plain.children[0].children[0].children.length, 0);
  report.close();
  assert.equal(elements.statsRefusalRows.children.length, 0);

  vm.runInContext('provider = "projects"', ui);
  projectDimensions(ui, elements);
  data.usage = [{ ...base, project_id: "one", project: "vendis", issue: 3809 }];
  data.projects = { available: true, rows: data.usage };
  await report.refresh();
  assert.equal(elements.projectRefusals.hidden, true);
  elements.projectRows.children[0].children[1].children[0].children[0].children[0].onclick();
  assert.equal(elements.projectRefusals.hidden, false);
  assert.match(renderedText(elements.projectRefusalRows), /vendis #3809 .* 6$/);
  assert.doesNotMatch(renderedText(elements.projectRefusalRows), /workers|Not measured/);
  data.refusals.shift();
  await report.refresh();
  assert.equal(elements.projectRefusals.hidden, true);
  assert.equal(elements.projectRefusalRows.children.length, 0);
});

test("5-hour warnings show each model's coverage, timing samples and unverified warnings without provider attempts", async () => {
  const data = {
    enabled: true, available: true, usage: [], quota: [], timing: [], routing: [],
    pacing: { warnings: [
      { model: "claude-opus-5-5", incidents: 5, warned: 3, missed: 1, unclear: 1, false_alarms: 1, unverified: 2,
        median_lead_seconds: 1440, median_first_error_seconds: 900, median_start_error_seconds: 480, median_end_error_seconds: 240, start_samples: 3, end_samples: 2, unknown_ends: 1 },
      { model: "claude-sonnet-5-5", incidents: 2, warned: 1, missed: 0, unclear: 1, false_alarms: 0, unverified: 0,
        median_lead_seconds: 3900, median_start_error_seconds: 0, start_samples: 1, end_samples: 0 },
      { model: "claude-haiku-5-5", incidents: 0, warned: 0, missed: 0, unclear: 0, false_alarms: 0, unverified: 1 },
    ] },
  };
  const { ui, elements } = setup(async () => ({ ok: true, json: () => data }));
  const report = vm.runInContext('key = "fixture"; provider = "statistics"; usageReport', ui);
  await report.refresh();
  assert.equal(elements.statsNoRouting.hidden, true);
  assert.equal(elements.statsWarnings.hidden, false);
  const text = renderedText(elements.statsWarningRows);
  assert.match(text, /Warned Missed Unclear incidents Lead time Start error End error False alarms Unverified warnings/);
  assert.match(text, /Opus 5\.5 3 1 1 24m 15m → 8m \(n=3\) 4m \(n=2\) 1 2/);
  assert.match(renderedText(elements.statsUnclearEnds), /Recovery time unknown for 1 of 5/);
  assert.match(text, /Sonnet 5\.5 1 0 1 1h 5m 0m \(n=1\) — 0 0/);
  assert.match(text, /Haiku 5\.5 0 0 0 — — — 0 1/);
  data.pacing = {};
  await report.refresh();
  assert.equal(elements.statsWarnings.hidden, true);
  assert.equal(elements.statsNoRouting.hidden, false);
});

test("worker queues, proxy 429s and cache returns keep separate counts and clear expired reports", async () => {
  const model = "claude-opus-5-5";
  const data = {
    enabled: true, available: true, usage: [{ ...base, success: 5 }], quota: [], timing: [],
    routing: [["pacing_hint", "generated", 5], ["pacing_hint", "confirmed", 3],
      ["pacing_hint", "canceled", 1], ["request_outcome", "pacing_429", 3]]
      .map(([kind, detail, events]) => ({ model, kind, detail, provider: "claude", events })),
    pacing: { checks: [{ model, total: 10, reduce: 3, hold: 1, uncertain: 4 }],
      retries: [{ model, kind: "prompt", responses: 8, jobs: 4, resumed: 2, failed: 0, canceled: 1,
        median_hint_seconds: 300, median_wait_seconds: 315 },
        { model, kind: "unknown", responses: 3, jobs: 0 }],
      endings: [{ model, completed: 1, quota_aborted: 1, other_aborted: 0 }],
      workers: [{ model, mode: "observe", queue: "issues", started: 8, would_defer: 3, deferred: 0,
        completed: 6, quota_aborted: 1, other_aborted: 0, delayed: 0, wait_seconds: 0 },
      { model, mode: "active", queue: "issues", started: 3, would_defer: 0, deferred: 2,
        completed: 1, quota_aborted: 0, other_aborted: 1, delayed: 2, wait_seconds: 130, median_seconds: 65 }] },
    cache_resumptions: [
      { gap: "150m_to_3h", account_change: "switched", previous_ttl: "5m", requests: 2, large: 1, read_tokens: 40, written_tokens: 20 },
      { gap: "3h_to_5h", account_change: "same", previous_ttl: "1h", requests: 1, large: 1, read_tokens: 0, written_tokens: 10 },
      { gap: "5h_to_7h", account_change: "switched", previous_ttl: "5m", requests: 2, large: 2, read_tokens: 0, written_tokens: 90 },
      { gap: "unknown", account_change: "unknown", previous_ttl: "unknown", requests: 3, large: 0, read_tokens: 10, written_tokens: 2 },
    ],
  };
  const { ui, elements } = setup(async () => ({ ok: true, json: () => data }));
  const report = vm.runInContext('key = "fixture"; provider = "statistics"; usageReport', ui);
  await report.refresh();
  assert.match(renderedText(elements.statsPacingNote), /6 of 10 model checks conclusive.*3 recommended fewer starts.*1 found no available account/);
  assert.match(renderedText(elements.statsHintNote), /3 confirmed · 1 canceled · 1 unknown/);
  assert.match(renderedText(elements.statsRetryRows), /Prompts 8 4 2 5m 0s 5m 15s 0 1 1/);
  assert.match(renderedText(elements.statsRetryNote), /3 responses without a matching ID/);
  assert.match(renderedText(elements.statsFinishedWorkers), /1 completed · 1 stopped by quota/);
  assert.match(renderedText(elements.statsWorkerRows), /Simulation 3 predicted — 8 6 1 0.*Active 2 1m 5s 3 1 0 1/);
  assert.match(renderedText(elements.statsPacingWaits), /Active 2 2m 10s 1m 5s —/);
  assert.match(renderedText(elements.statsResumeRows), /2h 30m to <3h 2 2 50% 40 20.*No comparison 3 —/);
  assert.match(renderedText(elements.statsResumeDetailRows), /Changed 5m 2 1 40 20/);
  assert.match(renderedText(elements.statsResumeDetailRows), /3h to <5h Same 1h 1 1 0 10.*5h to <7h Changed 5m 2 2 0 90/);
  data.pacing.workers = [];
  data.cache_resumptions = [];
  await report.refresh();
  assert.equal(elements.statsPacingMode.textContent, "No coordinator reports");
  assert.equal(elements.statsWorkerRows.hidden, true);
  assert.equal(elements.statsResumptions.hidden, true);
  data.pacing = {};
  data.routing = [];
  await report.refresh();
  assert.equal(elements.statsPacing.hidden, true);
  assert.equal(elements.statsRetries.hidden, true);
});
