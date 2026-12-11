"use strict";
const byId = (id) => document.getElementById(id);
const plugin = "weekly-quota-router";
const api = "/v0/management/plugins/" + plugin;
const configPath = "/v8/management/config/plugins/configs/" + plugin;
const number = new Intl.NumberFormat("en-GB", { maximumFractionDigits: 2 });
const date = (value, showSeconds = false) =>
  new Date(value).toLocaleString("en-GB", {
    day: "2-digit",
    month: "2-digit",
    hour: "2-digit",
    minute: "2-digit",
    second: showSeconds ? "2-digit" : undefined,
  });
const pct = (n) => number.format(n) + "%";
const minute = 60_000;
// The persisted rule is a usage cap. Keep the edit form in remaining-quota units.
const complement = (n) => Number((100 - n).toFixed(12));
let key = "",
  rows = [],
  provider = "all",
  snapshot = {},
  loading = false,
  writing = false,
  edit = null;
const el = (tag, text, cls) => {
  const node = document.createElement(tag);
  if (text !== undefined) node.textContent = text;
  if (cls) node.className = cls;
  return node;
};
const label = (a) => a.email || a.name || a.id;
function notify(text) {
  byId("message").textContent = text || "";
  byId("message").hidden = !text;
}
async function request(path, options = {}) {
  const res = await fetch(path, {
    ...options,
    cache: "no-store",
    redirect: "error",
    credentials: "same-origin",
    headers: { Authorization: "Bearer " + key, ...options.headers },
  });
  if (!res.ok) {
    if (res.status === 401 || res.status === 403) {
      key = "";
      rows = [];
      byId("dashboard").hidden = true;
      byId("refresh").hidden = true;
      byId("login").hidden = false;
    }
    throw new Error(
      [409, 412].includes(res.status)
        ? "Another edit was saved. Refresh and try again."
        : "Management API returned HTTP " + res.status,
    );
  }
  return res;
}
function activeCooldowns(a, now) {
  return (a.cooldowns || []).filter((c) => Date.parse(c.retry_at) > now);
}

function availability(a, now) {
  const indefinite = (blocked) => ({ blocked, availableAt: Infinity });
  if (a.disabled) return indefinite("Disabled");
  if (a.requiresSignIn) return indefinite("Sign-in required");
  if (a.gate === "limit" && a.policy.limit === 0 && !a.override)
    return indefinite("Weekly reserve reached");

  let blocked = "", availableAt = 0;
  function waitUntil(time, reason) {
    if (time > now && time >= availableAt) {
      availableAt = time;
      blocked = reason;
    }
  }
  const cooldowns = activeCooldowns(a, now);
  const modelRetries = new Map();
  for (const c of cooldowns.filter((c) => c.scope === "model"))
    modelRetries.set(c.model_key, Math.max(modelRetries.get(c.model_key) || 0, Date.parse(c.retry_at)));
  if (a.models?.length && a.models.every((m) => modelRetries.has(m))) {
    const first = Math.min(...a.models.map((m) => modelRetries.get(m)));
    waitUntil(first, "All models cooling · first retry " + date(first, true));
  }

  const session = a.five_hour, weekly = a.weekly ?? a.sample;
  const sessionReached = session && (session.rejected || session.used >= 100);
  const weeklyReached = weekly && (weekly.rejected || weekly.used >= 100);
  const sessionReset = Date.parse(session?.reset), weeklyReset = Date.parse(weekly?.reset);
  if (sessionReached)
    waitUntil(sessionReset, "5-hour limit reached · resets " + date(sessionReset));
  const weeklyReason = a.override || a.policy?.limit === 100 || a.sample?.used >= 100
    ? "Weekly quota exhausted" : "Weekly reserve reached";
  if (a.gate === "limit") {
    const reset = Date.parse(a.sample?.reset);
    waitUntil(reset, weeklyReason + " · resets " + date(reset));
  } else if (a.gate === "unknown" && a.policy?.limit > 0 && weekly?.used >= a.policy.limit &&
             Date.parse(a.policy.override_until) !== weeklyReset) {
    waitUntil(weeklyReset, "Weekly reserve reached · resets " + date(weeklyReset));
  }
  if (weeklyReached)
    waitUntil(weeklyReset, "Weekly quota exhausted · resets " + date(weeklyReset));

  const credentials = cooldowns.filter((c) => c.scope === "credential");
  for (const c of credentials) {
    const retry = Date.parse(c.retry_at);
    let reason = "Cooling until " + date(retry, true);
    // The host can add a short grace period to a provider quota reset.
    if (["quota", "credential_quota"].includes(c.reason)) {
      if (weeklyReached && retry >= weeklyReset && retry - weeklyReset <= minute)
        reason = "Weekly quota exhausted · retry " + date(retry, true);
      else if (sessionReached && retry >= sessionReset && retry - sessionReset <= minute)
        reason = "5-hour limit reached · retry " + date(retry, true);
    }
    waitUntil(retry, reason);
  }
  // An aggregate retry may describe just one model even when siblings can serve.
  if (!credentials.length && !(a.models?.length && modelRetries.size) && (a.unavailable || !a.cooldowns)) {
    const retry = Date.parse(a.next_retry_after);
    if (retry > now) waitUntil(retry, "Cooling until " + date(retry, true));
    else if (a.unavailable && !(retry > 0)) return indefinite("Provider unavailable");
  }
  if (a.gate === "unknown")
    return blocked ? { blocked: blocked + " · quota check required", availableAt } : indefinite("Waiting for weekly quota");
  if (a.gate === "limit" && !blocked) return indefinite(weeklyReason);
  return { blocked, availableAt };
}

