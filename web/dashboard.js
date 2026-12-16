"use strict";
const byId = (id) => document.getElementById(id);
const plugin = "weekly-quota-router";
const api = "/v0/management/plugins/" + plugin;
const configPath = "/v8/management/config/plugins/configs/" + plugin;
const settingDefaults = { claude_routing: true, codex_routing: false, history_enabled: true, auto_refresh: true };
const number = new Intl.NumberFormat("en-GB", { maximumFractionDigits: 2 });
const twoDigits = (n) => String(n).padStart(2, "0");
function localDay(d) {
  return `${d.getFullYear()}-${twoDigits(d.getMonth() + 1)}-${twoDigits(d.getDate())}`;
}
function date(value, showSeconds = false) {
  const d = new Date(value);
  if (!Number.isFinite(d.getTime())) return "—";
  const time = `${twoDigits(d.getHours())}:${twoDigits(d.getMinutes())}`;
  return localDay(d) + " " + time + (showSeconds ? ":" + twoDigits(d.getSeconds()) : "");
}
const pct = (n) => number.format(n) + "%";
const minute = 60_000;
// The persisted rule is a usage cap. Keep the edit form in remaining-quota units.
const complement = (n) => Number((100 - n).toFixed(12));
// Display thresholds only. Reservations reduce the spendable percentage points.
function remainingTone(left, reserved = 0) {
  if (!Number.isFinite(left) || !Number.isFinite(reserved)) return "";
  const usable = left - reserved;
  return usable <= 10 ? "metric-bad" : usable <= 25 ? "metric-warn" : "metric-good";
}

