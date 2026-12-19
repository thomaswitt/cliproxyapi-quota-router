"use strict";

// Local midnights bound days. Stepping by elapsed hours also covers 23/25-hour days.
function statisticsEdges(range, now = new Date(), from = "", through = "") {
  const end = new Date(now.getFullYear(), now.getMonth(), now.getDate() + (range === "yesterday" ? 0 : 1));
  const cursor = new Date(end);
  if (range === "custom") {
    const earliest = new Date(end);
    earliest.setDate(end.getDate() - 90);
    cursor.setTime(Date.parse(from + "T00:00:00"));
    end.setTime(Date.parse(through + "T00:00:00"));
    if (localDay(cursor) !== from || localDay(end) !== through || cursor < earliest || cursor > end || end > now)
      return [];
    end.setDate(end.getDate() + 1);
  } else {
    const days = range === "week" ? (now.getDay() + 6) % 7 + 1 : range === "month" ? now.getDate() : Number(range) || 1;
    cursor.setDate(end.getDate() - days);
  }
  const hourly = end - cursor < 27 * 3600000;
  const edges = [];
  while (cursor < end) {
    edges.push(+cursor / 1000);
    if (hourly) cursor.setTime(+cursor + 3600000);
    else cursor.setDate(cursor.getDate() + 1);
  }
  edges.push(+end / 1000);
  return edges;
}

function statisticsCSV({ edges, usage }) {
  const quote = value => {
    const str = String(value);
    const safe = /^\s*[=+@-]|^[\t\r\n]/.test(str) ? "'" + str : str;
    return '"' + safe.replaceAll('"', '""') + '"';
  };
  const rows = [["Start UTC", "End UTC (exclusive)", "Provider", "Account", "Model", "Attempts", "Failed",
    "New input", "Output", "Reasoning", "Cache read", "Cache write", "5m writes", "1h writes",
    "Total", "Priced attempts", "Estimated USD", "Comparable", "Switches"]];
  for (const row of usage) {
    const start = new Date(edges[row.slot] * 1000), end = new Date(edges[row.slot + 1] * 1000);
    const s = usageTotals([row]);
    rows.push([start.toISOString(), end.toISOString(), row.provider, row.account, row.model,
      s.attempts, s.failed, s.input, s.output, s.reasoning, s.read, s.write, s.short, s.long, s.total,
      s.priced, s.priced ? s.cost.toFixed(8) : "", s.continuations, s.switches]);
  }
  return rows.map(row => row.map(quote).join(",")).join("\r\n") + "\r\n";
}

function statisticsHeatmap({ edges, attempts_5m, coverage = [], through }, now) {
  if (through && now - through <= 75) now = Math.min(now, through);
  const cells = Array.from({ length: 168 }, () => ({ attempts: 0, covered: 0, elapsed: 0 }));
  let run = 0;
  for (const [index, count] of attempts_5m.entries()) {
    const start = edges[0] + index * 300, end = Math.min(start + 300, now);
    if (start >= now) break;
    const local = new Date(start * 1000);
    const cell = cells[(local.getDay() + 6) % 7 * 24 + local.getHours()];
    cell.attempts += count;
    cell.elapsed += end - start;
    while (run < coverage.length && coverage[run][1] <= start) run++;
    for (let i = run; i < coverage.length && coverage[i][0] < end; i++)
      cell.covered += Math.max(0, Math.min(end, coverage[i][1]) - Math.max(start, coverage[i][0]));
  }
  return cells;
}

function usageTotals(usage) {
  const sum = {
    attempts: 0, failed: 0, total: 0, input: 0, output: 0, read: 0, write: 0,
    short: 0, long: 0, reasoning: 0, switches: 0, continuations: 0, switchWrites: 0,
    missing: 0, cost: 0, priced: 0, unknown: 0, tracked: 0, shortReported: 0, longReported: 0,
  };
  for (const row of usage) {
    const attempts = row.success + row.failed;
    const tokens = tokenBreakdown(row);
    sum.attempts += attempts;
    sum.failed += row.failed;
    sum.total += row.total_tokens;
    sum.input += tokens.input;
    sum.output += tokens.output;
    sum.read += tokens.read;
    sum.write += tokens.write;
    sum.short += row.cache_creation_5m_tokens;
    sum.long += row.cache_creation_1h_tokens;
    sum.reasoning += row.reasoning_tokens;
    sum.tracked += row.tracked_requests || 0;
    sum.shortReported += row.cache_5m_reported || 0;
    sum.longReported += row.cache_1h_reported || 0;
    sum.switches += row.session_switches;
    sum.continuations += row.continuations;
    sum.switchWrites += row.switch_cache_creation_tokens;
    const missing = row.missing_tokens + (row.unitemized || 0);
    sum.missing += missing;
    const cost = estimateUSD(row, tokens);
    if (cost == null) sum.unknown += attempts - missing;
    else {
      sum.cost += cost;
      sum.priced += attempts - missing;
    }
  }
  return sum;
}

function usagePercentile(timing, metric) {
  const n = timing.reduce((sum, bin) => sum + bin[metric], 0);
  let remaining = Math.ceil(0.95 * n);
  if (n >= 20) {
    for (const bin of timing) {
      remaining -= bin[metric];
      if (remaining <= 0) return { n, ms: 2 ** (bin.bin / 16) };
    }
  }
  return { n, ms: null };
}

// Allow for the current minute's writer heartbeat, but never treat a pause as idle traffic.
function statisticsCoverage(edges, windows, now) {
  return edges.slice(0, -1).map((start, i) => {
    const end = Math.min(now, edges[i + 1]);
    if (start >= end) return "future";
    let seconds = 0;
    for (const [from, through] of windows)
      seconds += Math.max(0, Math.min(end, through) - Math.max(start, from));
    if (!seconds) return "missing";
    return end - start - seconds > (end === now ? 75 : 0) ? "partial" : "full";
  });
}

// A backup only serves unmet demand. It starts full and won't renew within
// the seven-day horizon, so add all deficits before rounding to whole plans.
function statisticsPlans(history, accounts, projection, now) {
  const tiers = new Map();
  function tier(name, weight) {
    const key = name + "/" + weight;
    if (!tiers.has(key)) tiers.set(key, { name, weight, windows: 0, seconds: 0, count: 0 });
    return tiers.get(key);
  }
  for (const row of history) {
    const t = tier(row.plan, row.weight);
    t.windows += row.windows;
    t.seconds += row.total_seconds;
  }
  const members = accounts.filter(poolMember);
  let weight = 0;
  for (const { plan } of members) {
    if (!plan?.name || !(plan.weight > 0)) continue;
    tier(plan.name, plan.weight).count++;
    weight += plan.weight;
  }
  const display = {};
  if (accounts.some(hasModelTraffic) && members.every(a => a.plan?.name && a.plan.weight > 0))
    weeklyPool(accounts, now, display, projection);
  const p = display.capacity;
  const plans = [...tiers.values()].sort((a, b) => b.weight - a.weight || a.name.localeCompare(b.name));
  if (!p || !(p.demand_per_day > 0) || !(p.unmet >= 0)) return { plans };
  const workweek = p.workweek;
  for (const t of plans) {
    if (!t.count) continue;
    // Both demand and unmet quota are in points of the original full pool.
    const points = 100 * t.weight / weight;
    const estimate = scenario => ({
      hours: 24 * points / scenario.demand_per_day,
      extra: scenario.unmet > 0 ? Math.max(1, Math.ceil(scenario.unmet / points - 1e-10)) : 0,
    });
    t.daily = estimate(p);
    if (workweek?.demand_per_day > 0 && workweek.unmet >= 0) t.workweek = estimate(workweek);
  }
  return { plans, projection: p };
}

function planLabel(name, weight) {
  return name === "Team" ? "Team " + weight + "x" : name;
}