function routeOrder(accounts, now = Date.now()) {
  const routes = accounts.map((account) => ({
    account,
    count: Object.values(account.active).reduce((sum, n) => sum + n, 0),
    ...availability(account, now),
  }));
  // The host chooses among tied credentials per request. Keep ties stable on screen.
  return routes.sort(
    (a, b) =>
      Number(b.count > 0) - Number(a.count > 0) ||
      (!a.count && a.availableAt !== b.availableAt ? a.availableAt - b.availableAt : 0) ||
      b.account.priority - a.account.priority ||
      a.account.id.localeCompare(b.account.id),
  );
}

function modelStyle(name) {
  if (!name) return { order: 1, color: "#acb4b1" };
  let hash = 0;
  for (const char of name) hash = (Math.imul(hash, 31) + char.charCodeAt(0)) >>> 0;
  const sonnet = /\bsonnet\b/i.test(name);
  const opus = /\bopus\b/i.test(name);
  const hue = sonnet ? 145 + hash % 25 : opus ? 25 + hash % 20 : 185 + hash % 155;
  return {
    order: sonnet ? 0 : opus ? 2 : 1,
    color: `hsl(${hue} 72% ${62 + Math.floor(hash / 155) % 12}%)`,
  };
}

function activeModels(accounts) {
  const current = new Map();
  for (const account of accounts)
    for (const [model, count] of Object.entries(account.active)) {
      current.set(model, (current.get(model) || 0) + count);
    }
  return current;
}

function drawHistory(history, byModel, current) {
  const models = [...new Set([...Object.keys(byModel), ...current.keys()])]
    .map((name) => ({
      name,
      label: name || "Other models",
      active: current.get(name) || 0,
      bins: Object.hasOwn(byModel, name) ? byModel[name] : [],
      ...modelStyle(name),
    }))
    .filter((model) => model.active || model.bins.some((n) => n > 0))
    .sort((a, b) => a.order - b.order || a.name.localeCompare(b.name, "en"));
  const peak = Math.max(0, ...history);
  const chart = byId("history");
  const fragment = document.createDocumentFragment();
  let peakDescription = "";
  history.forEach((value, i) => {
    const bar = el("span", undefined, value ? "sample" : "idle");
    bar.style.gridColumn = String(61 - history.length + i);
    bar.style.height = value ? (100 * value) / peak + "%" : "1px";
    const parts = [];
    for (const model of models) {
      const count = model.bins[i];
      if (!count) continue;
      const segment = el("span");
      segment.style.flexGrow = String(count);
      segment.style.backgroundColor = model.color;
      bar.append(segment);
      parts.push(`${count} × ${model.label}`);
    }
    const breakdown = parts.join(", ");
    const ago = history.length - 1 - i;
    bar.title = `${ago ? ago + "s ago" : "This second"} · ${value} concurrent` +
      (breakdown ? "\n" + breakdown : "");
    if (value === peak) peakDescription = breakdown;
    fragment.append(bar);
  });
  chart.replaceChildren(fragment);
  chart.setAttribute(
    "aria-label",
    `Peak concurrency over the last ${history.length} seconds: ${peak}.` +
      (peakDescription ? " At peak: " + peakDescription + "." : ""),
  );
  byId("peak").textContent = "Peak " + peak;
  const legend = byId("modelLegend");
  legend.replaceChildren();
  for (const model of models) {
    const item = el("li");
    const swatch = el("i");
    swatch.style.backgroundColor = model.color;
    swatch.setAttribute("aria-hidden", "true");
    item.append(
      swatch,
      el("span", model.label),
      el("b", number.format(model.active) + " now"),
    );
    item.title = model.label + " · " + model.active + " in flight now";
    legend.append(item);
  }
  byId("chartEmpty").hidden = peak > 0 || models.length > 0;
}

