"use strict";

// Local midnights bound days. Stepping by elapsed hours also covers 23/25-hour days.
function statisticsEdges(range, now = new Date()) {
  const end = new Date(now.getFullYear(), now.getMonth(), now.getDate() + (range === "yesterday" ? 0 : 1));
  const hourly = range === "today" || range === "yesterday";
  const cursor = new Date(end);
  cursor.setDate(end.getDate() - (hourly ? 1 : Number(range)));
  const edges = [];
  while (cursor < end) {
    edges.push(+cursor / 1000);
    if (hourly) cursor.setTime(+cursor + 3600000);
    else cursor.setDate(cursor.getDate() + 1);
  }
  edges.push(+end / 1000);
  return edges;
}

function usageTotals(usage) {
  const sum = {
    attempts: 0, failed: 0, total: 0, input: 0, output: 0, read: 0, write: 0,
    short: 0, long: 0, reasoning: 0, switches: 0, continuations: 0, switchWrites: 0,
    missing: 0, cost: 0, priced: 0, unknown: 0,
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

const usageReport = (() => {
  const compact = new Intl.NumberFormat("en-US", { notation: "compact", maximumFractionDigits: 2 });
  const usd = new Intl.NumberFormat("en-US", { style: "currency", currency: "USD" });
  const amount = (cost) => cost > 0 && cost < 0.01 ? "<$0.01" : usd.format(cost);
  const estimated = (sum) => sum.priced ? amount(sum.cost) + (sum.unknown || sum.missing ? "*" : "") : "—";
  const title = (d) => localDay(new Date(d * 1000));
  const stamp = (d) => date(d * 1000);
  const fmt = (n) => number.format(n);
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
    const prompt = sum.input + sum.read + sum.write;
    const share = prompt ? pct(sum.read / prompt * 100) : "—";
    const summary = byId("statsTotals");
    summary.replaceChildren();
    for (const [label, value, note, tone] of [
      ["Tokens", compact.format(sum.total), fmt(sum.total) + " incl. cache"],
      ["Requests", fmt(sum.attempts), fmt(sum.failed) + " failed", failureTone(sum.failed, sum.attempts)],
      ["Cache read share", share, compact.format(sum.read) + " tokens read"],
      ["Est. API cost", estimated(sum), fmt(sum.priced) + " of " + fmt(sum.attempts) + " requests priced"],
    ]) {
      const cell = el("div");
      cell.append(el("span", label), el("strong", value), el("small", note, tone));
      summary.append(cell);
    }
    const notes = ["USD at base API rates from ccusage (2026-12-15). Subscription fees and request-specific pricing are excluded."];
    if (sum.unknown) notes.push(fmt(sum.unknown) + " requests without a matching price.");
    if (sum.missing) notes.push(fmt(sum.missing) + " requests without itemized token counts.");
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
    for (const name of [labels[group], "Requests", "Failed", "New input", "Output", "Cache write", "Cache read", "Total", "Est. API cost"])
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
      tr.append(el("td", estimated(values)));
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
      ["Restores", restores, "restored", "#77d5eb"],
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

  function routing({ routing, routing_since, edges }) {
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
    byId("statsRouteNote").textContent = note + "Host reports can be missing or delayed. Switches record the serving account. A temporary fallback can count twice. Prior limits are context, not proof of cause.";
  }

  function forecasts({ pool_history, forecast_scores }) {
    byId("statsForecast").hidden = !pool_history?.length;
    if (!pool_history?.length) return;
    const list = byId("statsForecastRows");
    list.replaceChildren();
    for (const sample of pool_history) {
      const scores = (forecast_scores || []).filter(r => r.provider === sample.provider);
      const latest = stamp(sample.at) + " · " + pct(sample.remaining) + " usable";
      const lines = scores.map(s => s.hours + "h · " + s.mae.toFixed(1) + " pts (n=" + fmt(s.samples) + ")");
      const item = el("div");
      item.append(el("strong", sample.provider === "claude" ? "Claude" : "Codex"),
        el("span", " · " + (lines.join("   /   ") || "Waiting for comparable readings")),
        el("small", "Last snapshot " + latest + (sample.empty_at ? " · projected limit " + stamp(sample.empty_at) : "")));
      if (scores.length) item.title = scores.map(s => s.hours + "h · actual minus forecast " + s.bias.toFixed(1) + " pts").join("\n");
      list.append(item);
    }
  }

  function quota({ quota, edges }) {
    byId("statsQuota").hidden = !quota.length;
    const container = byId("statsQuotaRows");
    container.replaceChildren();
    for (const [name, points] of groupRows(quota, r => r.account)) {
      const row = el("div", undefined, "quotaTrend");
      const bars = el("div");
      bars.style.gridTemplateColumns = "repeat(" + (edges.length - 1) + ", 1fr)";
      let previous;
      for (const point of points) {
        const bar = el("i", undefined, remainingTone(100 - point.used));
        bar.style.gridColumn = point.slot + 1;
        bar.style.height = Math.max(5, 100 - point.used) + "%";
        bar.title = stamp(point.at) + " · " + pct(100 - point.used) + " left · Resets " + stamp(point.reset);
        if (previous && point.at >= previous.reset) bar.classList.add("afterReset");
        bars.append(bar);
        previous = point;
      }
      const latest = el("b", pct(100 - previous.used), remainingTone(100 - previous.used));
      latest.title = "Last reading " + stamp(previous.at);
      row.append(el("span", name), bars, latest);
      container.append(row);
    }
  }

  function notice(text) {
    const node = byId("statsNotice");
    node.textContent = text;
    node.hidden = !text;
  }

  function render() {
    const { enabled, available, usage, from, through, edges, coverageBySlot, run_dropped } = report;
    const info = [];
    if (!enabled) info.push("SQLite history is paused.");
    if (!available) info.push("No SQLite history available.");
    else if (!usage.length) info.push("No requests recorded for this period.");
    else if (from > edges[0] + 300) info.push("Usage history starts " + stamp(from) + ".");
    if (run_dropped) info.push("Some usage reports were dropped during recording. Totals may be incomplete.");
    notice(info.join(" "));
    byId("statsContent").hidden = !available;
    byId("statsUsage").hidden = !usage.length;
    if (!available) return;
    if (usage.length) {
      totals(report.sum);
      chart();
      breakdown();
      details(report);
    }
    bindings(report);
    bindingEvents(report);
    routing(report);
    forecasts(report);
    quota(report);
    const notes = [];
    if (through) notes.push("Recorded through " + stamp(through) + " local time.");
    if (usage.length && coverageBySlot.some(v => v === "missing" || v === "partial"))
      notes.push("Hatching marks intervals with missing usage history.");
    if (usage.length) notes.push("P95 needs 20 samples. Each proxy attempt counts separately.");
    if (report.quota.length) notes.push("Bars show the last weekly reading per " + (report.hourly ? "hour" : "day") + ". Gaps have no reading.");
    byId("statsFootnote").textContent = notes.join(" ");
  }

  function close() {
    pending?.abort();
    pending = null;
    report = null;
    byId("statsContent").hidden = true;
    byId("statisticsPanel").removeAttribute("aria-busy");
  }

  async function refresh() {
    if (provider !== "statistics" || !key) return;
    pending?.abort();
    const read = pending = new AbortController();
    const edges = statisticsEdges(range);
    const hourly = range === "today" || range === "yesterday";
    if (report && report.edges[0] !== edges[0]) {
      report = null;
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
        body: JSON.stringify({ edges }),
        signal: read.signal,
      });
      const data = await res.json();
      if (pending !== read) return;
      const coverageBySlot = statisticsCoverage(edges, data.coverage ?? [], Math.floor(Date.now() / 1000));
      report = { ...data, edges, hourly, coverageBySlot, sum: usageTotals(data.usage) };
      render();
    } catch (e) {
      if (pending !== read) return;
      byId("statsContent").hidden = true;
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
  select("statsRange", value => {
    range = value;
    close();
    void refresh();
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