// Keep the full set of model costs together. Every model contributes to the
// same observed quota delta, even when the user filters the usage table.
function planEquivalents(samples, plans = []) {
  const tiers = new Map();
  function tier(name, weight) {
    const key = name + "/" + weight;
    if (!tiers.has(key)) tiers.set(key, { name, weight, costs: [], models: new Map() });
    return tiers.get(key);
  }
  for (const { name, weight } of plans) {
    if (name && weight > 0) tier(name, weight);
  }
  for (const sample of samples) {
    const { provider, plan, weight, delta_points, usage } = sample;
    if (provider !== "claude" || !plan || !(weight > 0)) continue;
    const t = tier(plan, weight);
    if (!(delta_points >= 20 && delta_points <= 100) || !usage?.length) continue;
    const costs = usage.map(r => r.provider === provider && !r.missing_tokens && !r.unitemized ? estimateUSD(r) : null);
    if (costs.some(c => !Number.isFinite(c) || c <= 0)) continue;
    t.costs.push(costs.reduce((sum, c) => sum + c, 0) * 100 / delta_points);
    for (const [i, { model }] of usage.entries()) {
      t.models.set(model, (t.models.get(model) || 0) + costs[i]);
    }
  }
  return [...tiers.values()].sort((a, b) => b.weight - a.weight || a.name.localeCompare(b.name)).map(t => {
    const { name, weight, costs, models } = t;
    const n = costs.length, result = { name: planLabel(name, weight), n };
    if (!n) return result;
    costs.sort((a, b) => a - b);
    const total = [...models.values()].reduce((sum, c) => sum + c, 0);
    const mix = [...models].sort((a, b) => b[1] - a[1]).map(([model, cost]) => [model, cost / total]);
    const median = (costs[Math.floor((n - 1) / 2)] + costs[Math.floor(n / 2)]) / 2;
    if (n > 1) {
      result.min = costs[0];
      result.max = costs[n - 1];
    }
    return { ...result, median, mix };
  });
}