function button(text, fn, cls) {
  const b = el("button", text, cls);
  b.onclick = () => Promise.resolve(fn()).catch((e) => notify(e.message));
  return b;
}

function usageDetails(usage, expanded) {
  const details = el("details", undefined, "usage");
  details.open = expanded;
  const summary = el("summary");
  summary.append(
    el("span", "Usage · 15m"),
    el("span", number.format(usage.success) + " succeeded"),
    el(
      "span",
      number.format(usage.failed) + " failed",
      usage.failed ? "warn" : "",
    ),
  );
  const ttft = usage.p95_ttft_ms;
  const latency =
    ttft == null
      ? "—"
      : ttft < 1000
        ? number.format(ttft) + " ms"
        : number.format(ttft / 1000) + " s";
  const timing = el(
    "span",
    "P95 first token " +
      latency +
      " (n=" +
      number.format(usage.ttft_samples) +
      ")",
  );
  timing.title =
    "95th percentile of time to first token, after 20 successful streaming samples";
  summary.append(timing);
  details.append(summary);
  const breakdown = el("div", undefined, "breakdown");
  const tokens = el("dl");
  for (const [label, key] of [
    ["Input", "input_tokens"],
    ["Output", "output_tokens"],
    ["Cached", "cached_tokens"],
    ["Reasoning", "reasoning_tokens"],
  ]) {
    tokens.append(
      el("dt", label + " tokens"),
      el("dd", number.format(usage[key])),
    );
  }
  breakdown.append(tokens);
  if (usage.models.length) {
    const table = el("table");
    const header = table.createTHead().insertRow();
    for (const name of ["Model", "Succeeded", "Failed"])
      header.append(el("th", name));
    const body = table.createTBody();
    for (const model of usage.models) {
      const tr = body.insertRow();
      for (const val of [
        model.model,
        number.format(model.success),
        number.format(model.failed),
      ])
        tr.append(el("td", val));
    }
    breakdown.append(table);
  }
  details.append(breakdown);
  return details;
}

function drawTabs() {
  const counts = new Map([["all", rows.length]]);
  for (const a of rows)
    counts.set(a.provider, (counts.get(a.provider) || 0) + 1);
  if (!counts.has(provider)) provider = "all";
  const providers = [
    "all",
    ...[...counts.keys()].filter((p) => p !== "all").sort(),
  ];
  const bar = byId("providers");
  for (const [i, p] of providers.entries()) {
    let tab = byId("tab-" + p);
    if (!tab) {
      tab = el("button");
      tab.id = "tab-" + p;
      tab.type = "button";
      tab.setAttribute("role", "tab");
      tab.setAttribute("aria-controls", "providerPanel");
      tab.dataset.provider = p;
      tab.append(
        el(
          "span",
          p === "all"
            ? "All providers"
            : p.charAt(0).toUpperCase() + p.slice(1),
        ),
        el("span", "", "tabCount"),
      );
    }
    if (bar.children[i] !== tab) bar.insertBefore(tab, bar.children[i] || null);
    tab.lastChild.textContent = counts.get(p);
    tab.tabIndex = provider === p ? 0 : -1;
    tab.setAttribute("aria-selected", String(provider === p));
  }
  for (const tab of [...bar.children])
    if (!counts.has(tab.dataset.provider)) tab.remove();
  byId("providerPanel").setAttribute("aria-labelledby", "tab-" + provider);
}

function chooseTab(tab) {
  if (!tab) return;
  provider = tab.dataset.provider;
  draw();
  tab.focus();
}

