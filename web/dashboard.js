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
    if (res.status === 400 && path === api + "/reserve-access")
      throw new Error(await res.text());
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

// A measured 100% remains conclusive until reset. A rejection alone does not.
function validPoolReading(w, now) {
  const at = Date.parse(w?.at), reset = Date.parse(w?.reset);
  const used = w?.rejected ? 100 : w?.used;
  const spent = w?.used === 100 && reset - at <= (7 * 1440 + 1) * minute;
  return at <= now && reset > now && (spent || now - at <= 75 * minute) &&
    Number.isFinite(used) && used >= 0 && used <= 100;
}

function weeklyReading(a, now) {
  const w = a.weekly ?? a.sample;
  const stored = a.forecast?.pool_sample;
  if (!a.sample && !a.weekly_absent_at && !(w?.rejected && Date.parse(w.reset) > now) && validPoolReading(stored, now) &&
      (!w || Date.parse(stored.at) > Date.parse(w.at))) return stored;
  return w;
}

// /status computes capacity and its inputs together. A stream can finish
// before /credentials returns. Keep that newer reading on the account card.
function projectionReading(a, now, plan) {
  return weeklyReading((plan && a.poolSnapshot) || a, now);
}

function windowConflict(original, live, limit) {
  if (original === live) return false;
  if (!original || !live || Math.abs(Date.parse(original.reset) - Date.parse(live.reset)) > 1000) return true;
  const blocked = w => !!w.rejected || w.used >= limit;
  return blocked(original) !== blocked(live);
}

function quotaWarning(a, now) {
  if (a.error !== "Quota service returned HTTP 401") return a.error;
  if (a.requiresSignIn) return "Sign in again · HTTP 401";
  if (Date.parse(a.access_token_expires_at) <= now) {
    const retry = Date.parse(a.next_refresh_after);
    return "OAuth expired · HTTP 401" + (retry > now ? " · retry " + date(retry) : "");
  }
  return a.error;
}

function poolMember(a) {
  return !a.disabled && (a.policy?.limit !== 0 || a.override);
}

function weeklyPool(accounts, now, display = {}, plan) {
  display.capacity = undefined;
  display.issue = "";
  display.waiting = "";
  display.tone = "";
  display.saved = [];
  const members = accounts.filter(poolMember);
  if (!members.length) return "";
  const matched = new Set();
  const saved = [];
  let capacity = 0, remaining = 0, nextReset = Infinity;
  for (const a of members) {
    const w = projectionReading(a, now, plan);
    if (a.requiresSignIn || !validPoolReading(w, now)) {
      const reason = quotaWarning(a, now) || (a.requiresSignIn ? "Sign-in required" : "");
      if (reason) display.issue = label(a) + " · " + reason;
      else display.waiting = label(a) + (w ? " · weekly reading expired" : " · no weekly reading");
      return "";
    }
    const limit = weeklyLimit(a);
    const live = weeklyReading(a, now);
    if (windowConflict(w, live, limit)) {
      display.waiting = label(a) + (Math.abs(Date.parse(w.reset) - Date.parse(live?.reset)) > 1000
        ? " · weekly reset times differ" : " · weekly limit or reserve status changed");
      return "";
    }
    if (w === a.forecast?.pool_sample) saved.push(a);
    const reset = Date.parse(w.reset), used = w.rejected ? 100 : w.used;
    // A newer host reading can already describe a different week.
    const changedReset = a.sample && Math.abs(reset - Date.parse(a.sample.reset)) > 1000;
    if (a.sample && (changedReset || used < a.sample.used - 1e-10)) {
      display.waiting = label(a) + (changedReset ? " · weekly reset times differ" : " · weekly usage readings differ");
      return "";
    }
    const weight = members.length === 1 ? 1 : a.plan?.weight;
    if (!weight) {
      display.issue = label(a) + " · unknown plan size";
      return "";
    }
    const available = Math.max(0, limit - used);
    capacity += weight * 100;
    remaining += weight * available;
    nextReset = Math.min(nextReset, reset);
    // Two accounts can change in opposite directions between the management
    // reads, leaving the pool total unchanged but invalidating both cutoffs.
    const key = a.forecast?.pool_key;
    const win = plan?.windows?.[key];
    if (key && win && win.weight === weight && win.priority === a.priority && win.limit === limit &&
        win.next_limit === (a.policy?.limit ?? 100) &&
        (!win.next_limit_at || (Date.parse(win.next_limit_at) >= Date.parse(win.reset) &&
          Date.parse(win.next_limit_at) <= Date.parse(plan.end))) &&
        Math.abs(win.remaining - available) < 1e-8 && Math.abs(Date.parse(win.reset) - reset) <= 1000 &&
        (!available || !win.limit_at || (Date.parse(win.limit_at) > now && Date.parse(win.limit_at) <= Date.parse(win.reset))))
      matched.add(key);
    else if (plan && !display.waiting) display.waiting = label(a) + " · forecast inputs changed";
  }
  const usable = Math.round(1000 * remaining / capacity) / 10;
  display.tone = remainingTone(usable);
  const age = now - Date.parse(plan?.start);
  if (matched.size === members.length && Object.keys(plan.windows).length === members.length &&
      age >= -minute && age < 5 * minute && Date.parse(plan.end) > now && plan.points?.length &&
      Math.abs(plan.remaining - 100 * remaining / capacity) < 1e-8 &&
      (plan.resets.length ? Math.abs(Date.parse(plan.resets[0].at) - nextReset) <= 1000 : nextReset > Date.parse(plan.end)) &&
      !plan.gaps.some((gap) => Date.parse(gap.end) <= now)) {
    display.capacity = plan;
  }
  display.saved = saved;
  if (remaining === 0) {
    const recovery = display.capacity ? plan.resets.find(r => r.added > 0)?.at : nextReset;
    return "No usable weekly quota" + (recovery ? " until " + date(recovery) : " in the next 7 days");
  }
  const balance = "~" + pct(usable) + " of weekly quota usable";
  if (!display.capacity) {
    if (!plan) return balance + " · gathering shared readings";
    const reason = age >= 5 * minute || Date.parse(plan.end) <= now ? "forecast expired"
      : Object.keys(plan.windows).length !== members.length ? "pool membership changed"
      : display.waiting || "forecast no longer matches the current window";
    return balance + " · " + reason;
  }
  const covered = plan.observed_hours * 3600;
  const history = covered >= 60 ? " · " + timeUntil(Math.floor(covered / 60) * minute, 0) + " observed" : "";
  const gap = plan.gaps[0];
  if (!gap) return balance + (display.weeklyOnly ? " · no weekly gap forecast" : " · enough for 7 days") + history;
  const start = Date.parse(gap.start);
  display.tone = start <= now + 60 * minute ? "metric-bad" : "metric-warn";
  return balance + (display.weeklyOnly ? " · weekly gap at full demand " : " · estimated to run out ") + date(start) + history;
}