const usageReport = (() => {
  const compact = new Intl.NumberFormat("en-US", { notation: "compact", maximumFractionDigits: 2 });
  const usd = new Intl.NumberFormat("en-US", { style: "currency", currency: "USD" });
  const amount = (cost) => cost > 0 && cost < 0.01 ? "<$0.01" : usd.format(cost);
  const estimated = (sum) => sum.priced ? amount(sum.cost) + (sum.unknown || sum.missing ? "*" : "") : "—";
  const title = (d) => localDay(new Date(d * 1000));
  const stamp = (d) => date(d * 1000);
  const fmt = (n) => number.format(n);
  const share = s => {
    const prompt = s.input + s.read + s.write;
    return prompt ? pct(s.read / prompt * 100) : "—";
  };
  const filters = { provider: "", account: "", model: "" };
  let range = "today", metric = "total", group = "model";
  let report, pending;

  function groupRows(rows, key) {
    const groups = new Map();
    for (const row of rows) {
      const label = key(row);
      if (!groups.has(label)) groups.set(label, []);
      groups.get(label).push(row);
    }
    return groups;
  }

  function totals(sum) {
    const summary = byId("statsTotals");
    summary.replaceChildren();
    for (const [label, value, note, tone] of [
      ["Tokens", compact.format(sum.total), fmt(sum.total) + " incl. cache"],
      ["Provider attempts", fmt(sum.attempts), fmt(sum.failed) + " failed", failureTone(sum.failed, sum.attempts)],
      ["Cache read share", share(sum), compact.format(sum.read) + " tokens read"],
      ["Est. API cost", estimated(sum), fmt(sum.priced) + " of " + fmt(sum.attempts) + " attempts priced"],
    ]) {
      const cell = el("div");
      cell.append(el("span", label), el("strong", value), el("small", note, tone));
      summary.append(cell);
    }
    const notes = ["USD at base API rates from ccusage (2026-12-15). Subscription fees and request-specific pricing are excluded."];
    if (sum.unknown) notes.push(fmt(sum.unknown) + " attempts without a matching price.");
    if (sum.missing) notes.push(fmt(sum.missing) + " attempts without itemized token counts.");
    if (sum.priced && (sum.unknown || sum.missing)) notes.unshift("* Partial estimates.");
    byId("statsPricing").textContent = notes.join(" ");
  }

  function legendItem(name, color, total) {
    const item = el("span", name);
    item.style.setProperty("--model-color", color);
    item.append(el("b", total));
    return item;
  }

  function chart() {
    const { usage, edges, hourly } = report;
    const slots = edges.slice(0, -1).map(() => []);
    const legend = byId("statsLegend");
    legend.replaceChildren();
    const format = (v) => metric === "cost" ? amount(v) : fmt(v);
    const models = groupRows(usage, row => row.model);
    for (const [name, rows] of models) {
      const color = modelStyle(name).color;
      const sum = usageTotals(rows);
      const item = legendItem(name, color, metric === "cost" ? estimated(sum) : compact.format(sum[metric]));
      item.title = metric === "cost" ? estimated(sum) : format(sum[metric]);
      legend.append(item);
      for (const [slot, part] of groupRows(rows, r => r.slot)) {
        const value = usageTotals(part)[metric];
        if (value) slots[slot].push({ value, color, name });
      }
    }
    byId("statsChartTitle").textContent = hourly ? "Hourly usage" : "Daily usage";
    plotBars(byId("statsPlot"), slots, format, metric === "cost" ? amount : compact.format,
      metric === "cost" ? "No priced usage in this period." : "No recorded tokens in this period.");
  }

  function plotBars(plot, slots, format, tickLabel, empty, events = false) {
    const { edges, hourly, coverageBySlot } = report;
    const max = Math.max(...slots.map(items => items.reduce((total, item) => total + item.value, 0)));
    plot.replaceChildren();
    if (!max) {
      plot.append(el("small", empty));
      return;
    }
    const scale = el("div", undefined, "statsAxis");
    for (const n of [max, max / 2, 0])
      scale.append(el("span", events && !Number.isInteger(n) ? "" : tickLabel(n)));
    const columns = el("div", undefined, "statsColumns");
    const step = hourly ? 4 : Math.ceil(slots.length / 6);
    slots.forEach((items, i) => {
      const column = el("div", undefined, "statsColumn");
      const label = hourly ? stamp(edges[i]) : title(edges[i]);
      const notes = items.map(item => item.name + " · " + format(item.value));
      if (coverageBySlot[i] === "missing" || coverageBySlot[i] === "partial") {
        column.classList.add("incomplete");
        notes.push(coverageBySlot[i] === "missing" && !items.length ? "No recording" : "Partial recording");
      }
      const hint = [label, ...notes].join("\n");
      if (items.length) {
        column.setAttribute("role", "img");
        column.setAttribute("aria-label", hint);
      }
      if (events && items.length) {
        column.tabIndex = 0;
        column.setAttribute("data-hint", hint);
        if (i < slots.length / 2) column.classList.add("start");
      } else column.title = hint;
      for (const { value, color } of items) {
        const bar = el("i");
        bar.style.height = (100 * value / max) + "%";
        bar.style.background = color;
        column.append(bar);
      }
      if (i % step === 0 && i <= slots.length - step / 2) {
        const tick = el("span", hourly ? label.slice(11) : label);
        if (i % (step * 2)) tick.className = "minor";
        column.append(tick);
      }
      columns.append(column);
    });
    plot.append(scale, columns);
  }

  function breakdown() {
    const { usage, edges, sum } = report;
    const labels = { day: "Day", model: "Model", account: "Account" };
    const groups = groupRows(usage, r => group === "day" ? title(edges[r.slot]) : r[group]);
    const sorted = Array.from(groups, ([name, rows]) => [name, usageTotals(rows)]);
    sorted.sort(([a, x], [b, y]) => group === "day" ? b.localeCompare(a) : y.total - x.total);
    const table = el("table");
    const header = table.createTHead().insertRow();
    for (const name of [labels[group], "Attempts", "Failed", "New input", "Output", "Cache write", "Cache read", "Total", "Read share", "Est. API cost"])
      header.append(el("th", name));
    const body = table.createTBody();
    function line(parent, label, values) {
      const tr = parent.insertRow();
      const th = el("th", label);
      th.scope = "row";
      tr.append(th);
      for (const value of ["attempts", "failed", "input", "output", "write", "read", "total"]) {
        const tone = value === "failed" ? failureTone(values.failed, values.attempts) : "";
        tr.append(el("td", fmt(values[value]), tone));
      }
      tr.append(el("td", share(values)), el("td", estimated(values)));
    }
    for (const [name, values] of sorted) line(body, name, values);
    line(table.createTFoot(), "Total", sum);
    byId("statsTable").replaceChildren(table);
  }

  function details({ sum, timing }) {
    function duration(metric) {
      const { n, ms } = usagePercentile(timing, metric);
      const value = ms == null ? "—" : ms < 1000 ? Math.ceil(ms) + " ms" : fmt(ms / 1000) + " s";
      return value + " (n=" + fmt(n) + ")";
    }
    const panels = byId("statsDetails");
    panels.replaceChildren();
    function panel(name, entries) {
      const section = el("section"), list = el("dl");
      for (const [label, value, tone] of entries)
        list.append(el("dt", label), el("dd", value, tone));
      section.append(el("h3", name), list);
      panels.append(section);
    }
    const writes = [
      ["Cache reads", fmt(sum.read)],
      ["5-minute writes", fmt(sum.short)],
      ["1-hour writes", fmt(sum.long)],
    ];
    if (sum.write > sum.short + sum.long)
      writes.push(["Other writes", fmt(sum.write - sum.short - sum.long)]);
    panel("Cache tokens", writes);
    panel("Session continuity", [
      ["Comparable requests", fmt(sum.continuations)],
      ["Account switches", fmt(sum.switches), failureTone(sum.switches, sum.continuations)],
      ["Tokens written on switches", fmt(sum.switchWrites)],
    ]);
    panel("Performance", [
      ["P95 first token", duration("ttft")],
      ["P95 duration", duration("latency")],
      ["Reasoning tokens", fmt(sum.reasoning)],
    ]);
  }

  // On narrow screens the short comparison tables stack each row vertically.
  function stackLabels(table, header, body) {
    table.classList.add("statsStack");
    for (const row of body.children) {
      for (let i = 1; i < row.children.length; i++) {
        const cell = row.children[i];
        if (!(cell.colSpan > 1)) cell.setAttribute("data-label", header.children[i].textContent);
      }
    }
  }

  function observedShare(part, total) {
    if (!total) return "—";
    const rate = 100 * part / total;
    if (rate > 0 && rate < 0.01) return "<0.01%";
    if (rate > 99.99 && rate < 100) return ">99.99%";
    return pct(rate);
  }

  function requestOutcomes({ routing, request_outcome_since, request_outcome_partial, edges, coverageBySlot }) {
    const records = (routing || []).filter(r => r.kind === "request_outcome");
    const list = byId("statsRequestRows"), note = byId("statsRequestNote");
    byId("statsRequests").hidden = false;
    list.replaceChildren();
    list.hidden = !records.length;
    const notes = [];
    if (request_outcome_since > edges[0]) notes.push("Tracking since " + stamp(request_outcome_since) + ".");
    else if (!request_outcome_since && !records.length) notes.push("Proxy outcome tracking was unavailable for this period.");
    else if (request_outcome_partial || coverageBySlot.some(state => state === "missing" || state === "partial"))
      notes.push("Recording covered only part of this period.");
    if (!records.length && request_outcome_since) notes.push("No proxy outcomes recorded for these filters.");
    note.textContent = notes.join(" ");
    if (!records.length) return;
    const errors = {
      weekly_reserve_429: "weekly reserve (429)", weekly_exhausted_429: "weekly quota exhausted (429)",
      quota_unknown_503: "missing quota (503)", other_429: "other 429", other_503: "other 503",
      rejected: "other rejections", failed: "other failures",
    };
    const table = el("table"), header = table.createTHead().insertRow();
    table.setAttribute("aria-labelledby", "statsRequestTitle");
    for (const name of ["Provider", "Requests", "Succeeded", "Errors", "Error rate", "Canceled", "Unknown"])
      header.append(el("th", name));
    const body = table.createTBody();
    list.append(table);
    for (const provider of ["claude", "codex"]) {
      const counts = new Map(), count = key => counts.get(key) || 0;
      let total = 0;
      for (const row of records) {
        if (row.provider !== provider) continue;
        total += row.events;
        counts.set(row.detail, count(row.detail) + row.events);
      }
      if (!total) continue;
      const recovered = count("succeeded_after_gate"), succeeded = count("succeeded") + recovered;
      const failed = Object.keys(errors).reduce((n, key) => n + count(key), 0);
      const known = succeeded + failed, canceled = count("canceled");
      const tone = failureTone(failed, known);
      const name = provider === "claude" ? "Claude" : "Codex";
      const tr = body.insertRow(), th = el("th", name);
      th.scope = "row";
      tr.append(th, el("td", fmt(total)), el("td", fmt(succeeded)), el("td", fmt(failed), tone),
        el("td", observedShare(failed, known), tone),
        el("td", fmt(canceled)), el("td", fmt(total - known - canceled)));
      const parts = Object.entries(errors).filter(([key]) => count(key)).map(([key, label]) => fmt(count(key)) + " " + label);
      if (recovered) parts.push(fmt(recovered) + " succeeded after a quota block");
      if (parts.length) list.append(el("small", name + " · " + parts.join(" · ")));
    }
    stackLabels(table, header, body);
  }

  function cacheHealth({ usage, edges, cache_health, cache_health_since, cache_contexts, cache_context_since }) {
    const section = byId("statsCacheHealth");
    section.hidden = !usage.some(row => row.provider === "claude");
    if (section.hidden) return;
    const note = byId("statsCacheNote"), container = byId("statsCacheRows");
    const expanded = !!container.children[1]?.open;
    container.replaceChildren();
    byId("statsCacheTTL").hidden = true;
    if (!cache_health_since) {
      note.textContent = "Cache health tracking was unavailable for this period.";
      return;
    }
    note.textContent = cache_health_since > edges[0] ? "Tracking started " + stamp(cache_health_since) + "." : "";
    if (!cache_health?.some(row => row.eligible)) {
      note.textContent = (note.textContent + " No comparable Claude follow-ups for these filters.").trim();
      return;
    }
    const table = el("table");
    table.setAttribute("aria-labelledby", "statsCacheTitle");
    const header = table.createTHead().insertRow();
    for (const name of ["Pause · account", "Follow-ups", "Large writes", "Per 100", "Tokens written", "In large writes"])
      header.append(el("th", name));
    const body = table.createTBody();
    for (const idle of [false, true]) {
      for (const switched of [false, true]) {
        const row = cache_health.find(r => r.idle === idle && r.switched === switched);
        const tr = body.insertRow();
        const th = el("th", (idle ? "5 to <60 min" : "Under 5 min") + (switched ? " · Switched" : " · Same account"));
        th.scope = "row";
        tr.append(th);
        if (!row?.eligible) {
          const empty = el("td", "No comparable follow-ups");
          empty.colSpan = 5;
          tr.append(empty);
          continue;
        }
        const rate = 100 * row.large / row.eligible;
        tr.append(el("td", fmt(row.eligible)), el("td", fmt(row.large)), el("td", rate > 0 && rate < 0.01 ? "<0.01" : fmt(rate)),
          el("td", fmt(row.written_tokens)), el("td", fmt(row.large_tokens)));
      }
    }
    stackLabels(table, header, body);
    container.append(table);
    if (!cache_contexts?.length) {
      note.textContent = (note.textContent + " No write context recorded for these follow-ups.").trim();
      return;
    }
    if (cache_context_since > edges[0] && cache_context_since !== cache_health_since)
      note.textContent = (note.textContent + " Write context since " + stamp(cache_context_since) + ".").trim();
    cacheTTL(cache_contexts);
    container.append(cacheContextTable(cache_contexts, expanded));
  }

  // A missing subagentPromptCacheTtl can be intentional. For short-lived
  // agents, pricier 1h writes can outweigh all savings from longer reuse.
  // Show the gap distribution and evidence of expiry without recommending a TTL.
  function cacheTTL(contexts) {
    const list = byId("statsCacheTTL");
    const table = el("table"), header = table.createTHead().insertRow();
    table.setAttribute("aria-label", "Claude cache write tokens by session and TTL");
    for (const name of ["Session", "Follow-ups", "5m tokens", "1h tokens", "1h share", "Start gap ≥5m", "Possible expiry¹"])
      header.append(el("th", name));
    const body = table.createTBody();
    list.replaceChildren(table);
    list.hidden = false;
    for (const child of [true, false]) {
      const rows = contexts.filter(c => c.child === child);
      const sum = key => rows.reduce((n, r) => n + r[key], 0);
      const n = sum("eligible"), short = sum("short_tokens"), long = sum("long_tokens");
      const tr = body.insertRow(), th = el("th", child ? "With parent" : "No parent link");
      th.scope = "row";
      tr.append(th);
      if (!n) {
        const empty = el("td", "No comparable follow-ups");
        empty.colSpan = 6;
        tr.append(empty);
        continue;
      }
      const idle = rows.filter(c => c.idle).reduce((n, c) => n + c.eligible, 0);
      const possible = rows.filter(c => c.evidence === "possible_expiry");
      const writes = possible.reduce((n, c) => n + c.large, 0);
      const tokens = possible.reduce((n, c) => n + c.large_tokens, 0);
      tr.append(el("td", fmt(n)), el("td", short ? fmt(short) : "—"), el("td", long ? fmt(long) : "—"),
        el("td", observedShare(long, short + long)), el("td", fmt(idle) + " · " + observedShare(idle, n)),
        el("td", writes ? fmt(writes) + " · " + fmt(tokens) + " tokens" : "0"));
    }
    stackLabels(table, header, body);
    list.append(el("small", "Comparable follow-ups only. First turns are excluded. Parent links include subagents and forks. The 1h share uses tokens with a reported TTL."),
      el("small", "¹ Large writes on the same account after at least 5 minutes idle following a 5-minute write. Actual cache misses and savings are unknown."));
  }

  function cacheContextTable(contexts, expanded) {
    const labels = {
      same_account: "Same · unexplained", overlap: "Same · overlapping requests",
      possible_expiry: "Same · possible expiry", previous_auth_failure: "Switch · 401 or 403",
      previous_rate_limit: "Switch · 429", previous_upstream_error: "Switch · server error",
      previous_weekly_exhausted: "Switch · weekly limit", previous_five_hour_exhausted: "Switch · 5-hour limit",
      previous_reserve: "Switch · reserve",
    };
    const details = el("details");
    details.open = expanded;
    const table = el("table");
    table.setAttribute("aria-label", "Claude cache write context");
    const header = table.createTHead().insertRow();
    for (const name of ["Observation", "Model · session", "Start gap", "Prior TTL", "Large / follow-ups", "Large tokens", "5m / 1h tokens"])
      header.append(el("th", name));
    const body = table.createTBody();
    let same = 0, total = 0;
    for (const c of contexts) {
      total += c.large_tokens;
      if (["same_account", "overlap", "possible_expiry"].includes(c.evidence)) same += c.large_tokens;
      const tr = body.insertRow();
      const th = el("th", labels[c.evidence] || "Switch · unknown");
      th.scope = "row";
      tr.append(th, el("td", c.model + (c.child ? " · Child" : " · No parent")),
        el("td", c.idle ? "5 to <60 min" : "Under 5 min"), el("td", c.previous_ttl),
        el("td", fmt(c.large) + " / " + fmt(c.eligible)), el("td", fmt(c.large_tokens)),
        el("td", (c.short_tokens ? fmt(c.short_tokens) : "—") + " / " + (c.long_tokens ? fmt(c.long_tokens) : "—")));
    }
    stackLabels(table, header, body);
    const share = total ? " · " + pct(100 * same / total) + " of large-write tokens on the same account" : "";
    details.append(el("summary", "Write context" + share), table,
      el("small", "Prior TTL uses only the preceding successful request’s writes. Possible expiry requires a 5-minute TTL and at least 5 minutes idle after completion. Switches show the previous account’s observed limit or an error on the same retry chain. The actual cause can differ."),
      el("small", "Child includes forks. No parent means the host supplied no parent link. The last column counts reported 5-minute and 1-hour writes across all comparable follow-ups. A dash means no positive count was reported."));
    return details;
  }

  function bindings({ bindings, restore_supported }) {
    byId("statsBindings").hidden = !bindings;
    if (!bindings) return;
    const container = byId("statsBindingRows");
    const note = byId("statsBindingNote");
    if (!bindings.length) {
      container.replaceChildren();
      note.textContent = "No bindings saved in the last hour.";
      return;
    }
    const table = el("table");
    table.setAttribute("aria-labelledby", "statsBindingsTitle");
    const header = table.createTHead().insertRow();
    for (const name of ["Account", "Saved", "Restored", "Last used"]) header.append(el("th", name));
    function line(parent, name, saved, restored, lastUsed) {
      const tr = parent.insertRow();
      const th = el("th", name);
      th.scope = "row";
      tr.append(th, el("td", fmt(saved)), el("td", restore_supported ? fmt(restored) : "—"),
        el("td", stamp(lastUsed)));
    }
    const body = table.createTBody();
    let total = 0, recovered = 0, latest = 0;
    for (const row of bindings) {
      line(body, row.account, row.saved, row.restored, row.last_used);
      total += row.saved;
      recovered += row.restored || 0;
      latest = Math.max(latest, row.last_used);
    }
    line(table.createTFoot(), "Total", total, recovered, latest);
    container.replaceChildren(table);
    note.textContent = "One binding per session and model. " + (restore_supported
      ? "Restored shows how many the proxy recovered since startup."
      : "This proxy does not report restores.");
  }

  function bindingEvents({ usage, restores, edges, hourly, restore_since, restore_partial }) {
    const show = restores && (usage.length || restores.length);
    byId("statsEvents").hidden = !show;
    if (!show) return;
    byId("statsEventTitle").textContent = hourly ? "Hourly binding events" : "Daily binding events";
    const slots = edges.slice(0, -1).map(() => []);
    const legend = byId("statsEventLegend");
    legend.replaceChildren();
    for (const [name, rows, key, color] of [
      [filters.model ? "Restores (all models)" : "Restores", restores, "restored", "#77d5eb"],
      ["Account switches", usage, "session_switches", "#b6a2ff"],
    ]) {
      let total = 0;
      for (const [slot, group] of groupRows(rows, r => r.slot)) {
        const value = group.reduce((n, r) => n + r[key], 0);
        if (value) slots[slot].push({ value, color, name });
        total += value;
      }
      const unavailable = key === "restored" && !total && (!restore_since || restore_since >= edges.at(-1));
      legend.append(legendItem(name, color, unavailable ? "—" : fmt(total)));
    }
    plotBars(byId("statsEventPlot"), slots, fmt, fmt, "No binding events recorded in this period.", true);
    byId("statsEventNote").textContent = !restore_since
      ? (restores.length ? "Restore history may be incomplete." : "Restore history is unavailable.")
      : restore_partial ? "Restore tracking was unavailable for part of this period."
      : restore_since > edges[0] ? "Restores before " + stamp(restore_since) + " may be incomplete." : "";
  }

  const recoveryKinds = ["quota_wait", "retry_success", "five_hour_reading", "reserve_reading"];

  function recovery({ routing, cache_context_since, edges }) {
    const records = (routing || []).filter(r => recoveryKinds.includes(r.kind));
    const section = byId("statsRecovery"), list = byId("statsRecoveryRows");
    section.hidden = !records.length;
    list.replaceChildren();
    if (section.hidden) return;
    const table = el("table"), header = table.createTHead().insertRow();
    for (const name of ["Provider", "Successful waits", "Fallbacks after waiting", "Successful retries", "5h unknown", "Reserve ≥5m old or missing"])
      header.append(el("th", name));
    const body = table.createTBody();
    list.append(table);
    for (const provider of ["claude", "codex"]) {
      const rows = records.filter(r => r.provider === provider);
      if (!rows.length) continue;
      const count = (kind, detail) => rows.reduce((n, r) =>
        n + (r.kind === kind && (!detail || r.detail === detail) ? r.events : 0), 0);
      const ratio = (value, total) => total ? fmt(value) + " of " + fmt(total) : "—";
      const waits = count("quota_wait"), five = count("five_hour_reading"), weekly = count("reserve_reading");
      const name = provider === "claude" ? "Claude" : "Codex";
      const tr = body.insertRow();
      tr.append(el("th", name), el("td", ratio(count("quota_wait", "succeeded"), waits)),
        el("td", ratio(count("quota_wait", "fallback_succeeded"), waits)),
        el("td", fmt(count("retry_success"))), el("td", ratio(count("five_hour_reading", "unknown"), five)),
        el("td", ratio(weekly - count("reserve_reading", "under_5m"), weekly)));
      const parts = [];
      for (const [kind, label, labels] of [
        ["quota_wait", "Other waits", { failed: "failed", canceled: "canceled", rejected: "rejected", unknown: "unclassified" }],
        ["retry_success", "Retried after", null],
        ["five_hour_reading", "5h", { measured: "measured", absent: "no window reported", unknown: "unknown" }],
        ["reserve_reading", "Reserve", { under_5m: "<5m", "5m_to_1h": "5m to <1h", at_least_1h: "≥1h", missing: "missing" }],
      ]) {
        const keys = labels ? Object.keys(labels) : [...new Set(rows.filter(r => r.kind === kind).map(r => r.detail))];
        const details = keys.filter(k => count(kind, k)).map(k => fmt(count(kind, k)) + " " + (labels?.[k] || k.replaceAll("_", " ")));
        if (details.length) parts.push(label + " · " + details.join(", "));
      }
      if (parts.length) list.append(el("small", name + " · " + parts.join(" · ")));
    }
    stackLabels(table, header, body);
    if (filters.model) list.append(el("small", "Waits and coverage use the requested model. Retries use the response model when available. Aliases may differ."));
    if (cache_context_since > edges[0]) list.append(el("small", "Tracking since " + stamp(cache_context_since) + "."));
  }

  function routing({ routing, routing_since, outcome_coverage, edges }) {
    routing = routing?.filter(r => !recoveryKinds.includes(r.kind) && !["reset_comparison", "reset_excluded", "request_outcome"].includes(r.kind));
    byId("statsRouting").hidden = !routing?.length;
    if (!routing?.length) return;
    const count = (kind, detail) => routing.reduce((n, r) =>
      n + (r.kind === kind && (!detail || detail === r.detail) ? r.events : 0), 0);
    const evaluated = count("evaluation");
    const suggested = evaluated - count("evaluation", "native");
    const results = count("outcome");
    const summary = [];
    if (evaluated) summary.push(fmt(evaluated) + " evaluated", fmt(suggested) + " recommended");
    if (results) summary.push(fmt(count("outcome", "applied")) + " applied of " + fmt(results) + " host reports");
    if (count("return")) summary.push(fmt(count("return") - count("return", "changed")) + " of " + fmt(count("return")) + " returning bindings on the same account");
    if (count("switch")) summary.push(fmt(count("switch")) + " serving account switches");
    if (count("failure")) summary.push(fmt(count("failure")) + " failed attempts");
    byId("statsRouteSummary").textContent = summary.join(" · ");
    const table = el("table");
    const header = table.createTHead().insertRow();
    for (const name of ["Event", "Observation", "Provider", "From", "Account", "Model", "Count"])
      header.append(el("th", name));
    const body = table.createTBody();
    for (const r of routing) {
      const tr = body.insertRow();
      for (const v of [r.kind, r.detail.replaceAll("_", " "), r.provider, r.previous, r.account, r.model, fmt(r.events)])
        tr.append(el("td", v || "—"));
    }
    byId("statsRouteRows").replaceChildren(table);
    const note = routing_since > edges[0] ? "Tracking since " + stamp(routing_since) + ". " : "";
    const coverage = outcome_coverage === "unavailable"
      ? "The host could not report binding outcomes during this period."
      : (outcome_coverage === "partial" ? "The host supported outcome reporting for only part of this period. " : "") +
        "Host reports can be missing or delayed.";
    byId("statsRouteNote").textContent = note + coverage + " Switches record the serving account. A temporary fallback can count twice. Prior limits alone cannot establish the cause.";
  }

  function resetComparison({ routing, quota_summary, filters, edges, cache_health_since }, live) {
    const list = byId("statsResetRows");
    list.replaceChildren();
    // Advisor decisions have no model or selected account dimension.
    if (filters.account || filters.model) {
      byId("statsReset").hidden = true;
      return;
    }
    for (const provider of ["claude", "codex"]) {
      if (filters.provider && filters.provider !== provider) continue;
      const events = (routing || []).filter(r => r.kind === "reset_comparison" && r.provider === provider);
      const exclusions = (routing || []).filter(r => r.kind === "reset_excluded" && r.provider === provider);
      const accounts = live?.accounts.filter(a => a.provider === provider) ?? [];
      const plan = statisticsPlans([], accounts, live?.data.capacity?.[provider], Date.now()).projection;
      const resets = (quota_summary || []).filter(s => s.provider === provider).flatMap(s => s.resets);
      if (!events.length && !exclusions.length && !plan?.reset_first && !resets.length) continue;
      const measured = resets.length ? fmt(resets.filter(r => r.unused_pct > 0).length) + " of " +
        fmt(resets.length) + " measured resets left quota unused" : "No measured resets in this period";
      const heading = el("div", undefined, "planHeading");
      heading.append(el("strong", provider === "claude" ? "Claude" : "Codex"), el("small", measured));
      list.append(heading);
      const count = detail => events.reduce((n, r) => n + (r.detail === detail ? r.events : 0), 0);
      const changed = count("different"), deferred = count("native_different");
      const info = [];
      if (changed + count("same")) info.push(fmt(changed) + " of " + fmt(changed + count("same")) + " recommendations would differ");
      if (deferred + count("native_same")) info.push("Host decides · " + fmt(deferred) + " of " +
        fmt(deferred + count("native_same")) + " would differ from the priority leader");
      if (count("tie")) info.push(fmt(count("tie")) + " priority ties excluded");
      // Both counters started with the same history writer in v0.6.0-pre1.
      const since = cache_health_since > edges[0] ? "Tracking since " + stamp(cache_health_since) + ". " : "";
      const empty = cache_health_since ? "No eligible comparisons recorded in this period." :
        "Comparison tracking was unavailable for this period.";
      list.append(el("small", since + (info.join(" · ") || empty)));
      if (exclusions.length) {
        const reasons = {
          none_available: "no available account", only_one: "one available account", missing_reset: "missing weekly reset",
          short_runway: "under 60 min left", five_hour_unknown: "unknown 5h window", weekly_stale: "stale weekly reading",
          missing_pace: "insufficient pace data",
        };
        list.append(el("small", "Skipped · " + exclusions.map(r => fmt(r.events) + " " +
          (reasons[r.detail] || r.detail.replaceAll("_", " "))).join(" · ")));
        list.append(el("small", "One reason per decision. The host omits single-candidate decisions and earlier model exclusions."));
      }
      const alt = plan?.reset_first;
      if (!alt) {
        list.append(el("small", "7-day simulation unavailable."));
        continue;
      }
      const table = el("table");
      const header = table.createTHead().insertRow();
      for (const name of ["Next 7 days · simulated", "Unused at resets", "Unmet demand", "Time in gaps"])
        header.append(el("th", name));
      const body = table.createTBody();
      const seconds = plan.gaps.reduce((s, g) => s + (Date.parse(g.end) - Date.parse(g.start)) / 1000, 0);
      const points = n => (n > 0 && n < 0.01 ? "<0.01" : fmt(n)) + " pts";
      for (const [label, scenario, duration] of [["Priority first", plan, seconds], ["Reset first", alt, alt.gap_seconds]]) {
        const row = body.insertRow();
        row.append(el("th", label), el("td", points(scenario.unused)), el("td", points(scenario.unmet)),
          el("td", duration > 0 ? (duration < 60 ? "<1m" : timeUntil(duration * 1000, 0)) : "None"));
      }
      stackLabels(table, header, body);
      list.append(table);
    }
    byId("statsReset").hidden = !list.children.length;
  }

  function availability({ quota_summary }) {
    byId("statsAvailability").hidden = !quota_summary?.length;
    if (!quota_summary?.length) return;
    const table = el("table");
    const header = table.createTHead().insertRow();
    for (const label of ["Account", "Available", "5-hour limit", "Weekly limit", "Reserve", "Unavailable", "Disabled", "Unknown", "Unused at reset"])
      header.append(el("th", label));
    const body = table.createTBody();
    for (const item of quota_summary) {
      const tr = body.insertRow();
      tr.append(el("th", item.account));
      for (const state of ["available", "five_hour", "weekly", "reserve", "unavailable", "disabled", "unknown"]) {
        const t = item.seconds[state];
        const tone = { available: "metric-good", weekly: "metric-bad", five_hour: "metric-warn" }[state];
        tr.append(el("td", t ? (t < 60 ? "<1m" : timeUntil(t * 1000, 0)) : "—", t && tone));
      }
      const cell = el("td", item.resets.length ? "" : "—");
      for (const point of item.resets) {
        const text = el("div", stamp(point.at) + " · " + pct(point.unused_pct));
        text.title = "Measured " + Math.ceil(point.age_seconds / 60) + " min before reset";
        cell.append(text);
      }
      tr.append(cell);
    }
    byId("statsAvailabilityRows").replaceChildren(table);
  }

  function planFooter(table, projection, hours) {
    const foot = table.createTFoot();
    function metric(label) {
      const row = foot.insertRow();
      const title = el("th", label);
      title.scope = "row";
      title.colSpan = 2;
      row.append(title);
      return (text = "—", tone) => {
        const cell = el("td", text, tone);
        cell.colSpan = 2;
        row.append(cell);
      };
    }
    const gaps = metric("Pool gaps"), first = metric("First gap at current pace");
    const pace = metric("Sustainable pace"), reduction = metric("Required reduction");
    for (const scenario of [projection.workweek, projection]) {
      const intervals = scenario?.gaps;
      if (intervals?.length) {
        const duration = intervals.reduce((sum, g) => sum + (Date.parse(g.end) - Date.parse(g.start)), 0);
        gaps(intervals.length + (intervals.length === 1 ? " gap · " : " gaps · ") + hours(duration / 3600000), "metric-warn");
        first(date(intervals[0].start));
      } else {
        gaps(intervals ? "None" : "—", intervals && "metric-good");
        first(intervals ? "None" : "—");
      }
      const factor = scenario?.gap_free_factor;
      if (!Number.isFinite(factor) || factor < 0) {
        pace();
        reduction();
        continue;
      }
      // Round down once in tenths of a percentage point so the cut rounds up.
      const tenths = Math.floor(factor * 1000);
      const tone = factor >= 1 ? "metric-good" : factor === 0 ? "metric-bad" : "metric-warn";
      pace(factor > 0 && !tenths ? "<0.1%" : pct(tenths / 10), tone);
      reduction(pct(Math.max(0, 1000 - tenths) / 10), tone);
    }
  }

  function planLifetime({ plan_lifetimes = [], filters, accounts }, live) {
    const section = byId("statsPlans");
    const list = byId("statsPlanRows");
    const basis = byId("statsPlanBasis");
    basis.hidden = true;
    list.replaceChildren();
    const hours = n => n < 0.1 ? "<0.1 h" : n.toFixed(1) + " h";
    for (const provider of ["claude", "codex"]) {
      if (filters.provider && filters.provider !== provider ||
          filters.account && accounts?.[filters.account] !== provider) continue;
      const { plans, projection } = statisticsPlans(
        plan_lifetimes.filter(r => r.provider === provider),
        live?.accounts.filter(a => a.provider === provider) ?? [],
        live?.data.capacity?.[provider], Date.now());
      if (!plans.length) continue;
      const header = el("div", undefined, "planHeading");
      header.append(el("strong", provider === "claude" ? "Claude" : "Codex"));
      if (projection) {
        basis.hidden = false;
        header.append(el("small", date(projection.start) + " → " + date(projection.end)));
      } else header.append(el("small", "Weekly forecast unavailable"));
      const table = el("table");
      const head = table.createTHead();
      const labels = head.insertRow(), metrics = head.insertRow();
      for (const name of ["Plan", "Avg. to 100%"]) {
        const label = el("th", name);
        label.rowSpan = 2;
        labels.append(label);
      }
      for (const [days, schedule] of [["5 days", "Mon–Fri"], ["7 days", "Mon–Sun"]]) {
        const label = el("th", days, "planSchedule");
        label.colSpan = 2;
        label.append(el("small", schedule));
        labels.append(label);
        metrics.append(el("th", "At pool pace"), el("th", "Extra plans"));
      }
      const body = table.createTBody();
      for (const t of plans) {
        const tr = body.insertRow();
        const name = planLabel(t.name, t.weight);
        const observed = t.windows ? hours(t.seconds / t.windows / 3600) : "—";
        const avg = el("td", observed);
        if (t.windows) avg.append(el("small", " (n=" + fmt(t.windows) + ")"));
        tr.append(el("th", name), avg);
        for (const scenario of [t.workweek, t.daily]) {
          const pace = !scenario ? "—" : scenario.hours >= 168 ? "≥168 h" : hours(scenario.hours);
          const extra = el("td");
          extra.append(!scenario ? el("span", "—") : scenario.extra ?
            el("strong", "+" + fmt(scenario.extra), "metric-warn") : el("strong", "0", "metric-good"));
          tr.append(el("td", pace), extra);
        }
      }
      if (projection) planFooter(table, projection, hours);
      list.append(header, table);
      if (!plans.some(t => t.windows))
        list.append(el("small", "No measured time to 100% for these dates and accounts."));
    }
    section.hidden = !list.children.length;
  }

  function planValue({ plan_equivalents, filters, accounts }, live) {
    const panel = byId("statsEquivalent");
    panel.hidden = true;
    if (!plan_equivalents || (filters.provider && filters.provider !== "claude") ||
        (filters.account && accounts?.[filters.account] !== "claude")) return;
    const known = [];
    for (const a of live?.accounts || []) {
      if (a.provider === "claude" && a.plan && !a.disabled && (!filters.account || filters.account === label(a))) known.push(a.plan);
    }
    const tiers = planEquivalents(plan_equivalents, known);
    if (!tiers.length && !Object.values(accounts || {}).includes("claude")) return;
    panel.hidden = false;
    const list = byId("statsEquivalentRows");
    list.replaceChildren();
    byId("statsEquivalentNote").textContent = "Last 90 days · All Claude models · " +
      (tiers.some(t => t.n) ? "Estimated API cost for a full weekly allowance." : "Waiting for a qualifying account-week.");
    if (!tiers.length) return;
    const table = el("table");
    table.setAttribute("aria-labelledby", "statsEquivalentTitle");
    const header = table.createTHead().insertRow();
    for (const name of ["Plan", "Account-weeks", "Median / week", "Range", "Model mix by API cost"]) header.append(el("th", name));
    const body = table.createTBody();
    for (const t of tiers) {
      const row = body.insertRow(), mix = el("td");
      for (const [model, fraction] of t.mix || []) {
        const entry = el("span", model.replace(/^claude-/, "") + " " + (fraction < .0001 ? "<0.01%" : pct(fraction * 100)));
        entry.title = model;
        mix.append(entry);
      }
      if (!t.mix) mix.textContent = "—";
      const weekly = el("td", t.n ? amount(t.median) : "—");
      if (t.n > 0 && t.n < 3) weekly.append(el("span", "Preliminary", "preliminary"));
      row.append(el("th", t.name), el("td", fmt(t.n)), weekly,
        el("td", t.n > 1 ? amount(t.min) + " – " + amount(t.max) : "—"), mix);
    }
    stackLabels(table, header, body);
    list.append(table);
  }

  function adaptiveShare(v) {
    if (v === 0) return "0% (full fallback)";
    if (v < 0.0001) return "<0.01%";
    if (v > 0.9999 && v < 1) return ">99.99%";
    return pct(v * 100);
  }

  function adaptiveComparison(item, provider, scores) {
    byId("statsAdaptive").hidden = false;
    const error = n => n !== 0 && Math.abs(n) < 0.01 ? n.toPrecision(2) : fmt(n);
    const mae = s => error(s.baseline_mae) + " → " + error(s.candidate_mae);
    const signed = n => (n > 0 ? "+" : "") + error(n);
    const lines = scores.filter(s => s.period === "all").map(s =>
      s.hours + "h " + mae(s) + " pts (n=" + fmt(s.samples) + (s.coverage === 0 ? " · full fallback" : "") + ")");
    item.append(el("small", lines.length ? "Paired MAE · current → adaptive · " + lines.join("   /   ") :
      "Waiting for paired forecast readings."));
    if (!scores.length) return;
    const table = el("table");
    table.setAttribute("aria-label", provider + " paired forecast errors in pool percentage points");
    const header = table.createTHead().insertRow();
    for (const name of [provider, "Ahead", "Pairs", "Adaptive share", "MAE · current → adaptive", "Bias · current → adaptive", "Forecast starts"])
      header.append(el("th", name));
    const body = table.createTBody();
    for (const [period, label] of [["all", "All"], ["weekday", "Weekdays"], ["weekend", "Weekends"]]) {
      const rows = scores.filter(s => s.period === period);
      if (!rows.length) {
        const empty = el("td", "No paired forecasts");
        empty.colSpan = 6;
        body.insertRow().append(el("th", label), empty);
      }
      for (const s of rows) {
        const range = stamp(s.first_at) + (s.last_at !== s.first_at ? " – " + stamp(s.last_at) : "");
        body.insertRow().append(el("th", label), el("td", s.hours + "h"), el("td", fmt(s.samples)),
          el("td", adaptiveShare(s.coverage)), el("td", mae(s)),
          el("td", signed(s.baseline_bias) + " → " + signed(s.candidate_bias)), el("td", range));
      }
    }
    byId("statsAdaptiveRows").append(table);
  }

  function outageAccuracy(item, score, expanded) {
    const elapsed = seconds => {
      if (seconds === 0) return "0m";
      if (seconds < 60) return "<1m";
      const minutes = Math.round(seconds / 60);
      return minutes < 60 ? minutes + "m" : Math.floor(minutes / 60) + "h" + (minutes % 60 ? " " + minutes % 60 + "m" : "");
    };
    const details = el("details"), summary = el("summary", "First weekly gap · ");
    details.id = "outage-" + score.provider;
    details.open = expanded.has(details.id);
    const n = score.warned + score.missed;
    if (score.warned)
      summary.append(el("span", elapsed(score.mae_seconds) + " mean timing error · " + elapsed(score.lead_seconds) + " mean warning · "));
    if (n || score.false_alarms) {
      summary.append(el("span", fmt(score.warned) + " of " + fmt(n) + " warned", n && !score.missed ? "metric-good" : ""),
        el("span", " · " + fmt(score.missed) + " missed", score.missed ? "metric-bad" : ""),
        el("span", " · " + fmt(score.false_alarms) + (score.false_alarms === 1 ? " false alarm" : " false alarms"), score.false_alarms ? "metric-warn" : ""));
    } else summary.append(el("span", "Waiting for a confirmed gap or a full warning window"));
    details.append(summary);
    if (score.warned) details.append(el("small", fmt(score.optimistic) + " too optimistic (later than actual) · " +
      fmt(score.pessimistic) + " too pessimistic (earlier) · " + fmt(score.warned - score.optimistic - score.pessimistic) + " on time"));
    if (score.recent?.length) {
      const table = el("table"), header = table.createTHead().insertRow(), body = table.createTBody();
      table.setAttribute("aria-label", "Latest weekly gap warnings and outcomes");
      for (const name of ["Outcome", "First warning", "Predicted start", "Observed start", "Warning time", "Predicted length", "Observed length"])
        header.append(el("th", name));
      for (const e of score.recent) {
        const label = !e.start ? "False alarm" : !e.warning ? "Missed" : e.projected === e.start ? "On time" :
          elapsed(Math.abs(e.projected - e.start)) + (e.projected > e.start ? " late" : " early");
        body.insertRow().append(el("th", label, !e.start ? "metric-warn" : !e.warning ? "metric-bad" : ""),
          ...[e.warning, e.projected, e.start].map(t => el("td", t ? stamp(t) : "—")),
          el("td", e.warning && e.start ? elapsed(e.start - e.warning) : "—"),
          el("td", e.gap_end > e.projected ? elapsed(e.gap_end - e.projected) : "—"),
          el("td", e.through > e.start ? (e.recovered ? "" : "≥ ") + elapsed(e.through - e.start) : "—"));
      }
      stackLabels(table, header, body);
      const scroll = el("div", undefined, "statsScroll");
      scroll.append(table);
      details.append(scroll);
    }
    details.append(el("small", "First hourly warning of a gap within 24h, counted once per observed gap. " +
      "All eligible accounts must hit their weekly limit or reserve. Five-hour limits alone do not count. " +
      "A miss requires a prior forecast. False alarms require 24h of continuous availability and count once per 24h. " +
      "Pool changes and missing coverage end comparisons. Latest 10 outcomes shown. ≥ means recovery was not observed."));
    item.append(details);
  }

  function forecasts({ pool_history, forecast_scores, adaptive_scores, outage_scores }) {
    byId("statsAdaptive").hidden = true;
    byId("statsAdaptiveRows").replaceChildren();
    const list = byId("statsForecastRows");
    const expanded = new Set([...list.children].flatMap(row => [...row.children].filter(c => c.open).map(c => c.id)));
    list.replaceChildren();
    const outages = new Map((outage_scores || []).map(s => [s.provider, s]));
    for (const sample of pool_history || []) {
      const scores = (forecast_scores || []).filter(r => r.provider === sample.provider);
      const latest = stamp(sample.at) + " · " + pct(sample.remaining) + " usable";
      const horizon = s => (s.mode ? s.mode + " · " : "") + s.hours + "h";
      const lines = scores.map(s => horizon(s) + " · " + s.mae.toFixed(1) + " pts (n=" + fmt(s.samples) + ")");
      const item = el("div");
      const provider = sample.provider === "claude" ? "Claude" : "Codex";
      const current = el("span", " · " + (lines.join("   /   ") || "Waiting for comparable readings"));
      if (scores.length) current.title = scores.map(s => horizon(s) + " · actual minus forecast " + s.bias.toFixed(1) + " pts").join("\n");
      const covered = Number.isFinite(sample.adaptive_coverage);
      item.append(el("strong", provider), current,
        el("small", "Last snapshot " + latest + (sample.empty_at ? " · projected limit " + stamp(sample.empty_at) : "") +
          (covered ? " · 24h adaptive share " + adaptiveShare(sample.adaptive_coverage) : "")));
      const pairs = (adaptive_scores || []).filter(r => r.provider === sample.provider && r.samples > 0);
      if (covered || pairs.length) adaptiveComparison(item, provider, pairs);
      if (outages.has(sample.provider)) outageAccuracy(item, outages.get(sample.provider), expanded);
      outages.delete(sample.provider);
      list.append(item);
    }
    for (const score of outages.values()) {
      if (!score.recent?.length) continue;
      const item = el("div");
      item.append(el("strong", score.provider === "claude" ? "Claude" : "Codex"));
      outageAccuracy(item, score, expanded);
      list.append(item);
    }
    byId("statsForecast").hidden = !list.children.length;
  }

  function quota(id, quota = []) {
    const { edges } = report;
    const tone = used => id === "statsFiveHour" && used >= 75 ? "metric-warn" : remainingTone(100 - used);
    byId(id).hidden = !quota.length;
    const container = byId(id + "Rows");
    container.replaceChildren();
    for (const [name, points] of groupRows(quota, r => r.account)) {
      const row = el("div", undefined, "quotaTrend");
      const bars = el("div");
      bars.style.gridTemplateColumns = "repeat(" + (edges.length - 1) + ", 1fr)";
      let previous;
      for (const point of points) {
        const bar = el("i", undefined, tone(point.used));
        bar.style.gridColumn = point.slot + 1;
        bar.style.height = Math.max(5, 100 - point.used) + "%";
        bar.title = stamp(point.at) + " · " + pct(100 - point.used) + " left · Resets " + stamp(point.reset);
        if (previous && point.at >= previous.reset) bar.classList.add("afterReset");
        bars.append(bar);
        previous = point;
      }
      const latest = el("b", pct(100 - previous.used), tone(previous.used));
      latest.title = "Last reading " + stamp(previous.at);
      row.append(el("span", name), bars, latest);
      container.append(row);
    }
  }

  function heatmap() {
    byId("statsHeat").hidden = !report.attempts_5m?.length;
    if (!report.attempts_5m?.length) return;
    const grid = byId("statsHeatGrid");
    const cells = statisticsHeatmap(report, Math.floor(Date.now() / 1000));
    const peak = Math.max(1, ...cells.map(c => c.attempts));
    grid.replaceChildren(el("span"));
    for (let h = 0; h < 24; h++) grid.append(el("span", h % 3 ? "" : twoDigits(h)));
    cells.forEach(({ attempts, covered, elapsed }, i) => {
      const day = ["Mon", "Tue", "Wed", "Thu", "Fri", "Sat", "Sun"][Math.floor(i / 24)];
      const hour = i % 24;
      if (!hour) grid.append(el("span", day));
      const partial = covered < elapsed;
      const cell = el("i", undefined, partial ? "incomplete" : "");
      if (attempts) cell.style.backgroundColor = "rgb(115 218 178 / " + Math.sqrt(attempts / peak) + ")";
      const state = !elapsed ? "Outside period" : !covered && !attempts ? "No recording"
        : fmt(attempts) + " attempts" + (partial ? " · partial recording" : "");
      cell.title = day + " " + twoDigits(hour) + ":00 · " + state;
      cell.setAttribute("role", "img");
      cell.setAttribute("aria-label", cell.title);
      grid.append(cell);
    });
  }

  function quality({ sum, run_dropped, run_duplicates, run_missing_ids }) {
    const grid = byId("statsQualityRows");
    grid.replaceChildren();
    if (sum.attempts) {
      grid.append(el("p", "Filtered attempts"),
        el("span", "Session tracking " + fmt(sum.tracked) + " / " + fmt(sum.attempts - sum.failed) + " successes"),
        el("span", "Missing token details " + fmt(sum.missing)),
        el("span", "5m / 1h cache reports " + fmt(sum.shortReported) + " / " + fmt(sum.longReported)));
    }
    if (run_missing_ids != null && report.coverage?.length) grid.append(el("p", "All recording runs overlapping this period"),
      el("span", "Dropped " + fmt(run_dropped)), el("span", "Duplicates skipped " + fmt(run_duplicates)),
      el("span", "Missing execution IDs " + fmt(run_missing_ids)));
    byId("statsQuality").hidden = !grid.children.length;
  }

  function options({ accounts = {}, models = [] }) {
    const choices = [
      ["provider", "All providers", Object.values(accounts)],
      ["account", "All accounts", Object.keys(accounts).filter(a => !filters.provider || accounts[a] === filters.provider)],
      ["model", "All models", models],
    ];
    for (const [field, label, values] of choices) {
      const node = filterNode(field);
      node.title = filters[field] || label;
      const all = el("option", label);
      all.value = "";
      node.replaceChildren(all);
      for (const name of [...new Set([...values, filters[field]])].filter(Boolean).sort()) {
        const option = el("option", name);
        option.value = name;
        node.append(option);
      }
      node.value = filters[field];
    }
  }

  function notice(text) {
    const node = byId("statsNotice");
    node.textContent = text;
    node.hidden = !text;
  }

  function render(live) {
    const { enabled, available, usage, from, through, edges, coverageBySlot, run_dropped } = report;
    const info = [];
    if (!enabled) info.push("SQLite history is paused.");
    if (!available) info.push("No SQLite history available.");
    else if (!usage.length) info.push("No provider attempts recorded for these filters and dates.");
    else if (from > edges[0] + 300) info.push("Usage history starts " + stamp(from) + ".");
    if (run_dropped) info.push("Some usage reports were dropped during recording. Totals may be incomplete.");
    notice(info.join(" "));
    byId("statsContent").hidden = !available;
    byId("statsUsage").hidden = !usage.length;
    byId("statsExport").disabled = !usage.length;
    if (!available) return;
    options(report);
    requestOutcomes(report);
    if (usage.length) {
      totals(report.sum);
      chart();
      breakdown();
      details(report);
      cacheHealth(report);
      heatmap();
    }
    bindings(report);
    bindingEvents(report);
    recovery(report);
    routing(report);
    planLifetime(report, live);
    planValue(report, live);
    availability(report);
    resetComparison(report, live);
    forecasts(report);
    quota("statsQuota", report.quota);
    quota("statsFiveHour", report.five_hour);
    quality(report);
    const notes = [];
    if (through) notes.push("Recorded through " + stamp(through) + " local time.");
    if (usage.length && coverageBySlot.some(v => v === "missing" || v === "partial"))
      notes.push("Hatching marks intervals with missing usage history.");
    if (usage.length) notes.push("P95 needs 20 samples. Attempts include retries.");
    if (filters.model) notes.push("Quotas, saved bindings and restores apply across all models.");
    if (filters.model || filters.account) notes.push("Forecast accuracy covers the provider pool. Routing shows only matching destinations and known dimensions.");
    if (report.quota.length || report.five_hour?.length) notes.push("Bars show the last quota reading per " + (report.hourly ? "hour" : "day") + ". Gaps have no reading.");
    byId("statsFootnote").textContent = notes.join(" ");
  }

  function close() {
    pending?.abort();
    pending = null;
    report = null;
    byId("statsExport").disabled = true;
    byId("statsContent").hidden = true;
    byId("statisticsPanel").removeAttribute("aria-busy");
  }

  async function refresh() {
    if (provider !== "statistics" || !key) return;
    pending?.abort();
    const now = new Date();
    const earliest = new Date(now);
    earliest.setDate(now.getDate() - 89);
    const from = byId("statsFrom"), through = byId("statsThrough");
    from.min = through.min = localDay(earliest);
    from.max = through.max = localDay(now);
    const edges = statisticsEdges(range, now, from.value, through.value);
    if (!edges.length) {
      close();
      byId("statsDates").textContent = "";
      notice("Choose a start and end date within the last 90 days.");
      return;
    }
    const read = pending = new AbortController();
    const hourly = edges[1] - edges[0] === 3600;
    if (report && (report.edges[0] !== edges[0] || report.edges.at(-1) !== edges.at(-1))) {
      report = null;
      byId("statsExport").disabled = true;
      byId("statsContent").hidden = true;
    }
    byId("statsDates").textContent = title(edges[0]) + (hourly ? "" : " – " + title(edges.at(-2)));
    byId("statisticsPanel").setAttribute("aria-busy", "true");
    if (!report) notice("Loading statistics…");
    const timeout = setTimeout(() => read.abort(), 15000);
    try {
      const res = await request(api + "/statistics", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ edges, ...filters }),
        signal: read.signal,
      });
      const data = await res.json();
      if (pending !== read) return;
      // Overview polling pauses on this tab. Reuse its host-validated live
      // projection, independently of the selected history period.
      let live;
      if (data.available && data.plan_lifetimes) {
        try {
          live = await readDashboard(read.signal, Intl.DateTimeFormat().resolvedOptions().timeZone);
        } catch (e) {
          if (!key) throw e; // A missing projection must not hide SQLite history.
        }
        if (pending !== read) return;
      }
      const coverageBySlot = statisticsCoverage(edges, data.coverage ?? [], Math.floor(Date.now() / 1000));
      report = { ...data, edges, hourly, filters: { ...filters }, coverageBySlot, sum: usageTotals(data.usage) };
      render(live);
    } catch (e) {
      if (pending !== read) return;
      byId("statsContent").hidden = true;
      byId("statsExport").disabled = true;
      if (!key) {
        provider = "all";
        close();
        notify(e.message);
      } else notice(read.signal.aborted ? "Statistics timed out. Refresh to retry." : "Could not load statistics. " + e.message);
    } finally {
      clearTimeout(timeout);
      if (pending === read) {
        pending = null;
        byId("statisticsPanel").removeAttribute("aria-busy");
      }
    }
  }

  function select(id, change) {
    const control = byId(id);
    control.onclick = (event) => {
      const btn = event.target.closest("button");
      if (!btn || btn.getAttribute("aria-pressed") === "true") return;
      for (const item of control.children) item.setAttribute("aria-pressed", String(item === btn));
      change(btn.value);
    };
  }
  function reload() {
    close();
    void refresh();
  }
  function filterNode(field) {
    return byId("stats" + field[0].toUpperCase() + field.slice(1));
  }
  for (const field of Object.keys(filters)) {
    filterNode(field).onchange = e => {
      filters[field] = e.target.value;
      if (field === "provider") filters.account = filters.model = "";
      if (report) options(report);
      reload();
    };
  }
  byId("statsExport").onclick = () => {
    if (!report?.usage.length) return;
    const link = el("a");
    link.download = "usage-" + title(report.edges[0]) + "-to-" + title(report.edges.at(-2)) + ".csv";
    link.href = URL.createObjectURL(new Blob([statisticsCSV(report)], { type: "text/csv;charset=utf-8" }));
    link.click();
    setTimeout(() => URL.revokeObjectURL(link.href), 1000);
  };
  byId("statsFrom").onchange = byId("statsThrough").onchange = reload;
  select("statsRange", value => {
    range = value;
    byId("statsCustom").hidden = range !== "custom";
    if (range === "custom") {
      const edges = report?.edges ?? statisticsEdges("7");
      byId("statsFrom").value = title(edges[0]);
      byId("statsThrough").value = title(edges.at(-2));
    }
    reload();
  });
  select("statsMetric", value => {
    metric = value;
    if (report) chart();
  });
  select("statsGroup", value => {
    group = value;
    if (report) breakdown();
  });
  setInterval(() => {
    if (!document.hidden && !pending && provider === "statistics") void refresh();
  }, 60000);
  return { refresh, close };
})();