function canRefreshQuota(account) {
  const waiting = Date.parse(account.refresh_after) > Date.now();
  return !account.disabled && !account.refreshing && !waiting;
}

function timeUntil(reset, now) {
  const minutes = Math.ceil((reset - now) / minute);
  if (minutes < 60) return minutes + "m";
  const hours = Math.floor(minutes / 60);
  if (hours >= 24) return Math.floor(hours / 24) + "d" + (hours % 24 ? " " + hours % 24 + "h" : "");
  return hours + "h" + (minutes % 60 ? " " + minutes % 60 + "m" : "");
}

function quotaWindow(title, sample, source, fresh, now, reserve = null, missing = "No reading yet") {
  const cell = el("div", undefined, "quotaWindow");
  cell.append(el("div", title, "cellTitle"));
  if (!sample) {
    cell.append(el("small", missing));
    return cell;
  }
  const reset = Date.parse(sample.reset);
  if (reset <= now) {
    cell.append(el("b", "Awaiting new window"), el("small", "Last window ended " + date(reset)));
    return cell;
  }
  if (sample.used == null) {
    cell.append(el("b", "Limit reached", "warn"));
  } else {
    const left = complement(sample.used);
    const balance = left > 0 && left < 0.01 ? "<0.01%" : pct(left);
    cell.append(el("b", balance + " left", left === 0 || sample.rejected ? "num warn" : "num"));
    const meter = el("div", undefined, "meter"), bar = el("i");
    bar.style.width = left + "%";
    meter.append(bar);
    if (reserve != null) {
      const mark = el("em");
      mark.style.left = "clamp(0px," + reserve + "%,calc(100% - 2px))";
      mark.title = "Reserve " + pct(reserve);
      meter.append(mark);
    }
    cell.append(meter);
  }
  cell.append(
    el("small", "Resets " + date(reset) + " · in " + timeUntil(reset, now)),
    el("small", (fresh ? "Updated " : "Stale · ") + date(sample.at) +
      (source === "passive" ? " · from traffic" : ""), fresh ? "" : "warn"),
  );
  return cell;
}

async function refreshQuotas(scope) {
  const res = await request(api + "/refresh", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(scope),
  });
  const { scheduled } = await res.json();
  notify(
    scheduled
      ? `Quota refresh requested for ${scheduled} ${scheduled === 1 ? "account" : "accounts"}.`
      : "No accounts are ready to refresh.",
  );
  await load();
}

byId("providers").onclick = (e) => chooseTab(e.target.closest('[role="tab"]'));
byId("providers").onkeydown = (e) => {
  const tabs = [...byId("providers").children],
    i = tabs.indexOf(e.target);
  if (i < 0) return;
  const destinations = {
    ArrowRight: (i + 1) % tabs.length,
    ArrowLeft: (i + tabs.length - 1) % tabs.length,
    Home: 0,
    End: tabs.length - 1,
  };
  if (!Object.hasOwn(destinations, e.key)) return;
  e.preventDefault();
  chooseTab(tabs[destinations[e.key]]);
};