// A changed five-hour block invalidates only the short forecast. Always
// measure freshness from the input used by the simulation.
function currentOutlook(pool, accounts, now) {
  const outlook = pool.short_term;
  const at = Date.parse(outlook?.at);
  if (!(at <= now && now - at < 5 * minute)) return;
  const members = accounts.filter(poolMember);
  if (members.length !== pool.accounts) return;
  for (const a of members) {
    if (a.requiresSignIn || (!a.poolSnapshot && a.quota_changed)) return;
    const w = (a.poolSnapshot || a).five_hour;
    const live = a.five_hour;
    // The host retains expired headers across restarts. A missing window
    // in the snapshot conflicts only with a current measurement or hold.
    const hold = Date.parse(live?.reset) > now && (live.rejected || live.used >= 100);
    const reset = Date.parse(w?.reset);
    if (reset > at && reset <= now) return;
    if ((reset > now || hold || freshReading(live, now)) && windowConflict(w, live, 100)) return;
    if (freshReading(w, at) && !freshReading(w, now) && !w.rejected && w.used < 100) return;
    const b = outlook.blocks?.[a.forecast?.pool_key];
    if (b && (!w || Math.abs(Date.parse(b.end) - Date.parse(w.reset)) > 1000 ||
      b.confirmed !== Boolean(w.rejected || w.used >= 100))) return;
  }
  return outlook;
}

function interruptionText(gap, now, outlook) {
  const start = Date.parse(gap.start);
  const estimated = start > Date.parse(outlook.at) || Object.values(outlook.blocks || {}).some(
    b => !b.confirmed && Date.parse(b.start) <= start && Date.parse(b.end) > start);
  return (estimated ? "Estimated 5-hour pool gap " : "5-hour pool gap ") +
    (start <= now ? "now" : "from " + date(start)) + " · earliest return " + date(gap.end);
}