function failureTone(failed, attempts) {
  if (!(attempts > 0) || !Number.isFinite(failed)) return "";
  return !failed ? "metric-good" : failed / attempts < 0.05 ? "metric-warn" : "metric-bad";
}
let key = "",
  rows = [],
  provider = "all",
  snapshot = {},
  nextRoutingRead = 0,
  loading = null,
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
function managementFetch(path, options = {}) {
  return fetch(path, {
    ...options,
    cache: "no-store",
    redirect: "error",
    credentials: "same-origin",
    headers: { Authorization: "Bearer " + key, ...options.headers },
  });
}
async function request(path, options) {
  const res = await managementFetch(path, options);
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

  let blocked = "", availableAt = 0, quotaClass = "", latestLimit = "";
  function waitUntil(time, reason, limit = "") {
    if (!(time > now)) return;
    // The weekly alert wins even if a shorter window resets later.
    if (limit && quotaClass !== "weeklyExhausted") quotaClass = limit;
    if (time >= availableAt) {
      availableAt = time;
      blocked = reason;
      latestLimit = limit;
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
  const savedLimit = Date.parse(a.weekly_blocked_until);
  if (!weeklyReached && savedLimit > now)
    waitUntil(savedLimit, "Weekly quota exhausted · resets " + date(savedLimit), "weeklyExhausted");
  if (sessionReached)
    waitUntil(sessionReset, "5-hour limit reached · resets " + date(sessionReset), "fiveHourLimited");
  const exhausted = a.override || a.policy?.limit === 100 || a.sample?.used >= 100;
  const weeklyReason = exhausted ? "Weekly quota exhausted" : "Weekly reserve reached";
  if (a.gate === "limit") {
    const reset = Date.parse(a.sample?.reset);
    waitUntil(reset, weeklyReason + " · resets " + date(reset), exhausted ? "weeklyExhausted" : "");
  } else if (a.gate === "unknown" && a.policy?.limit > 0 && weekly?.used >= a.policy.limit &&
             Date.parse(a.policy.override_until) !== weeklyReset) {
    waitUntil(weeklyReset, "Weekly reserve reached · resets " + date(weeklyReset));
  }
  if (weeklyReached)
    waitUntil(weeklyReset, "Weekly quota exhausted · resets " + date(weeklyReset), "weeklyExhausted");

  const credentials = cooldowns.filter((c) => c.scope === "credential");
  for (const c of credentials) {
    const retry = Date.parse(c.retry_at);
    // The host can add a short grace period to a provider quota reset.
    if (["quota", "credential_quota"].includes(c.reason)) {
      if (weeklyReached && retry >= weeklyReset && retry - weeklyReset <= minute) {
        waitUntil(retry, "Weekly quota exhausted · retry " + date(retry, true), "weeklyExhausted");
        continue;
      }
      if (sessionReached && retry >= sessionReset && retry - sessionReset <= minute) {
        waitUntil(retry, "5-hour limit reached · retry " + date(retry, true), "fiveHourLimited");
        continue;
      }
    }
    waitUntil(retry, "Cooling until " + date(retry, true));
  }
  // An aggregate retry may describe just one model even when siblings can serve.
  if (!credentials.length && !(a.models?.length && modelRetries.size) && (a.unavailable || !a.cooldowns)) {
    const retry = Date.parse(a.next_retry_after);
    if (retry > now) waitUntil(retry, "Cooling until " + date(retry, true));
    else if (a.unavailable && !(retry > 0)) return indefinite("Provider unavailable");
  }
  if (a.gate === "unknown") {
    const check = a.refreshing ? "Checking weekly quota"
      : nextAutomaticCheck(a) ? "Weekly quota check scheduled"
      : "Refresh quota to verify the weekly reserve";
    if (!blocked) return indefinite(check);
    blocked += " · " + check;
  }
  if (a.gate === "limit" && !blocked) return indefinite(weeklyReason);
  if (quotaClass === "weeklyExhausted" && latestLimit !== quotaClass)
    blocked = "Weekly quota exhausted · " + blocked;
  return { blocked, availableAt, quotaClass };
}

function routeOrder(accounts, now = Date.now(), settings) {
  const routes = accounts.map((account) => ({
    account,
    count: Object.values(account.active).reduce((sum, n) => sum + n, 0),
    ...availability(account, now),
  }));
  const nextPriority = new Map(), activePriority = new Map();
  for (const { account: a, count, blocked } of routes) {
    if (blocked) continue;
    const priorities = count ? activePriority : nextPriority;
    priorities.set(a.provider, Math.max(priorities.get(a.provider) ?? -Infinity, a.priority));
  }
  for (const route of routes) {
    const { account: a, count, blocked } = route;
    if (count) {
      route.state = "Serving now × " + count;
      route.light = "serving";
    } else if (blocked) {
      route.state = blocked;
      route.light = a.disabled ? "disabled" : route.quotaClass || "blocked";
    } else if (settings?.routing_supported && settings[a.provider + "_routing"]) {
      const rank = staleEstimate(a) ? 0 : a.forecast?.rank;
      route.state = rank ? "New session rank " + rank : "Available";
      route.light = rank === 1 ? "next" : "fallback";
    } else {
      const first = a.priority === nextPriority.get(a.provider);
      const next = first && a.priority >= (activePriority.get(a.provider) ?? -Infinity);
      const provider = a.provider === "claude" ? "Claude" : "Codex";
      route.upNext = next;
      route.state = (next ? "Up next for " : first ? "Next fallback for " : "Fallback for ") + provider;
      route.light = next ? "next" : "fallback";
    }
  }
  return routes.sort(
    (a, b) =>
      (a.availableAt !== b.availableAt ? a.availableAt - b.availableAt : 0) ||
      b.account.priority - a.account.priority ||
      a.account.id.localeCompare(b.account.id),
  );
}

// Keep promotion order across provider tabs. Only the request count drives the live light.
let promoted = new Map();
function displayRoutes(accounts, now, settings, selected = "all") {
  const recent = [], rest = [];
  for (const route of routeOrder(accounts, now, settings)) {
    const last = Date.parse(route.account.last_active_at);
    if (route.count || (!route.blocked && last <= now && now < last + minute))
      recent.push(route);
    else rest.push(route);
  }
  const position = ({ account, count }) => promoted.get(account.id) ?? promoted.size + (count ? 0 : 1);
  recent.sort((a, b) => position(a) - position(b));
  promoted = new Map(recent.map(({ account }, i) => [account.id, i]));
  return recent.concat(rest).filter(({ account }) => selected === "all" || account.provider === selected);
}

function drawConnectionLights(routes) {
  const lights = byId("connectionLights");
  lights.replaceChildren();
  const names = routes.map(({ account }) => label(account).split("@").at(-1));
  for (const [i, { account, state, light, count, blocked }] of routes.entries()) {
    const name = names[i];
    const short = names.indexOf(name) === names.lastIndexOf(name) ? name : label(account);
    const item = el("li", short, light);
    item.title = label(account) + " · " + state + (count && blocked ? " · " + blocked + " for new requests" : "");
    item.setAttribute("aria-label", item.title);
    lights.append(item);
  }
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

function usageDetails(usage, expanded, account) {
  const details = el("details", undefined, "usage");
  details.open = expanded;
  const summary = el("summary");
  summary.append(
    el("span", "Usage · 15m"),
    el("span", number.format(usage.success) + " succeeded", usage.success ? "metric-good" : ""),
    el(
      "span",
      number.format(usage.failed) + " failed",
      failureTone(usage.failed, usage.success + usage.failed),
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
    "small",
    "P95 first token " +
      latency +
      " (n=" +
      number.format(usage.ttft_samples) +
      ")",
  );
  timing.title =
    "95th percentile of time to first token, after 20 successful streaming samples";
  details.append(summary);
  if (account?.last)
    details.append(el("small", "Last success " + date(account.last.at) + " · " + account.last.model));
  details.append(timing);
  const breakdown = el("div", undefined, "breakdown");
  const tokens = el("dl");
  for (const [label, key] of [
    ["Input tokens", "input_tokens"],
    ["Output tokens", "output_tokens"],
    ["Cached tokens", "cached_tokens"],
    ["Cache read tokens", "cache_read_tokens"],
    ["Cache creation tokens", "cache_creation_tokens"],
    ["Reasoning tokens", "reasoning_tokens"],
    ["Tracked requests", "tracked_requests"],
    ["Session account switches", "session_switches"],
  ]) {
    if (usage[key] != null) {
      const tone = key === "session_switches" ? failureTone(usage[key], usage.continuations) : "";
      tokens.append(el("dt", label), el("dd", number.format(usage[key]), tone));
    }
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
      tr.append(el("td", model.model),
        el("td", number.format(model.success), model.success ? "metric-good" : ""),
        el("td", number.format(model.failed), failureTone(model.failed, model.success + model.failed)));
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
  const statistics = provider === "statistics";
  if (!statistics && !counts.has(provider)) provider = "all";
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
  const statsTab = byId("tab-statistics");
  for (const tab of [...bar.children])
    if (tab !== statsTab && !counts.has(tab.dataset.provider)) tab.remove();
  statsTab.tabIndex = statistics ? 0 : -1;
  statsTab.setAttribute("aria-selected", String(statistics));
  byId("statisticsPanel").hidden = !statistics;
  byId("providerPanel").hidden = statistics;
  if (!statistics) byId("providerPanel").setAttribute("aria-labelledby", "tab-" + provider);
}

function chooseTab(tab) {
  if (!tab || tab.dataset.provider === provider) return;
  const leavingStats = provider === "statistics";
  if (leavingStats) usageReport.close();
  provider = tab.dataset.provider;
  draw();
  tab.focus();
  if (provider === "statistics") void usageReport.refresh();
  if (leavingStats) void load();
}

function canRefreshQuota(account, now = Date.now()) {
  const waiting = Date.parse(account.refresh_after) > now;
  return !account.disabled && !account.refreshing && !waiting;
}

function nextAutomaticCheck(a) {
  const next = Date.parse(a.next_auto_refresh);
  return next > 0 ? next : null;
}

function timeUntil(reset, now) {
  const minutes = Math.ceil((reset - now) / minute);
  if (minutes < 60) return minutes + "m";
  const hours = Math.floor(minutes / 60);
  if (hours >= 24) return Math.floor(hours / 24) + "d" + (hours % 24 ? " " + hours % 24 + "h" : "");
  return hours + "h" + (minutes % 60 ? " " + minutes % 60 + "m" : "");
}

// Host data can supersede an estimate between the two management reads.
function staleEstimate(a) {
  return ["weekly", "five_hour"].some((kind) =>
    (a.forecast?.[kind] && !a[kind + "_estimate"]) ||
    (a[kind + "_absent_at"] && a[kind]),
  );
}

// The v8 inventory includes the tier even when the displayed plan is Team.
// Tier multipliers approximate relative capacity. They are never routing weights.
function claudePlan(file) {
  const tier = String(file?.rate_limit_tier ?? "").trim().toLowerCase();
  const org = String(file?.organization_type ?? "").trim().toLowerCase();
  const match = tier.match(/(?:^|_)claude_max_(5|20)x$/);
  const weight = match ? Number(match[1]) : org === "claude_pro" ? 1 : null;
  const name = org === "claude_team" ? "Team" : match ? "Max " + weight + "x" :
    org === "claude_pro" ? "Pro" : org === "claude_max" ? "Max" : "";
  return { name, weight };
}

function weeklyLimit(a) {
  return a.override ? 100 : a.policy?.limit ?? 100;
}

function weeklyPool(accounts, now, display = {}, plan) {
  display.capacity = undefined;
  const members = accounts.filter((a) => !a.disabled && (a.policy?.limit !== 0 || a.override));
  if (!members.length) return "";
  let capacity = 0, remaining = 0, rate = 0, covered = 0, nextReset = Infinity, saved = 0;
  for (const a of members) {
    let w = a.weekly ?? a.sample;
    const stored = a.forecast?.pool_sample;
    if (!a.sample && !a.weekly_absent_at && stored && !w?.rejected &&
        (!w || Date.parse(stored.at) > Date.parse(w.at))) {
      w = stored;
      saved++;
    }
    const at = Date.parse(w?.at), reset = Date.parse(w?.reset);
    const used = w?.rejected ? 100 : w?.used;
    if (a.requiresSignIn || !(at <= now && now - at <= 75 * minute && reset > now) || !Number.isFinite(used))
      return "";
    // A newer host reading can already describe a different week.
    if (a.sample && (Math.abs(reset - Date.parse(a.sample.reset)) > 1000 || used < a.sample.used - 1e-10))
      return "";
    const weight = members.length === 1 ? 1 : a.plan?.weight;
    if (!weight) return "";
    const limit = weeklyLimit(a);
    capacity += weight * 100;
    remaining += weight * Math.max(0, limit - used);
    rate += weight * (a.forecast?.pool_rate ?? 0);
    covered = Math.max(covered, a.forecast?.pool_seconds ?? 0);
    nextReset = Math.min(nextReset, reset);
  }
  const usable = Math.round(1000 * remaining / capacity) / 10;
  display.tone = remainingTone(usable);
  // The host can report a newer balance or reset between the two management reads.
  const age = now - Date.parse(plan?.start);
  if (age >= -minute && age < 5 * minute && Date.parse(plan.end) > now && plan.points?.length &&
      Math.abs(plan.remaining - 100 * remaining / capacity) < 1e-8 &&
      (plan.resets.length ? Math.abs(Date.parse(plan.resets[0].at) - nextReset) <= 1000 : nextReset > Date.parse(plan.end)) &&
      !plan.gaps.some((gap) => Date.parse(gap.end) <= now)) {
    display.capacity = plan;
    covered = plan.observed_hours * 3600;
  }
  const source = saved ? " · " + saved + " saved " + (saved === 1 ? "reading" : "readings") : "";
  if (remaining === 0) {
    const recovery = display.capacity ? plan.resets.find(r => r.added > 0)?.at : nextReset;
    return "No usable weekly quota" + (recovery ? " until " + date(recovery) : " in the next 7 days") + source;
  }
  const balance = "~" + pct(usable) + " of weekly quota usable";
  const history = covered >= 60 ? " · " + timeUntil(Math.floor(covered / 60) * minute, 0) + " observed" : "";
  if (display.capacity) {
    const gap = plan.gaps[0];
    if (!gap) return balance + " · enough for 7 days" + history + source;
    const start = Date.parse(gap.start);
    display.tone = start <= now + 60 * minute ? "metric-bad" : "metric-warn";
    return balance + " · estimated to run out " + date(start) + history + source;
  }
  if (!rate) return balance + " · no recent usage trend" + history + source;
  const until = now + remaining / rate * 60 * minute;
  if (until < nextReset) display.tone = until < now + 60 * minute ? "metric-bad" : "metric-warn";
  return balance + (until >= nextReset
    ? " · enough until the next reset"
    : " · estimated to run out " + date(until)) + history + source;
}

function poolForecast(pool, accounts, now, display = {}, plan) {
  if (pool.complete && accounts.some(staleEstimate))
    return "Awaiting an updated forecast";
  const combine = !pool.complete || (!pool.empty_at && pool.accounts > 1);
  const weekly = (combine || plan) && weeklyPool(accounts, now, display, plan);
  // Keep actual outages and earlier five-hour limits ahead of the weekly model.
  const startAt = Date.parse(pool.empty_at);
  const firstGap = display.capacity?.gaps[0];
  const priorLimit = startAt <= now || (pool.five_hour_gap && (!firstGap || startAt <= Date.parse(firstGap.start)));
  if (weekly && (combine || (display.capacity && !priorLimit))) return weekly;
  if (!pool.complete)
    return `Partial forecast · ${pool.estimated} of ${pool.accounts} accounts`;
  if (!pool.empty_at) {
    display.tone = "metric-good";
    return "No quota gap projected";
  }
  const start = Date.parse(pool.empty_at);
  const end = Date.parse(pool.until);
  if (end <= now) return "Awaiting an updated forecast";
  display.tone = start <= now + 60 * minute ? "metric-bad" : "metric-warn";
  return "Projected quota gap " + (start <= now ? "now" : "from " + date(start)) +
    (end > start ? " until " + date(end) : "");
}

function capacityChart(plan) {
  const start = Date.parse(plan.start);
  const x = (at) => 1008 * (Date.parse(at) - start) / (Date.parse(plan.end) - start);
  const figure = el("figure", undefined, "capacityChart");
  const svg = document.createElementNS("http://www.w3.org/2000/svg", "svg");
  svg.setAttribute("viewBox", "0 0 1008 100");
  svg.setAttribute("preserveAspectRatio", "none");
  svg.setAttribute("role", "img");
  const gaps = plan.gaps.length === 1 ? "1 projected gap" : plan.gaps.length + " projected gaps";
  svg.setAttribute("aria-label", `Usable weekly quota from ${pct(plan.remaining)} now to ${pct(plan.points.at(-1).remaining)} in 7 days, with ${gaps}.`);
  function shape(tag, attrs, cls) {
    const node = document.createElementNS(svg.namespaceURI, tag);
    for (const [k, v] of Object.entries(attrs)) node.setAttribute(k, v);
    node.setAttribute("class", cls);
    svg.append(node);
  }
  for (let day = 1; day < 7; day++)
    shape("line", { x1: day * 144, x2: day * 144, y2: 100 }, "day");
  for (const gap of plan.gaps)
    shape("rect", { x: x(gap.start), width: Math.max(2, x(gap.end) - x(gap.start)), height: 100 }, "gap");
  // Insert the balances on both sides of each reset. Interpolating between
  // hourly readings alone would show quota returning before it is available.
  const points = [];
  for (const reset of plan.resets) {
    points.push({ at: reset.at, remaining: reset.remaining - reset.added + reset.unused }, reset);
  }
  for (const gap of plan.gaps) points.push({ at: gap.start, remaining: 0 });
  points.push(...plan.points);
  points.sort((a, b) => Date.parse(a.at) - Date.parse(b.at));
  const path = points.map((point) => `${x(point.at)},${100 - point.remaining}`).join(" ");
  shape("polygon", { points: `0,100 ${path} 1008,100` }, "fill");
  shape("polyline", { points: path }, "balance");
  for (const reset of plan.resets)
    shape("line", { x1: x(reset.at), x2: x(reset.at), y2: 100 }, "reset");
  const dates = el("figcaption", undefined, "chartScale");
  dates.append(el("span", date(plan.start)), el("span", date(plan.end)));
  figure.append(el("span", "100%"), svg, el("span", "0%"), dates);
  return figure;
}

function capacityPanel(provider, plan) {
  const section = el("section");
  const mode = plan.mode === "hourly" ? "time-of-day demand" : "average demand";
  section.append(el("h3", `${provider} · ${mode}`));
  const rates = el("div", undefined, "capacityRates");
  for (const [title, value, tone] of [
    ["Demand / day", plan.demand_per_day, plan.demand_per_day > plan.sustainable_per_day ? "metric-warn" : "metric-good"],
    ["Sustainable / day", plan.sustainable_per_day],
    ["Unmet demand", plan.unmet, plan.unmet > 0 ? "metric-bad" : "metric-good"],
    ["Unused at resets", plan.unused, plan.unused > 0 ? "metric-warn" : "metric-good"],
  ]) {
    const box = el("div");
    box.append(el("small", title), el("b", pct(value), tone));
    rates.append(box);
  }
  section.append(rates, capacityChart(plan), el("small", "Hourly balance as a share of the full weekly pool. Dashed lines mark resets. Red shading marks demand gaps."));
  for (const gap of plan.gaps) {
    const end = Date.parse(gap.end) === Date.parse(plan.end) ? "forecast end" : date(gap.end);
    const row = el("p", "Gap from ", "metric-bad");
    row.append(el("time", date(gap.start)), " to ", el("span", end), " · ", el("span", pct(gap.unmet) + " unmet"));
    section.append(row);
  }
  const resets = el("ul", undefined, "capacityResets");
  resets.setAttribute("aria-label", "Weekly resets");
  for (const reset of plan.resets) {
    const item = el("li");
    item.append(el("time", date(reset.at)), el("b", "+" + pct(reset.added)), el("small", pct(reset.unused) + " unused"));
    resets.append(item);
  }
  section.append(resets);
  return section;
}

// Host counters survive plugin reloads. Quota checks alone are not model traffic.
function hasModelTraffic(a) {
  return a.hostRequests || a.last || a.usage?.success > 0 || a.usage?.failed > 0 ||
    Object.values(a.active ?? {}).some((count) => count > 0);
}

function preferredAccount(accounts, now) {
  let first;
  for (const a of accounts) {
    if (!(a.forecast?.rank > 0) || availability(a, now).blocked) continue;
    if (staleEstimate(a)) return;
    if (!first || a.forecast.rank < first.forecast.rank) first = a;
  }
  return first;
}

function routingAdvice(routing) {
  if (!routing || typeof routing !== "object" || Array.isArray(routing)) return "";
  const changes = [];
  if (!routing["session-affinity"]) changes.push("session-affinity to true");
  const ttl = String(routing["session-affinity-ttl"] ?? "").trim();
  // An omitted TTL already defaults to one hour.
  if (ttl && !/^(?:1h(?:0m)?(?:0s)?|60m(?:0s)?|3600s)$/.test(ttl))
    changes.push("session-affinity-ttl to 1h");
  if (String(routing["session-affinity-rebind-on"]).trim().toLowerCase() !== "quota")
    changes.push("session-affinity-rebind-on to quota");
  return changes.length
    ? "For Claude cache reuse, consider setting " + changes.join(", ") + " in CLIProxyAPI routing."
    : "";
}

async function updateRoutingAdvice() {
  const note = byId("routingAdvice");
  note.hidden = !snapshot.settings?.claude_routing || !note.textContent;
  if (!snapshot.settings?.claude_routing || Date.now() < nextRoutingRead) return;
  nextRoutingRead = Date.now() + 5 * minute;
  const login = key;
  let advice = "";
  try {
    const res = await managementFetch("/v8/management/config/routing");
    if (res.ok) advice = routingAdvice(await res.json());
  } catch {
    // Optional host settings must not interrupt dashboard updates or sign out the user.
  }
  if (key !== login) return;
  note.textContent = advice;
  note.hidden = !snapshot.settings?.claude_routing || !advice;
}

function routeBadge(label, kind, hint) {
  const badge = el("span", label, "routeBadge " + kind);
  badge.tabIndex = 0;
  badge.setAttribute("data-hint", hint);
  badge.setAttribute("aria-label", hint);
  return badge;
}

function routingHint(settings, preferences, restores) {
  if (!settings.routing_supported)
    return "Forecast only. This version of CLIProxyAPI cannot apply the saved routing preferences.";
  if (!settings.claude_routing && !settings.codex_routing)
    return "Forecast routing is off. CLIProxyAPI chooses accounts as usual.";
  const counts = [];
  for (const [name, label] of [["claude", "Claude"], ["codex", "Codex"]]) {
    const restored = settings.binding_restore_supported ? restores?.[name] : 0;
    const stats = preferences?.[name] ?? {evaluated: 0, suggested: 0, lower_priority: 0};
    if (!settings[name + "_routing"] || (!stats.evaluated && !restored)) continue;
    const unit = stats.suggested === 1 ? "recommendation" : "recommendations";
    let line = `${label} · ${number.format(stats.evaluated)} evaluated · ${number.format(stats.suggested)} ${unit}`;
    if (settings.binding_outcomes_supported) {
      line += ` (${number.format(stats.lower_priority)} lower priority)`;
      line += ` · Host reported ${number.format(stats.applied ?? 0)} applied, ${number.format(stats.superseded ?? 0)} superseded, ${number.format(stats.unbound ?? 0)} unbound`;
    } else {
      line += ` · ${number.format(stats.lower_priority)} for a lower priority`;
    }
    if (restored) line += ` · ${number.format(restored)} restored`;
    counts.push(line + " since plugin start.");
  }
  return counts.length ? counts.join("\n")
    : "Forecast routing prefers accounts with at least an hour of quota for new sessions.";
}

function drawForecast(forecast, visible, now, settings, dropped = 0, preferences, restores, capacity) {
  byId("forecastSettings").hidden = !settings;
  const hint = byId("routingHint");
  const refresh = byId("refreshHint");
  refresh.hidden = !settings;
  hint.hidden = !settings;
  if (settings) {
    for (const name of Object.keys(settingDefaults))
      byId(name).setAttribute("aria-checked", String(settings[name] ?? settingDefaults[name]));
    hint.className = settings.routing_supported ? "" : "warn";
    hint.textContent = routingHint(settings, preferences, restores);
    hint.title = settings.binding_outcomes_supported
      ? "Applied means the host created or replaced a binding. Superseded means a concurrent binding won. Unbound means neither happened. Reports may be delayed or dropped."
      : "";
    refresh.textContent = settings.auto_refresh === false
      ? "Hourly checks are off. Refresh manually or use readings from traffic."
      : "Checks run every 45–75 minutes for all enabled Claude and Codex accounts. Missing readings trigger a check at startup.";
  }
  const pools = byId("forecastPools");
  const badges = new Map();
  const plans = [];
  pools.replaceChildren();
  for (const name of ["claude", "codex"]) {
    const pool = forecast?.providers?.[name];
    const accounts = visible.filter((a) => a.provider === name);
    if (!pool?.accounts || !accounts.some(hasModelTraffic)) continue;
    const line = el("p");
    const providerName = name === "claude" ? "Claude" : "Codex";
    const display = {};
    const text = poolForecast(pool, accounts, now, display, capacity?.[name]);
    if (display.capacity) plans.push([providerName, display.capacity]);
    line.append(
      el("b", pool.accounts > 1 ? `${providerName} pool (${pool.accounts} accounts)` : providerName),
      el("span", text, display.tone),
    );
    if (settings?.[name + "_routing"]) {
      const first = preferredAccount(accounts, now);
      if (first) {
        const verb = settings.routing_supported ? "prefer" : "would prefer";
        const text = `New ${providerName} sessions ${verb} ${label(first)} if the model is available.`;
        badges.set(first.id, routeBadge("Preferred", "preferred", text));
      }
    }
    pools.append(line);
  }
  const details = byId("capacity");
  details.hidden = !plans.length;
  details.ontoggle = () => {
    if (details.open) byId("capacityPlans").replaceChildren(...plans.map(([provider, plan]) => capacityPanel(provider, plan)));
  };
  details.ontoggle();
  const storage = byId("forecastStorage");
  const degraded = forecast?.storage === "unavailable";
  storage.className = degraded || dropped ? "warn" : "";
  storage.textContent = degraded
    ? "History storage unavailable. Estimates use in-memory readings only."
    : settings?.history_enabled === false
      ? "Forecasts continue in memory. Previously saved history stays on disk."
      : forecast?.storage === "memory" ? "History is kept in memory only." : "";
  if (dropped)
    storage.textContent = [storage.textContent, "Usage records skipped during this run: " + number.format(dropped)].filter(Boolean).join(" ");
  storage.hidden = !storage.textContent;
  byId("forecast").hidden = !pools.childElementCount;
  byId("forecastDetails").hidden = !settings && !storage.textContent;
  return badges;
}

function estimateText(estimate, reserve, now) {
  const limit = Date.parse(estimate.limit_at);
  const rate = estimate.rate > 0 && estimate.rate < 0.01 ? "<0.01" : number.format(estimate.rate);
  const pace = rate + " pts/h";
  if (Number.isFinite(limit)) {
    const when = limit > now ? "in " + timeUntil(limit, now) : "now";
    return `Est. ${reserve ? "reserve" : "limit"} ${when} · ${pace}`;
  }
  const left = estimate.unused == null ? "Reset first" : `Est. ${pct(estimate.unused)} unused at reset`;
  return left + " · " + pace;
}

function quotaWindow(account, kind, now, horizon, expanded = false) {
  const weekly = kind === "weekly";
  const sample = account[kind];
  const source = account[kind + "_source"];
  const fresh = account[kind + "_fresh"] && !(weekly && account.gate === "unknown");
  const estimate = account[kind + "_estimate"];
  const reserve = weekly && account.policy.limit != null ? complement(account.policy.limit) : null;
  const checked = Date.parse(account[kind + "_absent_at"]);
  const expandable = sample || checked > 0;
  const cell = el(expandable ? "details" : "div", undefined, "quotaWindow " + kind);
  const head = el(expandable ? "summary" : "div", undefined, "windowHead");
  if (expandable) cell.open = expanded;
  head.append(el("span", weekly ? "Weekly quota" : "5-hour limit", "cellTitle"));
  cell.append(head);
  if (!sample) {
    head.append(el("small", checked > 0 ? "No window reported" : "No reading yet"));
    if (checked > 0) cell.append(el("small", "Last checked " + date(checked)));
    return cell;
  }
  const reset = Date.parse(sample.reset);
  if (reset <= now) {
    head.append(el("small", "No reading since reset"));
    cell.append(el("small", "Last window ended " + date(reset)));
    return cell;
  }
  const prefix = fresh ? "" : "Last known · ";
  const limitClass = weekly ? "weeklyExhausted" : "fiveHourLimited";
  if (sample.used == null) {
    head.append(el("b", prefix + "Limit reached", limitClass));
  } else {
    const left = complement(sample.used);
    const balance = left > 0 && left < 0.01 ? "<0.01%" : pct(left);
    const exhausted = left === 0 || sample.rejected;
    let tone = remainingTone(left, account.override ? 0 : reserve ?? 0);
    if (!weekly && tone === "metric-bad") tone = "metric-warn";
    if (!fresh && now - Date.parse(sample.at) > 75 * minute) tone = "";
    head.append(el("b", prefix + balance + " left", "num " + (exhausted ? limitClass : tone)));
    const meter = el("span", undefined, fresh ? "meter" : "meter historical");
    const bar = el("i", undefined, exhausted ? (weekly ? "metric-bad" : "metric-warn") : tone);
    bar.style.width = left + "%";
    meter.append(bar);
    if (reserve != null) {
      const mark = el("em");
      mark.style.left = "clamp(0px," + reserve + "%,calc(100% - 2px))";
      mark.title = "Reserve " + pct(reserve);
      meter.append(mark);
    }
    head.append(meter);
  }
  const origin = source === "passive" ? " · from traffic" : source === "automatic" ? " · automatic" : "";
  head.append(el("small", "Resets " + date(reset) + " · in " + timeUntil(reset, now), "reset"));
  cell.append(el("small", (fresh ? "Updated " : "Measured ") + date(sample.at) + origin));
  if (fresh && estimate && !estimate.reached) {
    const limit = Date.parse(estimate.limit_at);
    const soon = account.forecast?.at_risk && limit < now + horizon * minute;
    if (soon) head.className += " atRisk";
    const note = el("small", estimateText(estimate, reserve && !account.override, now), soon ? "warn" : "");
    note.title = "Pace in percentage points per hour" +
      (limit > now ? " · Estimated cutoff " + date(limit) : "");
    cell.append(note);
  }
  return cell;
}

function appendRefreshControls(cell, account, now) {
  if (account.disabled) return;
  const readQuota = button("", () => refreshQuotas({ account_id: account.id }), "refreshQuota");
  const svg = document.createElementNS("http://www.w3.org/2000/svg", "svg");
  svg.setAttribute("viewBox", "0 0 24 24");
  svg.setAttribute("aria-hidden", "true");
  const path = document.createElementNS(svg.namespaceURI, "path");
  path.setAttribute("d", "M21 4v6h-6 M21 10a9 9 0 1 0 0 4");
  svg.append(path);
  readQuota.append(svg);
  const hint = [account.refreshing ? "Refreshing quota…" : "Refresh quota"];
  readQuota.disabled = !canRefreshQuota(account, now);
  if (account.refreshing) readQuota.setAttribute("aria-busy", "true");
  else if (readQuota.disabled) {
    const seconds = Math.ceil((Date.parse(account.refresh_after) - now) / 1000);
    const when = seconds < 60 ? "in " + seconds + "s" : date(account.refresh_after);
    hint.push("Refresh available " + when);
  }
  const next = nextAutomaticCheck(account);
  if (next && !account.refreshing)
    hint.push(next > now ? "Next automatic check " + date(next) : "Automatic check due now");
  readQuota.setAttribute("data-hint", hint.join("\n"));
  readQuota.setAttribute("aria-label", ["Refresh quota for " + label(account), ...hint.slice(1)].join(". "));
  cell.append(readQuota);
}

function freshReading(sample, now) {
  const at = Date.parse(sample?.at);
  return at <= now && now < at + 5 * minute && now < Date.parse(sample.reset);
}

function reserveAction(a, now) {
  const granted = a.override || (!a.fresh && Date.parse(a.policy.override_until) > now);
  const canGrant = (when) => a.fresh && freshReading(a.sample, when);
  const action = button(granted ? "Restore reserve" : "Use reserve this week", async () => {
    // A background tab can retain an enabled button after the reading expires.
    if (!granted && !canGrant(Date.now())) throw new Error("Refresh quota before using the reserve.");
    await save(a, { ...a.policy, override_until: granted ? null : a.sample.reset });
  }, "action");
  action.disabled = !granted && !canGrant(now);
  return action;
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

function cardHeader({ account: a, state, light, upNext, blocked, count, quotaClass }, preferred, now) {
  const identity = el("div", undefined, "cardHead");
  const meta = el("div", undefined, "cardMeta");
  meta.append(el("span", [a.provider, a.plan?.name, "Priority " + a.priority].filter(Boolean).join(" · "), "provider"));
  if (preferred || upNext) {
    const badges = el("span", undefined, "routeBadges");
    if (preferred) badges.append(preferred);
    if (upNext) badges.append(routeBadge("Up next", "upNext", state));
    meta.append(badges);
  }
  identity.append(meta, el("b", label(a)));
  appendRefreshControls(identity, a, now);
  if (upNext) return identity;

  const routing = el("div", undefined, "routing");
  routing.append(el("b", state, light));
  const active = Object.entries(a.active);
  if (active.length) {
    const names = (compact) => active.map(([model, n]) => {
      const name = compact ? model.replace(/^claude-/, "") : model;
      return active.length === 1 ? name : n + " × " + name;
    }).join(", ");
    const models = el("span", names(true), "models");
    models.title = names(false);
    routing.append(models);
  }
  if (blocked && count)
    routing.append(el("small", blocked + " for new requests", quotaClass || "warn"));
  identity.append(routing);
  return identity;
}

function draw() {
  drawTabs();
  const refresh = byId("refresh");
  if (provider === "statistics") {
    refresh.textContent = "Refresh statistics";
    refresh.disabled = false;
    return;
  }
  const now = Date.now();
  const visible =
    provider === "all" ? rows : rows.filter((a) => a.provider === provider);
  refresh.textContent = provider === "all"
    ? "Refresh all quotas"
    : `Refresh ${provider === "claude" ? "Claude" : "Codex"} quotas`;
  refresh.disabled = !visible.some((a) => canRefreshQuota(a, now));
  const routes = displayRoutes(rows, now, snapshot.settings, provider);
  drawConnectionLights(routes);
  const badges = drawForecast(snapshot.forecast, visible, now, snapshot.settings,
    snapshot.usage_history_dropped, snapshot.affinity_preferences, snapshot.binding_restores, snapshot.capacity);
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
  const focused = document.activeElement?.closest(".row");
  const focusedBadge = document.activeElement?.closest(".routeBadge");
  const previous = new Map([...byId("accounts").querySelectorAll(".row")].map((row) => [row.dataset.id, row]));
  const focusID = focused?.dataset.id,
    focusIndex = focused
      ? [...focused.querySelectorAll("button, summary")].indexOf(
          document.activeElement,
        )
      : -1;
  const content = document.createDocumentFragment();
  for (const route of routes) {
    const { account: a, count } = route;
    const row = el("article", undefined, "row");
    row.dataset.id = a.id;
    row.classList.toggle("isServing", count > 0);
    const expanded = (kind) => !!previous.get(a.id)?.querySelector("." + kind + "[open]");
    const windows = el("div", undefined, "quotaPair");
    windows.append(
      quotaWindow(a, "five_hour", now, snapshot.forecast?.horizon_minutes, expanded("five_hour")),
      quotaWindow(a, "weekly", now, snapshot.forecast?.horizon_minutes, expanded("weekly")),
    );
    if (a.error) windows.append(el("small", a.error, "warn"));
    const controls = el("div", undefined, "reserveControls");
    const change = button(
      a.policy.limit == null ? "Set reserve" : "Reserve " + pct(complement(a.policy.limit)),
      () => openEditor(a),
    );
    change.setAttribute("aria-label", "Edit weekly reserve for " + label(a));
    controls.append(change);
    if (a.policy.limit != null) change.title = "Use up to " + pct(a.policy.limit) + " of the weekly quota";
    if (a.policy.limit != null && a.policy.limit < 100) {
      const action = reserveAction(a, now);
      controls.append(action);
      if (action.disabled && !a.disabled && a.gate !== "unknown" && !a.refreshing)
        action.title = "Refresh quota before using the reserve.";
      if (a.override)
        controls.append(
          el(
            "small",
            "Full quota until " + date(a.policy.override_until),
            "ok",
          ),
        );
    }
    row.append(cardHeader(route, badges.get(a.id), now), windows, controls);
    if (a.usage) row.append(usageDetails(a.usage, expanded("usage"), a));
    content.append(row);
  }
  if (!rows.length)
    content.append(
      el("p", "No Claude or Codex OAuth connections found.", "empty"),
    );
  byId("accounts").replaceChildren(content);
  if (focused) {
    const row = [...byId("accounts").children].find((row) => row.dataset.id === focusID);
    const target = focusedBadge
      ? row?.getElementsByClassName(focusedBadge.className)[0]
      : row?.querySelectorAll("button, summary")[focusIndex];
    target?.focus({ preventScroll: true });
  }
  drawTimeline(routes.map((r) => r.account), now);
}
function drawTimeline(orderedAccounts, now) {
  const day = 86400000,
    today = new Date(now),
    start = new Date(today);
  start.setHours(0, 0, 0, 0);
  const todayIndex = (start.getDay() + 6) % 7;
  start.setDate(start.getDate() - todayIndex);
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
    const dayLabel = localDay(d);
    const tick = el("time", dayLabel);
    tick.dateTime = dayLabel;
    tick.title = dayLabel;
    if (i === todayIndex) tick.setAttribute("aria-current", "date");
    if ((i - todayIndex) % 3 !== 0) tick.className = "minor";
    if (i === todayIndex + 7) tick.className = "minor nextWeek";
    dates.append(tick);
  }
  fragment.append(header);
  for (const a of orderedAccounts) {
    const line = el("div", undefined, "timelineRow"),
      lane = el("div", undefined, "lane");
    const name = el("small", label(a), "timelineName");
    line.append(name, lane);
    function segment(begin, finish, tag, description, cls) {
      const l = x(begin),
        r = x(finish);
      if (!(l < r)) return;
      const seg = el(tag, undefined, cls);
      seg.style.left = l + "%";
      seg.style.width = r - l + "%";
      seg.title = description;
      seg.setAttribute("aria-label", description);
      lane.append(seg);
    }
    const w = a.weekly, reset = Date.parse(w?.reset);
    if (reset > now && Date.parse(w.at) <= now) {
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
      function balance(text, reason, cls) {
        const status = el("b", text, cls);
        status.title = reason + " · Reset " + date(reset);
        name.append(status);
      }
      const left = weeklyLimit(a) - w.used;
      if (w.rejected || w.used >= 100) {
        balance("0%", "Weekly quota exhausted", "weeklyExhausted");
      } else if (left <= 0 || a.gate === "limit") {
        balance("Reserve", "Weekly reserve reached", "warn");
      } else if (a.disabled || a.requiresSignIn || a.gate === "unknown" || w.used == null) {
        balance("—", "No usable reading");
      } else {
        balance(left < 0.01 ? "<0.01%" : pct(left), "Last measured " + date(w.at));
        segment(reset - 7 * day, now, "i", "Elapsed in this window", "past");
        const estimate = a.weekly_estimate;
        const until = estimate?.unused != null ? reset : Math.min(reset, Date.parse(estimate?.limit_at));
        if (freshReading(w, now) && Number.isFinite(until)) {
          segment(now, until, "i", "Estimated weekly quota until " + date(until), "projected");
        } else {
          segment(now, reset, "i", "No usage trend · Reset " + date(reset), "unestimated");
        }
      }
      segment(reset, reset + 7 * day, "b", "Next window from " + date(reset));
    }
    const marker = el("em");
    marker.style.left = x(today) + "%";
    lane.append(marker);
    fragment.append(line);
  }
  fragment.append(
    el(
      "small",
      "Usable after reserves · Green from now to estimated limit · Dotted if unknown · Dashed after reset",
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

function matchesEstimate(estimate, original, visible, now) {
  if (!estimate || !original || !visible) return false;
  const at = Date.parse(estimate.at);
  const reset = Date.parse(estimate.reset);
  // The host can timestamp the same headers later than the provider's HTTP Date.
  // A later matching observation must never extend the original estimate's TTL.
  return at <= now && now < at + 5 * minute && at === Date.parse(original.at) &&
    reset === Date.parse(original.reset) && now < reset && Math.abs(reset - Date.parse(visible.reset)) <= 1000 &&
    !!original.rejected === !!visible.rejected &&
    (original.used === visible.used || (original.used != null && visible.used != null &&
      Math.abs(original.used - visible.used) < 1e-10));
}

function mergeQuotaWindows(account, file, now) {
  const observations = [file?.quota, ...Object.values(file?.model_quotas || {})];
  function merge(windowMinutes, sample, source, absent) {
    const original = sample;
    const absentAt = Date.parse(absent);
    for (const obs of observations) {
      const candidate = hostQuotaWindow(account.provider, obs, now, windowMinutes);
      if (!candidate) continue;
      const at = Date.parse(candidate.at);
      if (at <= absentAt || (["manual", "automatic"].includes(source) && at <= Date.parse(sample.at))) continue;
      const next = latestQuotaSample(sample, candidate);
      if (sample !== next) {
        sample = next;
        source = "passive";
      }
    }
    const fresh = freshReading(sample, now);
    const estimate = account.forecast?.[windowMinutes === 300 ? "five_hour" : "weekly"];
    const matches = fresh && matchesEstimate(estimate, original, sample, now);
    return { sample, source, fresh, estimate: matches ? estimate : undefined };
  }
  const fiveHour = merge(300, account.five_hour, account.five_hour_source, account.five_hour_absent_at);
  const weekly = merge(10080, account.sample, account.sample_source, account.weekly_absent_at);
  return {
    five_hour: fiveHour.sample, five_hour_source: fiveHour.source, five_hour_fresh: fiveHour.fresh,
    weekly: weekly.sample, weekly_source: weekly.source, weekly_fresh: weekly.fresh,
    five_hour_estimate: fiveHour.estimate, weekly_estimate: weekly.estimate,
  };
}
async function load(afterSave = false) {
  if (!key || loading || (writing && !afterSave)) return;
  const read = loading = Symbol();
  try {
    const [status, credentials] = await Promise.all([
      request(api + "/status"),
      request("/v8/management/credentials"),
    ]);
    const data = await status.json(),
      native = await credentials.json();
    if (read !== loading) return;
    const byAuth = new Map((native.files || []).map((f) => [f.id, f]));
    const now = Date.now();
    rows = data.accounts.map((a) => {
      const f = byAuth.get(a.id);
      return {
        ...a,
        ...mergeQuotaWindows(a, f, now),
        plan: a.provider === "claude" ? (f?.organization_type || f?.rate_limit_tier ? claudePlan(f) : a.plan) : undefined,
        hostRequests: f?.success > 0 || f?.failed > 0,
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
    void updateRoutingAdvice();
  } catch (e) {
    if (read === loading) notify(e.message);
  } finally {
    if (read === loading) loading = null;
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
async function saveConfig(update, message) {
  if (writing) throw new Error("Another change is saving. Please try again.");
  writing = true;
  // Discard any status poll that began before this edit.
  loading = null;
  for (const name of Object.keys(settingDefaults))
    byId(name).setAttribute("aria-disabled", "true");
  try {
    const res = await request(configPath),
      cfg = await res.json(),
      etag = res.headers.get("ETag");
    if (!etag) throw new Error("Missing configuration version. Refresh and try again.");
    update(cfg);
    await request(configPath, {
      method: "PUT",
      headers: { "Content-Type": "application/json", "If-Match": etag },
      body: JSON.stringify(cfg),
    });
    notify(message);
  } finally {
    await load(true);
    writing = false;
    for (const name of Object.keys(settingDefaults))
      byId(name).setAttribute("aria-disabled", "false");
  }
}
for (const name of Object.keys(settingDefaults)) {
  const control = byId(name);
  control.onclick = async () => {
    if (!snapshot.settings || writing) return;
    const previous = snapshot.settings[name] ?? settingDefaults[name];
    try {
      await saveConfig((cfg) => {
        if ((cfg[name] ?? settingDefaults[name]) !== previous)
          throw new Error("This setting has changed. Refresh and try again.");
        cfg[name] = !previous;
      }, control.textContent + " preference saved.");
    } catch (e) {
      notify(e.message);
    }
  };
}
async function save(a, policy) {
  await saveConfig((cfg) => {
    if (!equalRule(cfg.accounts?.[a.id], a.policy))
      throw new Error("This limit has changed. Refresh and try again.");
    const accounts = { ...cfg.accounts };
    if (policy.limit == null) delete accounts[a.id];
    else {
      accounts[a.id] = { limit: policy.limit };
      if (policy.override_until)
        accounts[a.id].override_until = policy.override_until;
    }
    cfg.accounts = accounts;
  }, "Saved for " + label(a));
  if (byId("editor").open) byId("editor").close();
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
  if (provider === "statistics") return usageReport.refresh();
  try {
    await refreshQuotas(provider === "all" ? {} : { provider });
  } catch (e) {
    notify(e.message);
  }
};
byId("login").onsubmit = async (e) => {
  e.preventDefault();
  nextRoutingRead = 0;
  byId("routingAdvice").textContent = "";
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
  if (!document.hidden && provider !== "statistics") load();
}, 2000);