function draw() {
  drawTabs();
  const now = Date.now();
  const visible =
    provider === "all" ? rows : rows.filter((a) => a.provider === provider);
  const refresh = byId("refresh");
  refresh.textContent = provider === "all"
    ? "Refresh all quotas"
    : `Refresh ${provider === "claude" ? "Claude" : "Codex"} quotas`;
  refresh.disabled = !visible.some(canRefreshQuota);
  const routes = routeOrder(visible, now);
  const activeByModel =
    provider === "all"
      ? snapshot.active_by_model
      : snapshot.active_by_provider_model?.[provider];
  drawHistory(
    (provider === "all"
      ? snapshot.history
      : snapshot.history_by_provider?.[provider]) || [],
    (provider === "all"
      ? snapshot.history_by_model
      : snapshot.history_by_provider_model?.[provider]) || {},
    activeByModel === undefined
      ? activeModels(visible)
      : new Map(Object.entries(activeByModel || {})),
  );
  const attempts = visible.reduce(
    (n, a) => n + (a.usage?.success || 0) + (a.usage?.failed || 0),
    0,
  );
  const seconds = snapshot.usage_seconds;
  byId("throughput").textContent =
    seconds > 0
      ? number.format((attempts * 60) / seconds) +
        " attempts/min · " +
        (seconds >= 900 ? "last 15 min" : "since plugin start")
      : "";
  const serving = routes.filter((r) => r.count);
  const active = serving.reduce((sum, r) => sum + r.count, 0);
  byId("activeCount").textContent = active;
  byId("activeCount")
    .closest("section")
    .classList.toggle("busy", active > 0);
  byId("serving").textContent = serving
    .map((r) => label(r.account) + " × " + r.count)
    .join(" · ");
  byId("subtitle").textContent = rows.length + " OAuth connections";
  const nextPriority = new Map(),
    activePriority = new Map();
  for (const { account: a, count, blocked } of routes) {
    if (blocked) continue;
    const priorities = count ? activePriority : nextPriority;
    priorities.set(
      a.provider,
      Math.max(priorities.get(a.provider) ?? -Infinity, a.priority),
    );
  }
  const focused = document.activeElement?.closest(".row");
  const expanded = new Set(
    [...byId("accounts").querySelectorAll(".usage[open]")].map(
      (d) => d.closest(".row").dataset.id,
    ),
  );
  const focusID = focused?.dataset.id,
    focusIndex = focused
      ? [...focused.querySelectorAll("button, summary")].indexOf(
          document.activeElement,
        )
      : -1;
  const content = document.createDocumentFragment();
  for (const { account: a, count, blocked } of routes) {
    const row = el("article", undefined, "row");
    row.dataset.id = a.id;
    row.classList.toggle("isServing", count > 0);
    const identity = el("div");
    identity.append(
      el("div", a.provider + " · Priority " + a.priority, "provider"),
      el("b", label(a)),
    );
    const activity = Object.entries(a.active)
      .map(([m, n]) => n + " × " + m)
      .join(", ");
    identity.append(
      el("small", activity || "No requests in flight", activity ? "ok" : ""),
    );
    if (a.last)
      identity.append(
        el("small", "Last success " + date(a.last.at) + " · " + a.last.model),
      );
    const q = el("div", undefined, "quotaCell");
    const windows = el("div", undefined, "quotaPair");
    windows.append(
      quotaWindow("5-hour limit", a.five_hour, a.five_hour_source, a.five_hour_fresh, now,
        null, a.five_hour_absent_at ? "No window reported" : "No reading yet"),
      quotaWindow("Weekly quota", a.weekly, a.weekly_source, a.weekly_fresh, now,
        a.policy.limit == null ? null : complement(a.policy.limit),
        a.weekly_absent_at ? "No window reported" : "No reading yet"),
    );
    q.append(windows);
    if (a.error) q.append(el("small", a.error, "warn"));
    if (!a.disabled) {
      const readQuota = button(
        a.refreshing ? "Refreshing…" : "Refresh quota",
        () => refreshQuotas({ account_id: a.id }),
      );
      readQuota.setAttribute("aria-label", "Refresh quota for " + label(a));
      readQuota.disabled = !canRefreshQuota(a);
      q.append(readQuota);
      if (readQuota.disabled && !a.refreshing && a.refresh_after) {
        const seconds = Math.ceil((Date.parse(a.refresh_after) - Date.now()) / 1000);
        const when = seconds < 60 ? "in " + seconds + "s" : date(a.refresh_after);
        q.append(el("small", "Refresh available " + when));
      }
    }
    const controls = el("div");
    controls.append(el("div", "Weekly reserve", "cellTitle"));
    const change = button(
      a.policy.limit == null
        ? "No reserve set"
        : "Keep " + pct(complement(a.policy.limit)),
      () => openEditor(a),
    );
    change.setAttribute("aria-label", "Edit weekly reserve for " + label(a));
    controls.append(change);
    if (a.policy.limit != null)
      controls.append(
        el(
          "small",
          "Use up to " + pct(a.policy.limit) + " of the weekly quota",
        ),
      );
    if (a.policy.limit != null && a.policy.limit < 100) {
      const granted =
        a.override ||
        (!a.fresh && Date.parse(a.policy.override_until) > Date.now());
      const action = button(
        granted ? "Restore reserve" : "Use reserve this week",
        () =>
          save(a, {
            ...a.policy,
            override_until: granted ? null : a.sample.reset,
          }),
        "action",
      );
      action.disabled = !granted && !a.fresh;
      controls.append(action);
      if (a.override)
        controls.append(
          el(
            "small",
            "Full quota until " + date(a.policy.override_until),
            "ok",
          ),
        );
    }
    const routing = el("div");
    let state = blocked;
    if (count) state = "Serving now";
    else if (!blocked) {
      const provider = a.provider === "claude" ? "Claude" : "Codex";
      const preferredActive = activePriority.get(a.provider) > a.priority;
      state =
        a.priority === nextPriority.get(a.provider)
          ? (preferredActive ? "Next fallback for " : "Up next for ") + provider
          : "Fallback for " + provider;
    }
    routing.append(
      el("div", "Routing", "cellTitle"),
      el("b", state, blocked && !count ? "warn" : "ok"),
    );
    if (blocked && count)
      routing.append(el("small", blocked + " for new requests", "warn"));
    const cooldowns = activeCooldowns(a, now);
    if (!cooldowns.some((c) => c.scope === "credential")) {
      for (const c of cooldowns.filter((c) => c.scope === "model"))
        routing.append(el("small", c.model_key + " cooling until " + date(c.retry_at, true), "warn"));
    }
    row.append(identity, q, controls, routing);
    if (a.usage) row.append(usageDetails(a.usage, expanded.has(a.id)));
    content.append(row);
  }
  if (!rows.length)
    content.append(
      el("p", "No Claude or Codex OAuth connections found.", "empty"),
    );
  byId("accounts").replaceChildren(content);
  if (focusIndex >= 0)
    [...byId("accounts").children]
      .find((row) => row.dataset.id === focusID)
      ?.querySelectorAll("button, summary")
      [focusIndex]?.focus({ preventScroll: true });
  drawTimeline(routes.map((r) => r.account));
}
function drawTimeline(orderedAccounts) {
  const day = 86400000,
    today = new Date(),
    start = new Date(today);
  start.setHours(0, 0, 0, 0);
  start.setDate(start.getDate() - ((start.getDay() + 6) % 7));
  const end = new Date(start);
  end.setDate(end.getDate() + 14);
  const x = (t) =>
    Math.max(0, Math.min(100, ((t - start) / (end - start)) * 100));
  const fragment = document.createDocumentFragment(),
    header = el("div", undefined, "timelineRow"),
    dates = el("div", undefined, "dates");
  header.append(el("small", "Connection"), dates);
  for (let i = 0; i < 14; i++) {
    const d = new Date(start);
    d.setDate(start.getDate() + i);
    const tick = el(
      "time",
      d.toLocaleDateString("en-GB", { day: "2-digit", month: "2-digit" }),
    );
    tick.dateTime = d.toLocaleDateString("sv-SE");
    tick.title = d.toLocaleDateString("en-GB", { dateStyle: "full" });
    if (d.toDateString() === today.toDateString())
      tick.setAttribute("aria-current", "date");
    dates.append(tick);
  }
  fragment.append(header);
  for (const a of orderedAccounts) {
    const line = el("div", undefined, "timelineRow"),
      lane = el("div", undefined, "lane");
    line.append(el("small", label(a)), lane);
    function segment(begin, finish, tag, description, cls) {
      const l = x(begin),
        r = x(finish);
      if (l >= r) return;
      const seg = el(tag, undefined, cls);
      seg.style.left = l + "%";
      seg.style.width = r - l + "%";
      seg.title = description;
      seg.setAttribute("aria-label", description);
      lane.append(seg);
    }
    if (a.weekly) {
      const reset = +new Date(a.weekly.reset);
      if (a.previous) {
        const old = +new Date(a.previous.reset);
        segment(
          old - 7 * day,
          Math.min(old, reset - 7 * day),
          "i",
          "Last reading: " + pct(100 - a.previous.used) + " left",
          "past",
        );
      }
      segment(
        reset - 7 * day,
        reset,
        "i",
        (a.weekly.used == null ? "Limit reached" : "Measured: " + pct(100 - a.weekly.used) + " left") +
          " · Reset " + date(reset),
      );
      segment(reset, reset + 7 * day, "b", "Predicted next window");
    }
    const marker = el("em");
    marker.style.left = x(today) + "%";
    lane.append(marker);
    fragment.append(line);
  }
  fragment.append(
    el(
      "small",
      "Solid: current window · Dashed: forecast · Vertical line: now",
    ),
  );
  byId("timeline").replaceChildren(fragment);
}