function poolForecast(pool, accounts, now, display = {}, plan) {
  display.weeklyOnly = !!pool.short_term;
  const weekly = weeklyPool(accounts, now, display, plan);
  display.warning = "";
  display.gap = false;
  const outlook = (!plan || display.capacity) && currentOutlook(pool, accounts, now);
  if (outlook) {
    if (display.capacity) display.capacity = { ...plan, short_term: outlook };
    const gap = outlook.gaps?.[0];
    const blocks = accounts.map(a => ({ a, b: outlook.blocks?.[a.forecast?.pool_key] }))
      .filter(({ b }) => b).sort((x, y) => Date.parse(x.b.start) - Date.parse(y.b.start));
    if (gap) {
      const firstWeekly = display.capacity?.gaps[0];
      const joined = pool.five_hour_gap && firstWeekly?.end === gap.start && pool.until === gap.end;
      display.gap = joined || !firstWeekly || Date.parse(gap.start) <= Date.parse(firstWeekly.start);
      display.warning = joined
        ? "Weekly and 5-hour limits " + (Date.parse(pool.empty_at) <= now ? "now" : "from " + date(pool.empty_at)) +
          " · earliest return " + date(pool.until)
        : interruptionText(gap, now, outlook);
      if (display.gap) display.tone = Date.parse(joined ? pool.empty_at : gap.start) <= now + 60 * minute
        ? "metric-bad" : "metric-warn";
    } else if (blocks.length) {
      const { a, b } = blocks.find(({ b }) => !b.confirmed) || blocks[0];
      display.warning = label(a) + (b.confirmed ? " · 5-hour limit until " + date(b.end)
        : " · estimated 5-hour limit " + date(b.start));
    }
    if (outlook.unknown)
      display.warning += (display.warning ? " · " : "") + "5-hour estimate missing for " +
        outlook.unknown + (outlook.unknown === 1 ? " account" : " accounts");
    if (outlook.mixed && blocks.some(({ b }) => !b.confirmed)) display.warning += " · mixed plans, approximate";
    if (outlook.unknown && display.tone !== "metric-bad") display.tone = "metric-warn";
  } else if (pool.short_term && display.capacity) {
    display.warning = "Awaiting updated 5-hour readings";
    display.tone = "metric-warn";
  }
  const start = Date.parse(pool.empty_at), end = Date.parse(pool.until);
  if (!pool.short_term && (!plan || display.capacity) && pool.complete && pool.five_hour_gap &&
      end > now && start < end && !accounts.some(staleEstimate))
    display.warning = "5-hour limits may interrupt service " + (start <= now ? "now" : "from " + date(start)) + " until " + date(end);
  if (weekly) return weekly;
  if (display.issue) {
    display.tone = "metric-warn";
    return "Weekly forecast unavailable · " + display.issue;
  }
  return pool.complete ? "Awaiting update · " + (display.waiting || "weekly readings")
    : `Partial forecast · ${pool.estimated} of ${pool.accounts} accounts`;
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
  for (const gap of plan.short_term?.gaps || [])
    shape("rect", { x: x(gap.start), width: Math.max(2, x(gap.end) - x(gap.start)), height: 100 }, "shortGap");
  for (const reset of plan.resets)
    shape("line", { x1: x(reset.at), x2: x(reset.at), y2: 100 }, "reset");
  const dates = el("figcaption", undefined, "chartScale");
  dates.append(el("span", date(plan.start)), el("span", date(plan.end)));
  figure.append(el("span", "100%"), svg, el("span", "0%"), dates);
  return figure;
}