// The host retains response headers across plugin reloads, including model-specific 429s.
function hostQuotaWindow(provider, observation, now, windowMinutes) {
  const at = Date.parse(observation?.observed_at);
  if (!Number.isFinite(at) || at > now || !observation.signals) return null;
  const headers = new Headers(observation.signals);
  const numeric = (name) => {
    const raw = headers.get(name);
    return raw ? Number(raw) : NaN;
  };
  let used, reset;
  let rejected = false;
  if (provider === "claude") {
    const prefix = windowMinutes === 300 ? "anthropic-ratelimit-unified-5h-" : "anthropic-ratelimit-unified-7d-";
    rejected = headers.get(prefix + "status")?.toLowerCase() === "rejected";
    used = rejected && !headers.has(prefix + "utilization") ? null : numeric(prefix + "utilization") * 100;
    reset = numeric(prefix + "reset") * 1000;
  } else if (provider === "codex") {
    const prefix = ["x-codex-primary-", "x-codex-secondary-"].find(
      (p) => headers.get(p + "window-minutes") === String(windowMinutes),
    );
    if (!prefix) return null;
    used = numeric(prefix + "used-percent");
    reset = headers.has(prefix + "reset-at")
      ? numeric(prefix + "reset-at") * 1000
      : at + numeric(prefix + "reset-after-seconds") * 1000;
  } else return null;
  if (used !== null && (!Number.isFinite(used) || used < 0)) return null;
  if (!Number.isFinite(reset) || reset <= at || reset > at + (windowMinutes + 1) * minute) return null;
  return {
    used: used === null ? null : Math.min(100, used),
    rejected,
    reset: new Date(reset).toISOString(),
    at: observation.observed_at,
  };
}

function latestQuotaSample(current, next) {
  if (!current) return next;
  const byTime = Date.parse(next.at) - Date.parse(current.at);
  if (byTime) return byTime > 0 ? next : current;
  const byReset = Date.parse(next.reset) - Date.parse(current.reset);
  if (byReset) return byReset > 0 ? next : current;
  // Tied snapshots may carry the utilization and rejection in separate records.
  const best = (next.used ?? -1) > (current.used ?? -1) ? next : current;
  return !best.rejected && (next.rejected || current.rejected) ? { ...best, rejected: true } : best;
}

function mergeQuotaWindows(account, file, now) {
  const observations = [file?.quota, ...Object.values(file?.model_quotas || {})];
  function merge(windowMinutes, sample, source, absent) {
    const absentAt = Date.parse(absent);
    for (const obs of observations) {
      const candidate = hostQuotaWindow(account.provider, obs, now, windowMinutes);
      if (!candidate) continue;
      const at = Date.parse(candidate.at);
      if (at <= absentAt || (source === "manual" && at <= Date.parse(sample.at))) continue;
      const next = latestQuotaSample(sample, candidate);
      if (sample !== next) {
        sample = next;
        source = "passive";
      }
    }
    return { sample, source, fresh: !!sample && now < Date.parse(sample.reset) && now < Date.parse(sample.at) + 5 * minute };
  }
  const fiveHour = merge(300, account.five_hour, account.five_hour_source, account.five_hour_absent_at);
  const weekly = merge(10080, account.sample, account.sample_source, account.weekly_absent_at);
  return {
    five_hour: fiveHour.sample, five_hour_source: fiveHour.source, five_hour_fresh: fiveHour.fresh,
    weekly: weekly.sample, weekly_source: weekly.source, weekly_fresh: weekly.fresh,
  };
}
async function load() {
  if (!key || loading || writing) return;
  loading = true;
  try {
    const [status, credentials] = await Promise.all([
      request(api + "/status"),
      request("/v8/management/credentials"),
    ]);
    const data = await status.json(),
      native = await credentials.json();
    const byAuth = new Map((native.files || []).map((f) => [f.id, f]));
    const now = Date.now();
    rows = data.accounts.map((a) => {
      const f = byAuth.get(a.id);
      return {
        ...a,
        ...mergeQuotaWindows(a, f, now),
        cooldowns: f?.cooldowns,
        requiresSignIn: f?.requires_sign_in,
        unavailable: f?.unavailable ?? a.unavailable,
        disabled: f?.disabled ?? a.disabled,
        next_retry_after: f?.next_retry_after ?? a.next_retry_after,
      };
    });
    snapshot = data;
    byId("dashboard").hidden = false;
    byId("refresh").hidden = false;
    byId("login").hidden = true;
    if (data.error) notify(data.error);
    draw();
  } catch (e) {
    notify(e.message);
  } finally {
    loading = false;
  }
}
async function openEditor(a) {
  edit = a;
  byId("editName").textContent = label(a);
  byId("limit").value =
    a.policy.limit == null ? "" : complement(a.policy.limit);
  updateReserveHint();
  byId("editor").showModal();
  byId("limit").focus();
}
function updateReserveHint() {
  const input = byId("limit");
  const reserve = input.valueAsNumber;
  let hint =
    "For example, keep 20% and use up to 80% of the full weekly quota.";
  if (input.value && input.validity.valid) {
    hint =
      reserve === 100
        ? "Keep the entire weekly quota. New requests will be paused."
        : reserve === 0
          ? "Keep 0% in reserve. Use up to the full weekly quota."
          : "Stop sending new requests when " +
            pct(reserve) +
            " remains. Use up to " +
            pct(complement(reserve)) +
            " of the full weekly quota.";
  }
  byId("reserveHint").textContent = hint;
}
byId("limit").oninput = updateReserveHint;
function equalRule(a, b) {
  return (
    (a?.limit ?? null) === (b?.limit ?? null) &&
    +new Date(a?.override_until || 0) === +new Date(b?.override_until || 0)
  );
}
async function save(a, policy) {
  if (writing) return;
  writing = true;
  try {
    const res = await request(configPath),
      cfg = await res.json(),
      etag = res.headers.get("ETag");
    if (!etag || !equalRule(cfg.accounts?.[a.id], a.policy))
      throw new Error("This limit has changed. Refresh and try again.");
    // Replace just this plugin's configuration with an optimistic lock. Removing a key also clears its exception.
    const accounts = { ...cfg.accounts };
    if (policy.limit == null) delete accounts[a.id];
    else {
      accounts[a.id] = { limit: policy.limit };
      if (policy.override_until)
        accounts[a.id].override_until = policy.override_until;
    }
    await request(configPath, {
      method: "PUT",
      headers: { "Content-Type": "application/json", "If-Match": etag },
      body: JSON.stringify({ ...cfg, accounts }),
    });
    if (byId("editor").open) byId("editor").close();
    notify("Saved for " + label(a));
  } finally {
    writing = false;
    await load();
  }
}
byId("cancel").onclick = () => byId("editor").close();
byId("editForm").onsubmit = (e) => {
  e.preventDefault();
  const input = byId("limit");
  if (!input.reportValidity()) return;
  const reserve = input.valueAsNumber;
  let limit = null;
  if (input.value !== "") {
    limit =
      edit.policy.limit != null && reserve === complement(edit.policy.limit)
        ? edit.policy.limit
        : complement(reserve);
  }
  save(edit, { limit, override_until: edit.policy.override_until }).catch(
    (e) => {
      byId("editor").close();
      notify(e.message);
    },
  );
};
byId("refresh").onclick = async () => {
  try {
    await refreshQuotas(provider === "all" ? {} : { provider });
  } catch (e) {
    notify(e.message);
  }
};
byId("login").onsubmit = async (e) => {
  e.preventDefault();
  key = byId("key").value;
  byId("key").value = "";
  notify("");
  await load();
};
// Same-origin management pages can reuse the native panel's explicitly remembered login.
// Never use a saved key belonging to a different API origin or persist a manually entered key.
function rememberedLogin() {
  try {
    const value = localStorage.getItem("cli-proxy-auth"),
      prefix = "enc::v2::";
    if (!value?.startsWith(prefix)) return "";
    const mask = new TextEncoder().encode(
      "cli-proxy-api-webui::secure-storage|" + location.host,
    );
    const bytes = Uint8Array.from(
      atob(value.slice(prefix.length)),
      (c, i) => c.charCodeAt(0) ^ mask[i % mask.length],
    );
    const state = JSON.parse(new TextDecoder().decode(bytes)).state;
    return state?.rememberPassword &&
      new URL(state.apiBase, location.origin).origin === location.origin
      ? state.managementKey || ""
      : "";
  } catch {
    return "";
  }
}
key = rememberedLogin();
if (key) load();
else byId("login").hidden = false;
setInterval(() => {
  if (!document.hidden) load();
}, 2000);