function capacityPanel(provider, plan) {
  const section = el("section");
  const mode = plan.mode === "hourly" ? "rolling 24-hour profile" : "average demand";
  section.append(el("h3", `${provider} · ${mode}`));
  const rates = el("div", undefined, "capacityRates");
  for (const [title, value, tone] of [
    ["Demand / day", plan.demand_per_day, plan.demand_per_day > plan.sustainable_per_day ? "metric-warn" : "metric-good"],
    ["Sustainable / day", plan.sustainable_per_day],
    ["Unmet weekly demand", plan.unmet, plan.unmet > 0 ? "metric-bad" : "metric-good"],
    ["Unused at resets", plan.unused, plan.unused > 0 ? "metric-warn" : "metric-good"],
  ]) {
    const box = el("div");
    box.append(el("small", title), el("b", pct(value), tone));
    rates.append(box);
  }
  section.append(rates, capacityChart(plan), el("small", "Hourly balance as a share of the full weekly pool. Dashed lines mark resets. Red shading marks demand gaps."));
  for (const gap of plan.short_term?.gaps || [])
    section.append(el("small", interruptionText(gap, Date.parse(plan.start), plan.short_term), "warn"));
  for (const gap of plan.gaps) {
    const end = Date.parse(gap.end) === Date.parse(plan.end) ? "forecast end" : date(gap.end);
    const row = el("p", "Weekly gap at full demand from ", "metric-bad");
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
      : "Checks run every 45–75 minutes for all enabled Claude and Codex accounts, or every 20–30 minutes within 10 points of the reserve. Below 5 points, requests need a reading under 5 minutes old. Temporary failures retry after about 30 seconds, then at longer intervals.";
  }
  const pools = byId("forecastPools");
  const savedRows = [];
  const badges = new Map();
  const plans = new Map();
  pools.replaceChildren();
  for (const name of ["claude", "codex"]) {
    const pool = forecast?.providers?.[name];
    const accounts = visible.filter((a) => a.provider === name);
    if (!pool?.accounts || !accounts.some(hasModelTraffic)) continue;
    const line = el("p");
    const providerName = name === "claude" ? "Claude" : "Codex";
    const display = {};
    const text = poolForecast(pool, accounts, now, display, capacity?.[name]);
    for (const a of display.saved) {
      const w = a.forecast.pool_sample;
      const balance = w.used === 100 ? "Exhausted until " + date(w.reset)
        : pct(100 - w.used) + " left before reserves";
      savedRows.push(el("small", `${providerName} · ${label(a)} · Measured ${date(w.at)} · ${balance}`));
    }
    if (display.capacity) {
      plans.set(name, display.capacity);
      line.title = "Forecast calculated " + date(display.capacity.start, true) + ". Account cards may show newer readings.";
    }
    line.append(
      el("b", pool.accounts > 1 ? `${providerName} pool (${pool.accounts} accounts)` : providerName),
      el("span", display.gap ? display.warning : text, display.tone),
    );
    if (display.gap) line.append(el("small", text));
    else if (display.warning) line.append(el("small", display.warning, "warn"));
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
  details.hidden = !plans.size;
  details.ontoggle = () => {
    if (details.open) byId("capacityPlans").replaceChildren(...Array.from(plans, ([provider, plan]) =>
      capacityPanel(provider === "claude" ? "Claude" : "Codex", plan)));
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
  const count = savedRows.length;
  byId("savedBalances").hidden = !count;
  byId("savedBalancesTitle").textContent = count === 1
    ? "Forecast uses a saved balance for 1 account"
    : `Forecast uses saved balances for ${count} accounts`;
  byId("savedBalancesRows").replaceChildren(...savedRows);
  byId("forecast").hidden = !pools.childElementCount;
  byId("forecastDetails").hidden = !settings && !storage.textContent && !count;
  return { badges, plans };
}

function paceText(rate) {
  return (rate > 0 && rate < 0.01 ? "<0.01" : number.format(rate)) + " pts/h";
}

function quotaWindow(account, kind, now, horizon, expanded = false, projection) {
  const weekly = kind === "weekly";
  const sample = weekly ? weeklyReading(account, now) : account[kind];
  const saved = sample && sample === account.forecast?.pool_sample;
  const source = saved ? "saved" : account[kind + "_source"];
  const fresh = !saved && account[kind + "_fresh"] && !(weekly && account.gate === "unknown");
  const estimate = weekly ? projection : fresh && account.five_hour_estimate;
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
  const origin = saved ? " · saved reading" : source === "passive" ? " · from traffic" : source === "automatic" ? " · automatic" : "";
  head.append(el("small", "Resets " + date(reset) + " · in " + timeUntil(reset, now), "reset"));
  cell.append(el("small", (fresh ? "Updated " : "Measured ") + date(sample.at) + origin));
  if (estimate && (weekly ? estimate.remaining > 0 : !estimate.reached)) {
    const limit = Date.parse(estimate.limit_at);
    const soon = limit < now + horizon * minute;
    if (soon) head.className += " atRisk";
    const when = limit > now ? "in " + timeUntil(limit, now) : "now";
    const threshold = reserve && !account.override ? "reserve" : "limit";
    const text = Number.isFinite(limit) ? `Est. ${threshold} ${when}`
      : estimate.unused == null ? "Reset first" : `Est. ${pct(estimate.unused)} unused at reset`;
    const note = el("small", weekly ? text : text + " · " + paceText(estimate.rate), soon ? "warn" : "");
    note.title = (weekly ? "Weekly pool projection" : "Pace in percentage points per hour") +
      (limit > now ? " · Estimated cutoff " + date(limit) : "");
    if (weekly && fresh && account.weekly_estimate?.rate)
      note.title += " · Recent account pace " + paceText(account.weekly_estimate.rate);
    cell.append(note);
  }
  if (weekly && estimate?.next_limit > 0 && estimate.next_limit_at)
    cell.append(el("small", "After reset · estimated " + (estimate.next_limit < 100 ? "reserve" : "limit") +
      " at " + date(estimate.next_limit_at)));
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

function clientAccess(a, now) {
  if (Date.parse(a.reserve_access?.until) > now) return a.reserve_access;
  if (Date.parse(a.policy.reserve_access?.until) > now)
    return { ...a.policy.reserve_access, mode: "until" };
  return null;
}

function accessSummary(grant) {
  const scope = grant.mode === "session" ? (grant.claimed ? "One session" : "Next session") : "API key";
  return scope + " · " + grant.client + " · Keep " + pct(grant.keep) + " · Until " + date(grant.until);
}

function reserveAction(a, now, clients = snapshot.reserve_clients) {
  const access = clientAccess(a, now);
  if (access) {
    const revoke = button("Revoke access", () => access.mode === "until"
      ? save(a, { limit: a.policy.limit })
      : saveAccess(a, { mode: "revoke" }), "warn");
    revoke.setAttribute("aria-label", "Revoke reserve access for " + access.client + " on " + label(a));
    return revoke;
  }
  const granted = a.override || (!a.fresh && Date.parse(a.policy.override_until) > now);
  const scoped = !granted && clients?.length && a.policy.limit > 0 && a.policy.limit < 100;
  const canGrant = (when) => a.fresh && freshReading(a.sample, when);
  const text = granted ? "Restore reserve" : scoped ? "Reserve access…" : "Release for all this week…";
  const action = button(text, async () => {
    // A background tab can retain an enabled button after the reading expires.
    if (!granted && !canGrant(Date.now())) throw new Error("Refresh quota before using the reserve.");
    if (!granted) return openAccessEditor(a, scoped ? clients : []);
    await save(a, { ...a.policy, override_until: null });
  }, "action");
  action.disabled = !granted && (a.disabled || !canGrant(now));
  return action;
}

function coverageTime(seconds) {
  if (seconds <= 0) return "0m";
  if (seconds < 60) return "<1m";
  const minutes = Math.round(seconds / 60);
  return minutes < 60 ? minutes + "m" : Math.floor(minutes / 60) + "h " + twoDigits(minutes % 60) + "m";
}

async function previewReserve(a, mode, keep) {
  // A slow response for a previous choice can only update its detached node.
  const result = el("div");
  byId("accessPreview").replaceChildren(result);
  if (a.sample.used >= 100 || a.policy.limit === 0) {
    result.append(el("small", a.sample.used >= 100 ? "No weekly quota left to release."
      : "Paused accounts are outside the pool forecast."));
    return;
  }
  if (mode !== "all" && (!Number.isInteger(keep) || keep < 1 ||
      keep >= complement(Math.max(a.policy.limit, a.sample.used)))) {
    result.append(el("small", "Choose a valid emergency reserve to preview coverage."));
    return;
  }
  result.append(el("small", "Estimating coverage…"));
  let preview;
  try {
    const res = await request(api + "/reserve-preview", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ account_id: a.id, mode, keep }),
    });
    preview = await res.json();
  } catch {
    result.replaceChildren(el("small", "Could not load coverage preview.", "warn"));
    return;
  }
  if (!preview) {
    result.replaceChildren(el("small", "No pool forecast for this account yet."));
    return;
  }
  const { next_reset, added_seconds, gap_seconds } = preview;
  const times = el("div", undefined, "releaseTimes");
  function metric(label, value, tone) {
    const item = el("div");
    item.append(el("small", label), el("strong", coverageTime(value), tone));
    times.append(item);
  }
  metric("Added coverage", added_seconds, added_seconds ? "ok" : "");
  metric("Remaining gap", gap_seconds, gap_seconds ? "warn" : "ok");
  const scope = mode === "all" ? "" : mode === "session"
    ? " Assumes one continuous marked session carries all demand."
    : " Assumes all requests use the full grant.";
  result.replaceChildren(el("small", "Next pool reset · " + date(next_reset)), times,
    el("small", "Weekly quota estimate only." + scope));
}

function openAccessEditor(a, clients) {
  const dialog = byId("accessEditor"), client = byId("accessClient"),
    mode = byId("accessMode"), keep = byId("accessKeep"), submit = byId("grantAccess"),
    hint = byId("accessHint"), error = byId("accessError");
  byId("accessAccount").textContent = label(a) + " · Reserve " + pct(complement(a.policy.limit));
  const allClients = el("option", "All clients");
  allClients.value = "";
  client.replaceChildren(...clients.map(name => Object.assign(el("option", name), { value: name })), allClients);
  client.value = clients[0] || "";
  byId("accessTarget").hidden = !clients.length;
  mode.value = "15m";
  keep.value = "5";
  error.hidden = true;
  function update() {
    const all = !clients.length || client.selectedIndex === clients.length;
    byId("accessScope").hidden = byId("accessDuration").hidden = byId("accessFloor").hidden = keep.disabled = all;
    submit.textContent = all ? "Release for all this week" : "Grant access";
    submit.className = all ? "warn" : "primary";
    hint.className = all ? "warn" : "";
    hint.textContent = all
      ? "Every client can use the entire reserve until " + date(a.sample.reset) + "."
      : (mode.value === "session" ? "The first session to use the reserve within 15 minutes claims access. It expires after 1 hour idle. " : "") +
        "Access ends on weekly reset, restart or policy change.";
    error.hidden = true;
    return previewReserve(a, all ? "all" : mode.value, all ? 0 : keep.valueAsNumber);
  }
  client.onchange = mode.onchange = keep.oninput = update;
  byId("accessForm").onsubmit = async (event) => {
    event.preventDefault();
    if (writing) return;
    const current = rows.find(row => row.id === a.id);
    try {
      if (!current?.fresh || !freshReading(current.sample, Date.now()) ||
          Math.abs(Date.parse(a.sample.reset) - Date.parse(current.sample.reset)) > 1000 ||
          !equalRule(current.policy, a.policy) || current.disabled || current.override || clientAccess(current, Date.now()))
        throw new Error("Account changed or reading expired. Refresh quota and try again.");
      if (!clients.length || client.selectedIndex === clients.length) {
        await save(a, { limit: a.policy.limit, override_until: a.sample.reset });
      } else {
        const floor = keep.valueAsNumber;
        if (!Number.isInteger(floor) || floor < 1 || floor >= complement(a.policy.limit) || floor >= complement(current.sample.used))
          throw new Error("Keep a whole percentage of at least 1% and less than both the reserve and remaining quota.");
        if (!snapshot.reserve_clients?.includes(client.value))
          throw new Error("API key changed. Refresh and try again.");
        await saveAccess(a, { client: client.value, mode: mode.value, keep: floor });
      }
      dialog.close();
    } catch (e) {
      error.textContent = e.message;
      error.hidden = false;
    }
  };
  const preview = update();
  dialog.showModal();
  return preview;
}
byId("cancelAccess").onclick = () => byId("accessEditor").close();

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
  const { badges, plans } = drawForecast(snapshot.forecast, visible, now, snapshot.settings,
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
      quotaWindow(a, "weekly", now, snapshot.forecast?.horizon_minutes, expanded("weekly"),
        plans.get(a.provider)?.windows[a.forecast?.pool_key]),
    );
    if (a.error) windows.append(el("small", quotaWarning(a, now), "warn"));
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
      const access = clientAccess(a, now);
      if (access) {
        const summary = el("small", accessSummary(access), "warn");
        if (access.admissions != null) summary.title = number.format(access.admissions) + " reserve requests admitted";
        controls.append(summary);
      } else if (a.override)
        controls.append(
          el(
            "small",
            "All clients · Full quota until " + date(a.policy.override_until),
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
  drawTimeline(routes.map((r) => r.account), now, plans);
}

// Seven rolling days, with local midnights positioned on the actual time axis.
function coverageScale(now, end) {
  const x = t => Math.max(0, Math.min(100, 100 * (t - now) / (end - now)));
  const dates = el("div", undefined, "dates");
  dates.append(el("time", "Now"));
  const grid = [];
  const d = new Date(now);
  d.setHours(24, 0, 0, 0);
  for (; +d < end; d.setDate(d.getDate() + 1)) {
    const pos = x(+d);
    grid.push(pos);
    if (pos < 8 || pos > 86 || localDay(d) === localDay(new Date(end))) continue;
    const tick = el("time", localDay(d));
    tick.style.left = pos + "%";
    dates.append(tick);
  }
  const last = el("time", localDay(new Date(end)), "axisEnd");
  last.title = "Forecast ends " + date(end);
  dates.append(last);
  function lane() {
    const bar = el("div", undefined, "lane");
    for (const pos of grid) {
      const line = el("span", undefined, "dayTick");
      line.style.left = pos + "%";
      bar.append(line);
    }
    return bar;
  }
  function segment(bar, begin, finish, cls, description, text) {
    const left = x(begin), width = x(finish) - left;
    if (!(width > 0)) return;
    const part = el("i", undefined, cls);
    if (text) part.append(el("span", text));
    part.style.left = left + "%";
    part.style.width = width + "%";
    part.title = description;
    part.setAttribute("role", "img");
    part.setAttribute("aria-label", description);
    bar.append(part);
  }
  return { now, end, x, dates, lane, segment };
}

function coverageGaps(group, plan, axis) {
  const { now, end, lane, segment } = axis;
  const line = el("div", undefined, "timelineRow poolRow");
  const bar = lane();
  const accounts = Object.values(plan.windows);
  const count = accounts.filter(w => w.remaining > 0).length;
  line.append(el("b", count + " of " + accounts.length + " with weekly quota"), bar);
  group.append(line);
  const list = el("ol", undefined, "gapList");
  let from = now;
  for (const gap of plan.gaps) {
    const start = Math.max(now, Date.parse(gap.start)), stop = Date.parse(gap.end);
    if (stop <= start) continue;
    segment(bar, from, start, "projected", "Usable weekly quota until " + date(start));
    const mins = Math.floor(stop / minute) - Math.floor(start / minute);
    const elapsed = mins >= 60 ? Math.floor(mins / 60) + "h " + twoDigits(mins % 60) + "m"
      : mins > 0 ? mins + "m" : "<1m";
    const duration = stop >= end && mins > 0 ? "≥" + elapsed : elapsed;
    const range = (start === now ? "Now" : date(start)) + " → " +
      (stop >= end ? "forecast end" : date(stop));
    segment(bar, start, stop, "poolGap", "Weekly gap at full demand · " + range, duration);
    const item = el("li");
    item.append(el("b", duration), el("span", range));
    list.append(item);
    from = stop;
  }
  segment(bar, from, end, "projected", "Usable weekly quota through " + date(end));
  for (const gap of plan.short_term?.gaps || [])
    segment(bar, Date.parse(gap.start), Date.parse(gap.end), "shortGap", interruptionText(gap, now, plan.short_term));
  return list;
}

function accountCoverage(a, plan, axis) {
  const { now, end, x, lane, segment } = axis;
  const line = el("div", undefined, "timelineRow");
  const name = el("small", label(a), "timelineName");
  const bar = lane();
  line.append(name, bar);
  const w = projectionReading(a, now, plan);
  const win = plan?.windows[a.forecast?.pool_key];
  const sample = Date.parse(w?.at) <= now && Date.parse(w.reset) > now;
  const reset = Date.parse(win?.reset ?? (sample ? w.reset : a.weekly_blocked_until));
  const empty = sample ? w.rejected || w.used >= 100 : reset > now;
  const left = sample && w.used != null ? weeklyLimit(a) - w.used : null;
  let status = "—";
  if (a.disabled || (a.policy?.limit === 0 && !a.override)) status = "Paused";
  else if (empty) status = "0%";
  else if (a.gate === "limit" || (left != null && left <= 0)) status = "Reserve";
  else if (!a.requiresSignIn && left > 0 && validPoolReading(w, now)) status = left < 0.01 ? "<0.01%" : pct(left);
  const balance = el("b", status);
  if (sample) balance.title = (w === a.forecast?.pool_sample ? "Saved reading " : "Measured ") + date(w.at);
  name.append(balance);
  if (!win) {
    if (status !== "Paused") {
      const blocked = empty || status === "Reserve";
      if (blocked && reset > now)
        segment(bar, now, reset, "depleted", "No usable weekly quota until " + date(reset));
      segment(bar, blocked && reset > now ? reset : now, end, "unestimated", "No pool projection");
    }
  } else {
    const cut = win.limit_at ? Date.parse(win.limit_at) : reset;
    let detail = "Estimated weekly quota until " + date(Math.min(cut, end));
    if (a.weekly_estimate?.rate) detail += " · Recent account pace " + paceText(a.weekly_estimate.rate);
    if (win.remaining > 0) segment(bar, now, cut, "projected", detail);
    segment(bar, cut, reset, "depleted", "No usable weekly quota from " + date(cut) + " until " + date(reset));
    if (reset < end && win.next_limit > 0) {
      const next = win.next_limit_at ? Date.parse(win.next_limit_at) : end;
      segment(bar, reset, next, "projected", "Usable after reset " + date(reset) + " until " + date(next));
      segment(bar, next, end, "depleted", "Weekly quota projected to run out " + date(next));
    }
  }
  const block = plan?.short_term?.blocks?.[a.forecast?.pool_key];
  if (block) {
    const text = (block.confirmed ? "5-hour limit" : "Estimated 5-hour limit") +
      " · " + date(block.start) + " → " + date(block.end);
    segment(bar, Date.parse(block.start), Date.parse(block.end), "shortGap", text);
  }
  if (reset > now && reset < end && status !== "Paused") {
    const tick = el("span", undefined, "resetTick");
    tick.style.left = x(reset) + "%";
    tick.title = "Weekly reset " + date(reset);
    tick.setAttribute("role", "img");
    tick.setAttribute("aria-label", tick.title);
    bar.append(tick);
  }
  return line;
}

// A 49-minute hold would occupy less than 0.5% of the weekly chart.
function shortTimeline(outlook, now) {
  const section = el("div", undefined, "shortTimeline");
  const end = Date.parse(outlook.at) + 300 * minute;
  const axis = coverageScale(now, end);
  const bar = axis.lane();
  const labels = el("div", undefined, "chartScale");
  labels.append(el("span", "Now"), el("span", "Next 5 hours"), el("span", date(end)));
  section.append(labels, bar);
  for (const gap of outlook.gaps) {
    const text = interruptionText(gap, now, outlook);
    axis.segment(bar, Date.parse(gap.start), Date.parse(gap.end), "shortGap", text);
    section.append(el("small", text, "warn"));
  }
  if (outlook.rate > 0) section.append(el("small", "Recent 5-hour pool pace · " + paceText(outlook.rate) +
    (outlook.mixed ? " · approximate across plan sizes" : "")));
  return section;
}

function drawTimeline(orderedAccounts, now, plans = new Map()) {
  const groups = [];
  for (const provider of ["claude", "codex"]) {
    const accounts = orderedAccounts.filter(a => a.provider === provider);
    if (!accounts.length) continue;
    const plan = plans.get(provider);
    const axis = coverageScale(now, plan ? Date.parse(plan.end) : now + 7 * 86400000);
    const group = el("section", undefined, "coverageGroup");
    const header = el("div", undefined, "timelineRow coverageScale");
    const name = el("h3", provider === "claude" ? "Claude pool" : "Codex pool");
    if (plan) {
      const n = plan.gaps.length;
      const temporary = plan.short_term?.gaps?.length;
      const uncertain = plan.short_term?.unknown;
      const status = n ? n + (n === 1 ? " weekly gap" : " weekly gaps") : temporary ? "5-hour gap" :
        uncertain ? "Partial 5-hour forecast" : "No weekly gaps";
      name.append(el("span", status, n ? "metric-bad" : temporary || uncertain ? "metric-warn" : ""));
    } else {
      name.append(el("span", accounts.some(hasModelTraffic) ? "No projection" : "No usage yet"));
    }
    header.append(name, axis.dates);
    group.append(header);
    const gaps = plan && coverageGaps(group, plan, axis);
    for (const a of accounts) group.append(accountCoverage(a, plan, axis));
    if (gaps?.childElementCount) {
      if (plan.short_term?.gaps?.length)
        group.append(el("small", "Weekly gaps assume uninterrupted demand. A 5-hour pause can delay weekly depletion."));
      group.append(gaps);
    }
    if (plan?.short_term?.gaps?.length) group.append(shortTimeline(plan.short_term, now));
    groups.push(group);
  }
  byId("windows").hidden = !groups.length;
  byId("timeline").replaceChildren(...groups);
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
    const fraction = numeric(prefix + "utilization");
    if (rejected && !headers.has(prefix + "utilization")) used = null;
    else {
      if (!Number.isFinite(fraction) || fraction < 0) return null;
      // Match headerWindow in passive_quota.go, including exact percentage cutoffs.
      used = Math.round(Math.min(1, fraction) * 1e12) / 1e10;
    }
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
      // Match recordUsage. A lower traffic reading cannot reopen a locked
      // reserve in the same week or refresh the age of its original reading.
      if (windowMinutes === 10080 && account.gate === "limit" && original && !candidate.rejected &&
          candidate.used < original.used && Date.parse(original.reset) > now && Date.parse(candidate.reset) > now &&
          Math.abs(Date.parse(original.reset) - Date.parse(candidate.reset)) <= 1000) continue;
      const next = latestQuotaSample(sample, candidate);
      if (sample !== next) {
        sample = next;
        source = "passive";
      }
    }
    const fresh = freshReading(sample, now);
    const estimate = account.forecast?.[windowMinutes === 300 ? "five_hour" : "weekly"];
    const matches = fresh && matchesEstimate(estimate, original, sample, now);
    const changed = sample !== original && (!original || original.used !== sample.used ||
      !!original.rejected !== !!sample.rejected || Math.abs(Date.parse(original.reset) - Date.parse(sample.reset)) > 1000);
    return { sample, source, fresh, changed, estimate: matches ? estimate : undefined };
  }
  const fiveHour = merge(300, account.five_hour, account.five_hour_source, account.five_hour_absent_at);
  const weekly = merge(10080, account.sample, account.sample_source, account.weekly_absent_at);
  return {
    quota_changed: fiveHour.changed || weekly.changed,
    five_hour: fiveHour.sample, five_hour_source: fiveHour.source, five_hour_fresh: fiveHour.fresh,
    weekly: weekly.sample, weekly_source: weekly.source, weekly_fresh: weekly.fresh,
    five_hour_estimate: fiveHour.estimate, weekly_estimate: weekly.estimate,
  };
}
async function readDashboard(signal, workweekZone) {
  const [status, credentials] = await Promise.all([
    request(api + "/status" + (workweekZone ? "?workweek=" + encodeURIComponent(workweekZone) : ""), { signal }),
    request("/v8/management/credentials", { signal }),
  ]);
  const data = await status.json(),
    native = await credentials.json();
  const byAuth = new Map((native.files || []).map((f) => [f.id, f]));
  const now = Date.now();
  const accounts = data.accounts.map((a) => {
    const f = byAuth.get(a.id);
    const poolSnapshot = data.capacity?.[a.provider] ? a : undefined;
    const tier = !poolSnapshot?.plan?.weight && (f?.organization_type || f?.rate_limit_tier) ? claudePlan(f) : a.plan;
    return {
      ...a,
      ...mergeQuotaWindows(a, f, now),
      poolSnapshot,
      plan: a.provider === "claude" ? tier : undefined,
      hostRequests: f?.success > 0 || f?.failed > 0,
      cooldowns: f?.cooldowns,
      requiresSignIn: f?.requires_sign_in,
      access_token_expires_at: f?.access_token_expires_at,
      next_refresh_after: f?.next_refresh_after,
      unavailable: f?.unavailable ?? a.unavailable,
      disabled: f?.disabled ?? a.disabled,
      next_retry_after: f?.next_retry_after ?? a.next_retry_after,
    };
  });
  return { data, accounts };
}

async function load(afterSave = false) {
  if (!key || loading || (writing && !afterSave)) return;
  const read = loading = Symbol();
  try {
    const { data, accounts } = await readDashboard();
    if (read !== loading) return;
    rows = accounts;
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
  byId("accessReset").hidden = !clientAccess(a, Date.now());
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
  const x = a?.reserve_access, y = b?.reserve_access;
  return (
    (a?.limit ?? null) === (b?.limit ?? null) &&
    +new Date(a?.override_until || 0) === +new Date(b?.override_until || 0) &&
    x?.client === y?.client && x?.keep === y?.keep &&
    +new Date(x?.until || 0) === +new Date(y?.until || 0) &&
    +new Date(x?.reset || 0) === +new Date(y?.reset || 0)
  );
}
async function writeDashboard(write, message) {
  if (writing) throw new Error("Another change is saving. Please try again.");
  writing = true;
  // Discard any status poll that began before this edit.
  loading = null;
  for (const name of Object.keys(settingDefaults))
    byId(name).setAttribute("aria-disabled", "true");
  try {
    await write();
    notify(message);
  } finally {
    await load(true);
    writing = false;
    for (const name of Object.keys(settingDefaults))
      byId(name).setAttribute("aria-disabled", "false");
  }
}
function saveAccess(a, grant) {
  return writeDashboard(() => request(api + "/reserve-access", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ account_id: a.id, ...grant }),
  }), (grant.mode === "revoke" ? "Reserve access revoked for " : "Reserve access granted to " + grant.client + " on ") + label(a));
}
function saveConfig(update, message) {
  return writeDashboard(async () => {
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
  }, message);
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
  if (limit === edit.policy.limit) return byId("editor").close();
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
