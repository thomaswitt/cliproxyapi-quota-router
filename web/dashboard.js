"use strict";
const byId = (id) => document.getElementById(id);
const plugin = "weekly-quota-router";
const api = "/v0/management/plugins/" + plugin;
const configPath = "/v8/management/config/plugins/configs/" + plugin;
const settingDefaults = { claude_routing: true, codex_routing: false, history_enabled: true, auto_refresh: true };
const number = new Intl.NumberFormat("en-GB", { maximumFractionDigits: 2 });
const weekday = new Intl.DateTimeFormat("en-GB", { weekday: "short" });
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
  selectedProject,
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
// Compute once on the entire inventory. Filtering out a sibling must never
// change which connection an alert, rank or timeline label refers to.
function connectionLabels(accounts) {
  const domain = a => a.email?.match(/^[^@\s]+@([^@\s]+)$/)?.[1].toLowerCase();
  const counts = new Map();
  for (const a of accounts) counts.set(domain(a), (counts.get(domain(a)) || 0) + 1);
  return accounts.map(a => {
    const key = domain(a);
    return { ...a, shortLabel: key && counts.get(key) === 1 ? key : label(a) };
  });
}
const connectionLabel = a => a.shortLabel || label(a);
function notify(text) {
  for (const name of ["account", "settings"]) {
    if (byId(name + "Dialog").open) byId(name + "Notice").textContent = text || "";
  }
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
      selectedProject = undefined;
      rows = [];
      document.querySelectorAll("dialog[open]").forEach(dialog => dialog.close());
      byId("settingsButton").hidden = true;
      byId("updated").textContent = "";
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

// Keep the host's exact model timer. A provider rejection also covers
// the short interval before the next management snapshot sees that timer.
function mergedCooldowns(native, holds, now) {
  const confirmed = holds?.filter(h => ["team_daily", "model"].includes(h.reason) && Date.parse(h.retry_at) > now);
  if (!confirmed?.length) return native;
  const result = [...(native || [])];
  for (const h of confirmed) {
    const index = result.findIndex(c => c.scope === "model" && c.model_key === h.model && Date.parse(c.retry_at) > now);
    if (index < 0) {
      result.push({ scope: "model", model_key: h.model, reason: "quota", retry_at: h.retry_at, daily: h.reason === "team_daily" });
    } else if (h.reason === "team_daily" && Math.abs(Date.parse(result[index].retry_at) - Date.parse(h.retry_at)) <= minute) {
      result[index] = { ...result[index], daily: true };
    }
  }
  return result;
}

function modelDisplay(name) {
  // Claude 3 IDs put the version before the family.
  const normalized = name.replace(/^claude-(\d+(?:-\d+)?)-(opus|sonnet|haiku)\b/i, "claude-$2-$1");
  const parts = normalized.match(/^claude-(opus|sonnet|haiku)-(\d+)(?:-(\d{1,2}))?(?:-(\d{4})(\d{2})(\d{2}))?$/i);
  if (!parts) return { label: name };
  const [, family, major, minor, year, month, day] = parts;
  const version = family[0].toUpperCase() + family.slice(1) + " " + major + (minor ? "." + minor : "");
  const date = year && [year, month, day].join("-");
  return { label: date ? version + " · " + date : version, date };
}

function modelLabel(name) {
  return modelDisplay(name).label;
}

// A model can be rejected while both measured windows still have quota.
// The host timer determines when it can retry. A matching rejection only
// explains the timer, never creates a new hold from an old header.
function modelLimits(a, now) {
  if (a.provider !== "claude" || a.disabled || a.requiresSignIn || a.gate === "limit" ||
      Date.parse(a.weekly_blocked_until) > now) return [];
  for (const w of [a.weekly ?? a.sample, a.five_hour])
    if (Date.parse(w?.reset) > now && (w.rejected || w.used >= 100)) return [];
  const limits = [];
  for (const c of activeCooldowns(a, now)) {
    if (c.scope !== "model" || !c.model_key || c.reason !== "quota") continue;
    const retry = Date.parse(c.retry_at);
    const obs = a.model_quotas?.[c.model_key];
    const signals = new Headers(obs?.signals);
    const prefix = "anthropic-ratelimit-unified-";
    const reset = Number(signals.get(prefix + "reset")) * 1000;
    const daily = Date.parse(obs?.observed_at) <= now && Math.abs(retry - reset) <= minute &&
      signals.get(prefix + "status") === "rejected" &&
      signals.get(prefix + "overage-disabled-reason") === "team_daily_limit_reached";
    limits.push({ model: c.model_key, retry, daily: daily || c.daily === true });
  }
  return limits.sort((x, y) => x.retry - y.retry);
}

// Check each affected model across the pool. Other models on the same
// account may still work. Do not extrapolate demand through a model hold.
function modelInterruption(accounts, now) {
  const members = accounts.filter(poolMember);
  const limits = members.flatMap(a => modelLimits(a, now).map(l => ({ ...l, account: a })));
  if (!limits.length) return;
  const blocked = [];
  for (const model of new Set(limits.map(l => l.model))) {
    let retry = Infinity;
    for (const a of members) {
      const restriction = activeCooldowns(a, now).find(c => c.scope === "model" && c.model_key === model);
      if (!restriction && a.models?.length && !a.models.includes(model)) continue;
      const { availableAt } = availability(a, now);
      // An unknown gate has no confirmed retry time. It cannot prove a
      // model-wide outage, even when every other connection has a timer.
      if (!Number.isFinite(availableAt) && a.gate === "unknown") {
        retry = 0;
        break;
      }
      const ready = Math.max(availableAt, restriction ? Date.parse(restriction.retry_at) : 0);
      retry = Math.min(retry, ready);
    }
    if (retry > now && Number.isFinite(retry)) blocked.push({ model, retry });
  }
  const start = new Date(now).toISOString();
  if (!blocked.length) {
    // The usual estimate assumes demand can spill over to every account.
    // Keep the remaining quota visible without promising that fallback.
    return { at: start, restricted: true, gaps: [], blocks: {} };
  }
  const retry = Math.min(...blocked.map(b => b.retry));
  const first = blocked.filter(b => Math.floor(b.retry / minute) === Math.floor(retry / minute));
  const names = first.map(b => modelLabel(b.model)).sort().join(", ");
  const daily = limits.find(l => l.daily && first.some(b => b.model === l.model));
  const end = new Date(retry).toISOString();
  return { at: start, modelNames: names, daily, gaps: [{ start, end }], blocks: {} };
}

function availability(a, now) {
  const indefinite = (blocked) => ({ blocked, availableAt: Infinity });
  if (a.accountRestricted) return indefinite("Account restricted");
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
    waitUntil(first, "All models temporarily unavailable · first retry " + date(first, true));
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
    waitUntil(retry, "Retry after " + date(retry, true));
  }
  // An aggregate retry may describe just one model even when siblings can serve.
  if (!credentials.length && !(a.models?.length && modelRetries.size) && (a.unavailable || !a.cooldowns)) {
    const retry = Date.parse(a.next_retry_after);
    if (retry > now) waitUntil(retry, "Retry after " + date(retry, true));
    else if (a.unavailable && !(retry > 0)) return indefinite("Provider unavailable");
  }
  if (a.gate === "unknown") {
    const check = a.refreshing ? "Checking weekly quota"
      : nextAutomaticCheck(a) ? "Weekly quota check scheduled"
      : "Refresh quota to check the reserve";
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
      route.state = count + (count === 1 ? " active request" : " active requests");
      route.light = "serving";
    } else if (blocked) {
      route.state = blocked;
      route.light = a.disabled ? "disabled" : route.quotaClass || "blocked";
    } else if (settings?.routing_supported && settings[a.provider + "_routing"]) {
      const rank = staleEstimate(a) ? 0 : a.forecast?.rank;
      route.state = rank ? "Choice for new sessions · #" + rank : idleQuotaLabel(a, now);
      route.light = rank === 1 ? "next" : "fallback";
    } else {
      const first = a.priority === nextPriority.get(a.provider);
      const next = first && a.priority >= (activePriority.get(a.provider) ?? -Infinity);
      const provider = a.provider === "claude" ? "Claude" : "Codex";
      route.upNext = next;
      route.state = (next ? "Up next for " : first ? "First backup for " : "Backup for ") + provider;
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

function modelStyle(name) {
  if (!name) return { order: 1, color: "#acb4b1" };
  if (name === "claude-opus-5-6") return { order: 2, color: "#829bff" };
  if (name === "claude-sonnet-5-6") return { order: 0, color: "#56cfda" };
  let hash = 0;
  for (const char of name) hash = (Math.imul(hash, 31) + char.charCodeAt(0)) >>> 0;
  const sonnet = /\bsonnet\b/i.test(name);
  const opus = /\bopus\b/i.test(name);
  const hue = sonnet ? 155 + hash % 12 : opus ? 245 + hash % 20 : 185 + hash % 155;
  return {
    order: sonnet ? 0 : opus ? 2 : 1,
    color: `hsl(${hue} 68% ${opus ? 80 : 64 + Math.floor(hash / 155) % 10}%)`,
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
    bar.title = `${ago ? ago + "s ago" : "This second"} · ${value} active` +
      (breakdown ? "\n" + breakdown : "");
    if (value === peak) peakDescription = breakdown;
    fragment.append(bar);
  });
  chart.replaceChildren(fragment);
  const spark = byId("sparkHistory");
  spark.replaceChildren(...[...chart.children].map(node => node.cloneNode(true)));
  byId("sparkPeak").textContent = "Peak " + peak;
  const live = models.filter(m => m.active).sort((a, b) => b.active - a.active);
  const mix = byId("mix");
  mix.replaceChildren();
  for (const { label, active, color } of live.slice(0, 2)) {
    const item = el("span");
    const name = modelLabel(label);
    const dot = el("i");
    dot.style.backgroundColor = color;
    item.append(dot, el("span", name), el("b", "× " + active));
    mix.append(item);
  }
  if (live.length > 2) mix.append(el("span", "+" + (live.length - 2)));
  chart.setAttribute(
    "aria-label",
    `Up to ${peak} active requests in the last ${history.length} seconds.` +
      (peakDescription ? " At the peak · " + peakDescription + "." : ""),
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
    item.title = model.label + " · " + model.active + " active now";
    legend.append(item);
  }
  byId("chartEmpty").hidden = peak > 0 || models.length > 0;
}

function button(text, fn, cls) {
  const b = el("button", text, cls);
  b.onclick = () => Promise.resolve(fn()).catch((e) => notify(e.message));
  return b;
}

function usageDetails(usage, account) {
  const details = el("section", undefined, "usage");
  const summary = el("div", undefined, "usageSummary");
  summary.append(
    el("span", "Provider attempts · 15 min"),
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
    "First token (p95) " +
      latency +
      " (n=" +
      number.format(usage.ttft_samples ?? 0) +
      ")",
  );
  timing.title =
    "95% of successful streams received their first token within this time. Shown after 20 samples.";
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
    ["Tokens read from cache", "cache_read_tokens"],
    ["Tokens written to cache", "cache_creation_tokens"],
    ["Reasoning tokens", "reasoning_tokens"],
    ["Tracked requests", "tracked_requests"],
    ["Account switches", "session_switches"],
  ]) {
    if (usage[key] != null) {
      const tone = key === "session_switches" ? failureTone(usage[key], usage.continuations) : "";
      tokens.append(el("dt", label), el("dd", number.format(usage[key]), tone));
    }
  }
  breakdown.append(tokens);
  if (usage.models?.length) {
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

function reportTab() {
  return provider === "statistics" || provider === "projects";
}

function drawTabs() {
  const counts = new Map([["all", rows.length]]);
  for (const a of rows)
    counts.set(a.provider, (counts.get(a.provider) || 0) + 1);
  const projectTab = byId("tab-projects");
  projectTab.hidden = !snapshot.projects_enabled;
  if (projectTab.hidden) selectedProject = undefined;
  if (provider === "projects" && projectTab.hidden) {
    usageReport.close();
    provider = "all";
  }
  if (!reportTab() && !counts.has(provider)) provider = "all";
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
  const reports = [byId("tab-statistics"), projectTab];
  for (const tab of [...bar.children])
    if (!reports.includes(tab) && !counts.has(tab.dataset.provider)) tab.remove();
  for (const tab of reports) {
    const active = provider === tab.dataset.provider;
    tab.tabIndex = active ? 0 : -1;
    tab.setAttribute("aria-selected", String(active));
  }
  byId("statisticsPanel").hidden = !reportTab();
  byId("providerPanel").hidden = reportTab();
  byId(reportTab() ? "statisticsPanel" : "providerPanel").setAttribute("aria-labelledby", "tab-" + provider);
}

function chooseTab(tab) {
  if (!tab || tab.hidden || tab.dataset.provider === provider) return;
  const leavingReport = reportTab();
  if (leavingReport) usageReport.close();
  provider = tab.dataset.provider;
  draw();
  tab.focus();
  if (reportTab()) void usageReport.refresh();
  else if (leavingReport) void load();
}

function canRefreshQuota(account, now = Date.now()) {
  const waiting = Date.parse(account.refresh_after) > now;
  return !account.disabled && !account.refreshing && !waiting;
}

function nextAutomaticCheck(a) {
  if (a.auto_refresh_paused || snapshot.settings?.auto_refresh === false) return null;
  const next = Date.parse(a.next_auto_refresh);
  return next > 0 ? next : null;
}

function quotaPauseLabel() {
  return snapshot.settings?.auto_refresh === false ? "Automatic quota checks are off" : "Automatic quota checks paused";
}

function timeUntil(reset, now) {
  const minutes = Math.ceil((reset - now) / minute);
  if (minutes < 60) return minutes + "m";
  const hours = Math.floor(minutes / 60);
  if (hours >= 24) return Math.floor(hours / 24) + "d" + (hours % 24 ? " " + hours % 24 + "h" : "");
  return hours + "h" + (minutes % 60 ? " " + minutes % 60 + "m" : "");
}

// Elapsed time uses whole minutes. Countdown rounding would make a reading
// appear five minutes old before it actually expires.
function readingAge(at, now) {
  const elapsed = Math.floor((now - at) / minute);
  return elapsed > 0 ? timeUntil(elapsed * minute, 0) + " ago" : "<1m ago";
}

// An incomplete check cannot erase a reading or a confirmed limit. Only
// explain the newest diagnostic once the original five-minute TTL expires.
function fiveHourCheck(a, now) {
  const w = a.five_hour;
  const absent = Date.parse(a.five_hour_absent_at);
  if (freshReading(w, now) && (Number.isFinite(w.used) || w.rejected))
    return { known: true, measured: true };
  const noWindow = { text: "No window", detail: "No 5h window reported", noWindow: true };
  let last = { text: "No reading", detail: "No quota data yet" };
  for (const [at, result] of [
    [Date.parse(w?.at), { text: "Last reading", detail: Date.parse(w?.reset) > now ? "Last 5h reading" : "No update since reset", stale: true }],
    [absent, noWindow],
    [Date.parse(a.five_hour_null_at), noWindow],
    [Date.parse(a.five_hour_invalid_at), { text: "Invalid reading", detail: "Invalid 5-hour reading" }],
    [Date.parse(a.five_hour_missing_at), { text: "No reading", detail: "5-hour limit missing from quota check" }],
    [Date.parse(a.five_hour_stale_at), { text: "Stale at check", detail: "Outdated 5-hour reading", stale: true }],
  ]) {
    if (at <= now && at > (last.at ?? 0)) last = { at, ...result };
  }
  if (!w && absent <= now && now < absent + 5 * minute)
    return { known: true, at: absent, text: "Not reported", detail: "No window reported", noWindow: last.noWindow };
  return last;
}

function idleQuotaLabel(a, now) {
  const check = fiveHourCheck(a, now);
  if (!check.known) return "5h unknown";
  return check.measured || a.provider !== "claude" ? "Available" : "No 5h window";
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
    const action = a.auto_refresh_paused ? "sign-in retry" : "retry";
    return "Sign-in expired · HTTP 401" + (retry > now ? " · " + action + " " + date(retry) : "");
  }
  return a.error;
}

function signInLink(name) {
  const link = el("a", "Sign in ↗", "signIn");
  link.href = "/management.html#/oauth";
  link.target = "_top";
  link.setAttribute("aria-label", "Sign in via OAuth for " + name);
  return link;
}

// Only the host's confirmed hold warrants an appeal link. A failed quota
// check can also mean expired credentials, and a refusal is request-specific.
function claudeNotice(a, now) {
  if (a.provider !== "claude") return;
  const refusal = Date.parse(a.last_refusal_at);
  const flagged = refusal <= now && now - refusal < 1440 * minute;
  const previous = flagged ? " · Last flagged request " + shortTime(refusal, now) : "";
  if (a.accountRestricted) return {
    title: "Claude account restricted",
    detail: "Sign in with this account to request a review" + previous,
    action: "Review on Claude.ai", href: "https://claude.ai/restricted",
  };
  const accessActions = { action: "Open Claude", href: "https://claude.ai/", signIn: true };
  if (!a.disabled && a.auto_refresh_paused) {
    const denied = Date.parse(a.auth_paused_at);
    const reason = denied <= now ? "Quota check denied at " + shortTime(denied, now) : "Repeated quota checks denied";
    return {
      title: quotaPauseLabel(),
      detail: reason + previous + ". Sign in again or open this account and refresh its quota.",
      ...accessActions,
    };
  }
  const failed = Date.parse(a.last_check_error);
  if (!a.disabled && a.last_check_error_class === "authentication" && failed <= now &&
      (!a.last_check_success || failed > Date.parse(a.last_check_success))) return {
    title: "Check Claude access",
    detail: "Quota check denied at " + shortTime(failed, now) + previous + ". Check your email and sign in.",
    ...accessActions,
  };
  if (flagged) return {
    title: "Claude declined a request",
    detail: shortTime(refusal, now) + " · Flagged as a request for private reasoning. Review the conversation before resuming.",
    action: "Feedback options", href: "https://support.claude.com/en/articles/8241253-safeguards-warnings-and-appeals",
  };
}

function drawClaudeNotices(accounts, now) {
  const container = byId("claudeNotices");
  const notices = [];
  for (const account of accounts) {
    const notice = claudeNotice(account, now);
    if (notice) notices.push({ ...notice, account: connectionLabel(account), restricted: account.accountRestricted });
  }
  // Keep the focused link and avoid announcing the same warning on every poll.
  const signature = JSON.stringify(notices);
  if (container.dataset.signature === signature) return;
  container.dataset.signature = signature;
  container.replaceChildren(...notices.map(notice => {
    const row = el("div", undefined, notice.restricted ? "reviewNotice restricted" : "reviewNotice");
    const message = el("p");
    message.append(el("strong", notice.title), el("b", notice.account), el("small", notice.detail));
    const link = el("a", notice.action + " ↗", "noticeLink");
    link.href = notice.href;
    link.target = "_blank";
    link.rel = "noopener noreferrer";
    link.setAttribute("aria-label", notice.action + " for " + notice.account);
    row.append(message, link);
    if (notice.signIn) row.append(signInLink(notice.account));
    return row;
  }));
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
  display.balances = undefined;
  const members = accounts.filter(poolMember);
  if (!members.length) return "";
  const matched = new Set();
  const saved = [], balances = [];
  let capacity = 0, remaining = 0, nextReset = Infinity;
  for (const a of members) {
    const w = projectionReading(a, now, plan);
    if (a.requiresSignIn || !validPoolReading(w, now)) {
      const reason = quotaWarning(a, now) || (a.requiresSignIn ? "Sign-in required" : "");
      if (reason) display.issue = label(a) + " · " + reason;
      else display.waiting = label(a) + (w ? " · weekly quota needs a refresh" : " · no weekly quota data yet");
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
      display.waiting = label(a) + (changedReset ? " · weekly reset times differ" : " · weekly usage totals differ");
      return "";
    }
    const weight = members.length === 1 ? 1 : a.plan?.weight;
    if (!weight) {
      display.issue = label(a) + " · unknown plan size";
      return "";
    }
    const available = Math.max(0, limit - used);
    balances.push({ account: a, weight, used, limit, available });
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
    else if (plan && !display.waiting) display.waiting = label(a) + " · quota or settings changed";
  }
  const usable = Math.round(1000 * remaining / capacity) / 10;
  const usableLabel = remaining > 0 && !usable ? "<0.1%" : pct(usable);
  Object.assign(display, { usable, usableLabel, balances, weightSum: capacity / 100 });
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
  const balance = (usable ? "~" : "") + usableLabel + " of weekly quota usable";
  if (!display.capacity) {
    if (!plan) return balance + " · waiting for usage data";
    const reason = age >= 5 * minute || Date.parse(plan.end) <= now ? "forecast expired"
      : Object.keys(plan.windows).length !== members.length ? "accounts changed"
      : display.waiting || "quota has changed since the last forecast";
    return balance + " · " + reason;
  }
  const covered = plan.observed_hours * 3600;
  const history = covered >= 60 ? " · " + timeUntil(Math.floor(covered / 60) * minute, 0) + " observed" : "";
  const gap = plan.gaps[0];
  if (!gap) return balance + (display.weeklyOnly ? " · weekly quota should last 7 days" : " · enough for 7 days") + history;
  const start = Date.parse(gap.start);
  display.tone = start <= now + 60 * minute ? "metric-bad" : "metric-warn";
  return balance + (display.weeklyOnly ? " · weekly quota may run out at current usage on " : " · estimated to run out ") + date(start) + history;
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
    const snapshot = a.poolSnapshot || a, w = snapshot.five_hour;
    const live = a.five_hour;
    // The host retains expired headers across restarts. A missing window
    // in the snapshot conflicts only with a current measurement or hold.
    const hold = Date.parse(live?.reset) > now && (live.rejected || live.used >= 100);
    const reset = Date.parse(w?.reset);
    if (reset > at && reset <= now) return;
    if ((reset > now || hold || freshReading(live, now)) && windowConflict(w, live, 100)) return;
    if (freshReading(w, at) && !freshReading(w, now) && !w.rejected && w.used < 100) return;
    if (!w && fiveHourCheck(snapshot, at).known && !fiveHourCheck(snapshot, now).known) return;
    const b = outlook.blocks?.[a.forecast?.pool_key];
    if (b && (!w || Math.abs(Date.parse(b.end) - Date.parse(w.reset)) > 1000 ||
      b.confirmed !== Boolean(w.rejected || w.used >= 100))) return;
  }
  return outlook;
}

function interruptionText(gap, now, outlook) {
  if (outlook.modelNames) return outlook.modelNames + " blocked · earliest retry " + date(gap.end, true);
  const start = Date.parse(gap.start);
  const estimated = start > Date.parse(outlook.at) || Object.values(outlook.blocks || {}).some(
    b => !b.confirmed && Date.parse(b.start) <= start && Date.parse(b.end) > start);
  const beyond = Date.parse(gap.end) >= Date.parse(outlook.at) + 300 * minute;
  return (estimated ? "5-hour limits may block requests " : "5-hour limits block requests ") +
    (start <= now ? "now" : "from " + date(start)) + (beyond ? " · through at least " : " · earliest return ") + date(gap.end);
}

function poolForecast(pool, accounts, now, display = {}, plan) {
  display.weeklyOnly = !!pool.short_term;
  const weekly = weeklyPool(accounts, now, display, plan);
  display.warning = "";
  display.gap = false;
  const outlook = modelInterruption(accounts, now) || ((!plan || display.capacity) && currentOutlook(pool, accounts, now));
  display.outlook = outlook;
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
    } else if (outlook.restricted) {
      display.warning = "Some models have fewer accounts available";
      display.tone = "metric-warn";
    } else if (blocks.length) {
      const { a, b } = blocks.find(({ b }) => !b.confirmed) || blocks[0];
      display.warning = connectionLabel(a) + (b.confirmed ? " · 5-hour limit until " + date(b.end)
        : " · may hit the 5-hour limit at " + date(b.start));
    }
    const missing = accounts.filter(a => outlook.missing_keys?.includes(a.forecast?.pool_key));
    if (missing.length)
      display.warning += (display.warning ? " · " : "") + missingReadingText(missing, now);
    if (outlook.unknown && !outlook.rate)
      display.warning += (display.warning ? " · " : "") + "No recent 5h usage trend";
    if (outlook.mixed && blocks.some(({ b }) => !b.confirmed)) display.warning += " · estimate across different plan sizes";
    if (outlook.unknown && display.tone !== "metric-bad") display.tone = "metric-warn";
  } else if (pool.short_term && display.capacity) {
    display.warning = "Waiting for a new 5-hour quota check";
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
  return pool.complete ? "Waiting for an update · " + (display.waiting || "weekly quota")
    : `Partial forecast · ${pool.estimated} of ${pool.accounts} accounts`;
}

// Calendar days have variable length. Centre labels over the visible part
// of each day, keeping the partial days clear of the edges.
function forecastDays(start, end) {
  const days = [];
  for (let from = start; from < end;) {
    const until = Math.min(end, new Date(from).setHours(24, 0, 0, 0));
    const centre = 100 * ((from + until) / 2 - start) / (end - start);
    days.push({ from, until, centre });
    from = until;
  }
  return days;
}

function weekScale(tag, days, periods) {
  const dates = el(tag, undefined, "weekScale");
  for (const { from, until, centre } of days) {
    const day = new Date(from);
    const risk = periods.some(g => g.start < until && g.stop > from);
    const tick = el("time", undefined, risk ? "gapDay" : "");
    tick.dateTime = day.toISOString();
    tick.title = date(day);
    if (from === days[0].from) tick.textContent = "Now";
    else {
      const right = until === days.at(-1).until ? "1.2em" : "3.6em";
      tick.style.left = `clamp(3.5em, ${centre}%, calc(100% - ${right}))`;
      tick.append(el("span", weekday.format(day)), el("span", twoDigits(day.getDate())));
    }
    dates.append(tick);
  }
  return dates;
}

function capacityChart(plan, compact = false) {
  const start = Date.parse(plan.start);
  const end = Date.parse(plan.end);
  const position = t => (t - start) / (end - start);
  const x = at => 1008 * position(Date.parse(at));
  const figure = el("figure", undefined, "capacityChart");
  const svg = document.createElementNS("http://www.w3.org/2000/svg", "svg");
  svg.setAttribute("viewBox", "0 0 1008 100");
  svg.setAttribute("preserveAspectRatio", "none");
  svg.setAttribute("role", "img");
  const gaps = plan.gaps.length === 1 ? "1 period without quota" : plan.gaps.length + " periods without quota";
  svg.setAttribute("aria-label", `Usable weekly quota from ${pct(plan.remaining)} now to ${pct(plan.points.at(-1).remaining)} in 7 days, with ${gaps}.`);
  function shape(tag, attrs, cls) {
    const node = document.createElementNS(svg.namespaceURI, tag);
    for (const [k, v] of Object.entries(attrs)) node.setAttribute(k, v);
    node.setAttribute("class", cls);
    svg.append(node);
  }
  const days = forecastDays(start, end);
  for (const { from } of days.slice(1)) {
    const offset = 1008 * position(from);
    shape("line", { x1: offset, x2: offset, y2: 100 }, "day");
  }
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
  for (const gap of compact ? [] : plan.short_term?.gaps || [])
    shape("rect", { x: x(gap.start), width: Math.max(2, x(gap.end) - x(gap.start)), height: 100 }, "shortGap");
  for (const reset of plan.resets)
    shape("line", { x1: x(reset.at), x2: x(reset.at), y2: 100 }, "reset");
  for (const gap of plan.gaps) {
    const left = Math.min(1004, x(gap.start));
    shape("rect", { x: left, width: Math.max(4, x(gap.end) - left), height: 100 }, "gap");
  }
  if (compact) {
    const periods = plan.gaps.map(g => ({ start: Date.parse(g.start), stop: Date.parse(g.end) }));
    figure.append(svg, weekScale("figcaption", days, periods));
    return figure;
  }
  const dates = el("figcaption", undefined, "chartScale");
  dates.append(el("span", date(plan.start)), el("span", date(plan.end)));
  figure.append(el("span", "100%"), svg, el("span", "0%"), dates);
  return figure;
}

function capacityPanel(provider, plan) {
  const section = el("section");
  const mode = plan.mode === "hourly" ? "average usage by hour" : "average usage";
  section.append(el("h3", `${provider} · ${mode}`));
  const rates = el("div", undefined, "capacityRates");
  for (const [title, value, tone] of [
    ["Daily usage", plan.demand_per_day, plan.demand_per_day > plan.sustainable_per_day ? "metric-warn" : "metric-good"],
    ["Daily usage you can sustain", plan.sustainable_per_day],
    ["Weekly quota shortfall", plan.unmet, plan.unmet > 0 ? "metric-bad" : "metric-good"],
    ["Unused at resets", plan.unused, plan.unused > 0 ? "metric-warn" : "metric-good"],
  ]) {
    const box = el("div");
    box.append(el("small", title), el("b", pct(value), tone));
    rates.append(box);
  }
  section.append(rates, capacityChart(plan), el("small", "Percent of total weekly quota left each hour. Dashed lines mark resets. Red marks time without quota."));
  for (const gap of plan.short_term?.gaps || [])
    section.append(el("small", interruptionText(gap, Date.parse(plan.start), plan.short_term), "warn"));
  for (const gap of plan.gaps) {
    const end = Date.parse(gap.end) === Date.parse(plan.end) ? "forecast end" : date(gap.end);
    const row = el("p", "At this usage, no weekly quota from ", "metric-bad");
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
    return "Forecast only. This proxy version cannot use your routing settings.";
  if (!settings.claude_routing && !settings.codex_routing)
    return "Quota routing is off. The proxy picks accounts as usual.";
  const counts = [];
  for (const [name, label] of [["claude", "Claude"], ["codex", "Codex"]]) {
    const restored = settings.binding_restore_supported ? restores?.[name] : 0;
    const stats = preferences?.[name] ?? {evaluated: 0, suggested: 0, lower_priority: 0};
    if (!settings[name + "_routing"] || (!stats.evaluated && !restored)) continue;
    const unit = stats.suggested === 1 ? "recommendation" : "recommendations";
    let line = `${label} · ${number.format(stats.evaluated)} routing checks · ${number.format(stats.suggested)} ${unit}`;
    if (settings.binding_outcomes_supported) {
      line += ` (${number.format(stats.lower_priority)} lower priority)`;
      line += ` · Proxy reports · ${number.format(stats.applied ?? 0)} used the plugin choice, ${number.format(stats.superseded ?? 0)} kept another assignment, ${number.format(stats.unbound ?? 0)} left unassigned`;
    } else {
      line += ` · ${number.format(stats.lower_priority)} for a lower priority`;
    }
    if (restored) line += ` · ${number.format(restored)} session ${restored === 1 ? "assignment" : "assignments"} restored`;
    counts.push(line + " since plugin start.");
  }
  return counts.length ? counts.join("\n")
    : "New sessions prefer accounts likely to have at least an hour of quota left.";
}

function providerMark(name) {
  const icon = document.createElementNS("http://www.w3.org/2000/svg", "svg");
  icon.setAttribute("class", "providerMark " + name);
  icon.setAttribute("viewBox", "0 0 24 24");
  icon.setAttribute("aria-label", name === "claude" ? "Claude" : "Codex");
  icon.setAttribute("role", "img");
  const path = document.createElementNS(icon.namespaceURI, "path");
  path.setAttribute("d", name === "claude"
    ? Array.from({ length: 14 }, (_, i) => {
        const radius = [10, 8, 11, 9][i % 4], angle = Math.PI * i / 7;
        return `M12 12l${radius * Math.cos(angle)} ${radius * Math.sin(angle)}`;
      }).join("")
    : "M12 2 21 7v10l-9 5-9-5V7zM3 7l9 5 9-5M12 12v10");
  icon.append(path);
  return icon;
}

function forecastCard(name, period, action, open) {
  const card = el("section", undefined, "forecastCard");
  const head = el("div", undefined, "forecastHead");
  const title = el("h3");
  const providerName = name === "claude" ? "Claude" : "Codex";
  title.append(providerMark(name), providerName + " · " + period);
  const control = button(action, open, "cardLink");
  control.setAttribute("aria-label", providerName + " " + action);
  head.append(title, control);
  card.append(head);
  return card;
}

function timeOfDay(t) {
  return date(t).slice(11);
}

function shortTime(t, now) {
  const d = new Date(t), tomorrow = new Date(now);
  if (localDay(d) === localDay(tomorrow)) return timeOfDay(t);
  tomorrow.setDate(tomorrow.getDate() + 1);
  return localDay(d) === localDay(tomorrow) ? timeOfDay(t) + " tomorrow" : date(t);
}

// Never turn the worst case (every missing reading counted as zero) into
// a pool countdown. A fresh account estimate remains useful on its own.
function accountRisk(account, outlook, now) {
  const w = account.five_hour;
  if (!freshReading(w, now) || w.rejected || !Number.isFinite(w.used) ||
      w.used >= 100 || availability(account, now).blocked) return;
  const block = outlook?.blocks?.[account.forecast?.pool_key];
  if (block?.confirmed) return;
  const joint = outlook?.rate > 0 && !outlook.unknown && !outlook.restricted;
  const crossing = Date.parse(joint ? block?.start : account.five_hour_estimate?.limit_at);
  const reset = Date.parse(w.reset);
  if (!(crossing > now && crossing < reset)) return;
  return { account, crossing, reset };
}

function accountRiskCard(card, risk, accounts, missing, now) {
  const { account, crossing, reset } = risk;
  card.className += " atRisk";
  const main = el("div", undefined, "forecastMetric accountRisk");
  main.append(el("strong", connectionLabel(account)), el("span", "5h limit ~" + shortTime(crossing, now)));
  const load = a => Object.values(a.active || {}).reduce((n, count) => n + count, 0);
  const active = accounts.reduce((n, a) => n + load(a), 0);
  const details = [load(account) + " of " + active + " active requests",
    pct(complement(account.five_hour.used)) + " left", "Reset " + shortTime(reset, now)];
  const hint = missing ? "Estimate for this account only · " + missing +
    (missing === 1 ? " other account needs" : " other accounts need") + " a 5h update" : missing == null ?
    "This estimate covers one account only" :
    "At current usage · " + timeUntil(crossing, now) + " left on this account";
  card.append(main, el("small", details.join(" · ")), el("small", hint, "riskNote"));
  return card;
}

function missingReadingText(accounts, now) {
  return accounts.map(a => {
    const check = fiveHourCheck(a, now);
    const label = connectionLabel(a);
    if (a.gate === "unknown") return label + " · weekly quota needs checking";
    if (!check.at || check.known) return label + " · no 5h reading";
    return label + " · " + check.detail + " " + readingAge(check.at, now);
  }).join(" / ");
}

// A 5h usage rate cannot be derived from weekly percentages or request counts.
// Keep live activity and confirmed reset times visible without a fictitious ETA.
function currentServiceCard(card, active, missing, holds, now, outlook) {
  const main = el("div", undefined, "forecastMetric");
  const names = active.map(connectionLabel).join(", ");
  main.append(el("strong", active.length ? "Serving now" : "No 5h estimate"), el("span", names));
  const checks = active.map(a => fiveHourCheck(a, now));
  const noWindows = checks.length && checks.every(check => check.noWindow);
  const noReadings = checks.length && checks.every(check => !check.measured);
  const reason = noWindows ? "No 5-hour window reported · " + (checks.length > 1 ? "Oldest check " : "Checked ") +
    readingAge(Math.min(...checks.map(check => check.at)), now) :
    !outlook ? "Waiting for updated quota readings" :
    noReadings ? "No current 5h usage readings for active accounts" :
    !outlook.rate ? "No recent 5h usage trend" : "More 5h readings needed";
  card.append(main, el("small", reason));
  if (holds.length) {
    const { account, block } = holds[0];
    card.append(el("small", connectionLabel(account) + " · 5h limit until " + shortTime(block.end, now), "riskNote"));
  } else if (missing.length) {
    const details = missingReadingText(missing, now);
    const note = el("small", missing.length > 2 ? missing.length + " accounts need a new 5h reading" : details, "riskNote");
    note.title = details;
    card.append(note);
  }
  return card;
}

function partialCoverage(outlook, now, end) {
  if (!outlook?.unknown || !(outlook.rate > 0) || outlook.restricted || outlook.modelNames) return;
  const until = Date.parse(outlook.covered_until);
  if (until > now && until <= end) return until;
}

function shortForecastCard(name, display, accounts, now) {
  const outlook = display.outlook;
  const end = (outlook ? Date.parse(outlook.at) : now) + 300 * minute;
  const options = outlook?.options;
  // The joint simulation also covers weekly holds. Once a short limit
  // interrupts demand the seven-day curve can overstate early depletion.
  const weekly = options || outlook?.modelNames ? [] : (display.capacity?.gaps ?? []).filter(g => Date.parse(g.start) < end);
  const gaps = options ? options.gaps ?? [] : outlook?.gaps ?? [];
  const ordered = [...gaps, ...weekly].filter(g => Date.parse(g.end) > now)
    .sort((a, b) => Date.parse(a.start) - Date.parse(b.start));
  const first = ordered[0];
  const missing = accounts.filter(a => a.forecast?.pool_key &&
    outlook?.missing_keys?.includes(a.forecast.pool_key));
  const uncertain = !outlook || outlook.unknown > 0;
  const measured = outlook?.rate > 0;
  const covered = partialCoverage(outlook, now, end);
  const holds = accounts.map(account => ({ account, block: outlook?.blocks?.[account.forecast?.pool_key] }))
    .filter(({ block }) => block?.confirmed && Date.parse(block.start) <= now && Date.parse(block.end) > now)
    .sort((a, b) => Date.parse(a.block.end) - Date.parse(b.block.end));
  // A simulated empty balance cannot confirm an outage. Only use "blocked"
  // for a current hold or when every weekly allowance is spent or reserved.
  const weeklyEmpty = display.balances?.length && display.balances.every(b => b.available === 0);
  const modelNames = outlook?.modelNames;
  const blocked = first && Date.parse(first.start) <= now &&
    (modelNames || weeklyEmpty || (holds.length && accounts.filter(poolMember).every(a =>
      holds.some(h => h.account === a) || display.balances?.some(b => b.account === a && b.available === 0))));
  const period = modelNames ? "Model limits" : !blocked ? "Next 5 hours" : weeklyEmpty ? "No usable weekly quota" : "5-hour limit reached";
  const card = forecastCard(name, period, name === "claude" ? "Plan options" : "Coverage", () => {
    if (name !== "claude") return byId("coverageDialog").showModal();
    usageReport.show("plans", name);
    chooseTab(byId("tab-statistics"));
  });
  if (!first && !outlook?.restricted) {
    const active = accounts.filter(a => Object.values(a.active || {}).some(n => n > 0) && !availability(a, now).blocked);
    const risk = active.map(a => accountRisk(a, outlook, now)).filter(r => r?.crossing <= now + 60 * minute)
      .sort((a, b) => a.crossing - b.crossing)[0];
    if (risk) return accountRiskCard(card, risk, accounts, missing.length || (measured && !uncertain ? 0 : null), now);
    if (!covered && (uncertain || !measured))
      return currentServiceCard(card, active, missing, holds, now, outlook);
  }
  let headline, aside = "", hint = "";
  if (first) {
    const start = Date.parse(first.start), stop = Date.parse(first.end);
    if (modelNames) {
      headline = "Earliest retry " + shortTime(stop, now);
      aside = "Blocked now · " + timeUntil(stop, now) + " left";
      hint = modelNames;
    } else if (blocked) {
      headline = stop < end ? "Earliest retry " + shortTime(stop, now) : "Blocked now";
      aside = stop < end ? "Blocked now · " + timeUntil(stop, now) + " left"
        : "for at least " + timeUntil(end, now);
    } else {
      headline = start <= now ? "Possibly blocked now" : "May run out in " + timeUntil(start, now);
      aside = stop >= end ? "through at least " + shortTime(end, now) : "for ~" + timeUntil(stop, Math.max(start, now));
    }
    card.className += blocked ? " interrupted" : " atRisk";
    const returns = accounts.find(a => Date.parse(a.five_hour?.reset) === stop || Date.parse(a.sample?.reset) === stop);
    if (modelNames) {
      if (outlook.daily) hint += " · " + connectionLabel(outlook.daily.account) + " daily limit, retry " + shortTime(outlook.daily.retry, now);
    } else if (blocked && holds.length && !weeklyEmpty) {
      hint = "Resets · " + holds.slice(0, 2).map(({ account, block }) =>
        connectionLabel(account) + " " + shortTime(block.end, now)).join(" · ");
    } else if (returns) {
      hint = connectionLabel(returns) + " resets at " + shortTime(stop, now);
    } else if (weekly.includes(first)) hint = "Weekly quota may run out";
    if (start > now && options?.gap_free_factor > 0 && options.gap_free_factor < 1 && options.reduce_until) {
      const reduction = Math.ceil(100 * (1 - options.gap_free_factor) - 1e-8);
      if (reduction < 100)
        hint += (hint ? " · " : "") + "Reduce usage by " + pct(reduction) + " until " + shortTime(options.reduce_until, now);
    }
    const next = ordered.find(g => Date.parse(g.start) >= stop);
    if (next) {
      const interval = Date.parse(next.end) < end
        ? timeOfDay(next.start) + "–" + shortTime(next.end, now)
        : "from " + shortTime(next.start, now);
      hint += (hint ? " · " : "") + "Possible interruption " + interval;
    }
  } else if (outlook?.restricted) {
    headline = "Limited availability";
    hint = display.warning;
  } else if (covered) {
    headline = covered === end ? "Should last 5 hours" : "Covered until ~" + shortTime(covered, now);
    aside = covered === end ? "Known quota alone" : "Later availability unknown";
    hint = missing.length ? missingReadingText(missing, now) : "Based on known quota only";
  } else {
    headline = "Should last 5 hours";
    hint = display.warning || "At current usage across accounts";
  }
  const main = el("div", undefined, "forecastMetric");
  main.append(el("strong", headline), el("span", aside));
  const axis = coverageScale(now, end);
  const bar = axis.lane();
  bar.className += uncertain || !measured ? " unmeasured" : " covered";
  if (covered && !first)
    axis.segment(bar, now, covered, "jointCoverage", "Known quota covers demand through " + date(covered));
  const ticks = el("div", undefined, "shortTicks");
  if (first) {
    const start = axis.x(Date.parse(first.start)), stop = axis.x(Date.parse(first.end));
    const mark = (value, x) => {
      const tick = el("time", timeOfDay(value));
      tick.style.left = `clamp(18px, ${x}%, calc(100% - 18px))`;
      ticks.append(tick);
    };
    if (start > 0) mark(first.start, start);
    if (stop < 100 && (!start || stop - start > 20)) mark(first.end, stop);
  }
  for (const gap of gaps)
    axis.segment(bar, Date.parse(gap.start), Date.parse(gap.end), "shortGap", (blocked && gap === first ? "Blocked" : "May be blocked") + " · " + date(gap.start) + " – " + date(gap.end));
  for (const gap of weekly)
    axis.segment(bar, Date.parse(gap.start), Date.parse(gap.end), "poolGap", "No weekly quota expected · " + date(gap.start) + " – " + date(gap.end));
  const labels = el("div", undefined, "chartScale");
  for (let i = 0; i <= 5; i++)
    labels.append(el("span", i ? timeOfDay(now + (end - now) * i / 5) : "Now"));
  card.append(main, ticks, bar, labels, el("small", hint));
  return card;
}

function gapDuration(start, stop, open) {
  const mins = Math.floor((stop - start) / minute);
  const elapsed = mins >= 60 ? Math.floor(mins / 60) + "h " + twoDigits(mins % 60) + "m"
    : mins > 0 ? mins + "m" : "<1m";
  return open ? (mins > 0 ? "≥" + elapsed : "End unknown") : elapsed;
}

function gapLabel(start, stop, now, open) {
  const day = t => weekday.format(t) + " " + new Date(t).getDate();
  start = Math.max(start, now);
  const sameDay = localDay(new Date(start)) === localDay(new Date(stop));
  const from = start <= now ? "Now" : day(start) + (sameDay || open ? " · " : " ") + timeOfDay(start);
  const range = open ? (start <= now ? "Now through forecast end" : "From " + from)
    : from + (sameDay ? "–" : " – " + day(stop) + " ") + timeOfDay(stop);
  return { range, duration: gapDuration(start, stop, open) };
}

function weeklyForecastCard(name, display, text, now) {
  const { balances, capacity, usableLabel } = display;
  const gap = capacity?.gaps[0];
  const count = balances?.filter(row => row.available > 0).length;
  const period = !gap ? "Weekly quota" : !count ? "No usable weekly quota" : capacity.gaps.length === 1 ? "Possible weekly gap"
    : capacity.gaps.length + " possible weekly gaps";
  const card = forecastCard(name, period, "Breakdown", () => byId("aboutDialog").showModal());
  const main = el("div", undefined, "forecastMetric");
  if (!balances) {
    main.append(el("strong", "Weekly estimate pending"));
    card.append(main, el("small", text));
    return card;
  }
  const detail = count + " of " + balances.length + (balances.length === 1 ? " account" : " accounts") + " with quota left";
  if (gap) {
    const { range, duration } = gapLabel(Date.parse(gap.start), Date.parse(gap.end), now ?? Date.parse(capacity.start),
      Date.parse(gap.end) >= Date.parse(capacity.end));
    card.className += count ? " atRisk" : " interrupted";
    main.append(el("strong", range), el("span", duration, "gapDuration"));
    card.append(main, capacityChart(capacity, true),
      el("small", usableLabel + " left after reserves · " + detail));
    return card;
  }
  const status = !capacity ? "after reserves" : !count ? "No weekly quota available"
    : display.outlook?.modelNames || display.outlook?.restricted ? "Model limits still apply" : "No weekly shortfall expected";
  main.append(el("strong", usableLabel + " left"), el("span", status));
  card.append(main);
  if (capacity) {
    card.append(capacityChart(capacity, true),
      el("small", detail + " after reserves · Weighted by plan"));
  } else {
    card.append(el("small", detail), el("small", display.waiting || text.split(" · ").slice(1).join(" · ") || text));
  }
  return card;
}

function poolBreakdown(name, display) {
  const section = el("section");
  const { balances, usableLabel, weightSum } = display;
  section.append(el("h3", name + " · " + usableLabel + " usable after reserves"));
  const table = el("table");
  const tr = el("tr");
  const columns = ["Plan size", "Left", "Reserve", "Usable", "Share"];
  for (const col of ["Account", ...columns]) tr.append(el("th", col));
  table.append(tr);
  for (const { account, weight, used, limit, available } of balances) {
    const row = el("tr");
    row.append(el("th", label(account)));
    const values = [weight, pct(complement(used)), pct(complement(limit)), pct(available), pct(available * weight / weightSum)];
    for (const [i, value] of values.entries()) {
      const cell = el("td", value, i === values.length - 1 && available > 0 ? "metric-good" : "");
      cell.setAttribute("data-column", columns[i]);
      row.append(cell);
    }
    table.append(row);
  }
  section.append(table, el("small", "Share of all weekly quota = usable percentage × plan size ÷ " + weightSum + " (total plan size). We round only the displayed values."));
  return section;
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
      ? "The proxy reports which account it assigned to a session. Reports may be delayed or missing."
      : "";
    refresh.textContent = settings.auto_refresh === false
      ? "Automatic checks are off. Requests can still update quota, or you can refresh manually."
      : "We check enabled Claude and Codex accounts every 45–75 minutes, or every 20–30 minutes within 10 points of the reserve. With less than 5 points to spare, requests need a check less than 5 minutes old. After a temporary failure we retry after about 30 seconds, then less often. If Claude denies two checks in a row, we pause automatic checks for that account.";
  }
  const pools = byId("forecastPools");
  const savedRows = [];
  const badges = new Map();
  const plans = new Map();
  pools.replaceChildren();
  const cards = byId("forecastCards"), breakdown = byId("balanceBreakdown");
  const focused = document.activeElement;
  const focusIndex = focused ? [...cards.querySelectorAll("button")].indexOf(focused) : -1;
  cards.replaceChildren();
  breakdown.replaceChildren();
  for (const name of ["claude", "codex"]) {
    const pool = forecast?.providers?.[name];
    const accounts = visible.filter((a) => a.provider === name);
    if (!pool?.accounts || !accounts.some(hasModelTraffic)) continue;
    const line = el("p");
    const providerName = name === "claude" ? "Claude" : "Codex";
    const display = {};
    const text = poolForecast(pool, accounts, now, display, capacity?.[name]);
    cards.append(shortForecastCard(name, display, accounts, now), weeklyForecastCard(name, display, text, now));
    if (display.balances) breakdown.append(poolBreakdown(providerName, display));
    for (const a of display.saved) {
      const w = a.forecast.pool_sample;
      const balance = w.used === 100 ? "Exhausted until " + date(w.reset)
        : pct(100 - w.used) + " left before reserves";
      savedRows.push(el("small", `${providerName} · ${label(a)} · Measured ${date(w.at)} · ${balance}`));
    }
    if (display.capacity) {
      plans.set(name, display.capacity);
      line.title = "Forecast calculated " + date(display.capacity.start, true) + ". Accounts may show newer balances.";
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
  if (focusIndex >= 0) cards.querySelectorAll("button")[focusIndex]?.focus({ preventScroll: true });
  byId("capacityPlans").replaceChildren(...Array.from(plans, ([provider, plan]) =>
    capacityPanel(provider === "claude" ? "Claude" : "Codex", plan)));
  const storage = byId("forecastStorage");
  const degraded = forecast?.storage === "unavailable";
  storage.className = degraded || dropped ? "warn" : "";
  storage.textContent = degraded
    ? "History storage unavailable. Forecasts use only data in memory."
    : settings?.history_enabled === false
      ? "New history stays in memory. Saved history stays on disk."
      : forecast?.storage === "memory" ? "History is kept in memory only." : "";
  if (dropped)
    storage.textContent = [storage.textContent, "Usage records skipped during this run: " + number.format(dropped)].filter(Boolean).join(" ");
  storage.hidden = !storage.textContent;
  byId("storageWarning").hidden = !degraded && !dropped;
  byId("storageWarning").textContent = storage.textContent;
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

function quotaWindow(account, kind, now, horizon, projection) {
  const weekly = kind === "weekly";
  const sample = weekly ? weeklyReading(account, now) : account[kind];
  const saved = sample && sample === account.forecast?.pool_sample;
  const source = saved ? "saved" : account[kind + "_source"];
  const check = !weekly && fiveHourCheck(account, now);
  const fresh = weekly ? !saved && account.weekly_fresh && account.gate !== "unknown" : freshReading(sample, now);
  const held = !weekly && Date.parse(sample?.reset) > now && (sample.rejected || sample.used >= 100);
  const estimate = weekly ? projection : fresh && !held && account.five_hour_estimate;
  const reserve = weekly && account.policy.limit != null ? complement(account.policy.limit) : null;
  const checked = weekly ? Date.parse(account.weekly_absent_at) : check.at;
  const cell = el("div", undefined, "quotaWindow " + kind);
  const head = el("div", undefined, "windowHead");
  head.append(el("span", weekly ? "Weekly quota" : "5-hour limit", "cellTitle"));
  cell.append(head);
  if (!sample || (!weekly && !(Date.parse(sample.reset) > now))) {
    head.append(el("small", weekly ? (checked > 0 ? "No window reported" : "No quota data yet") : check.detail));
    if (checked > 0) cell.append(el("small", "Last checked " + date(checked)));
    return cell;
  }
  const reset = Date.parse(sample.reset);
  if (reset <= now) {
    head.append(el("small", "No update since reset"));
    cell.append(el("small", "Last reset " + date(reset)));
    return cell;
  }
  const prefix = fresh || held ? "" : "Last known · ";
  const limitClass = weekly ? "weeklyExhausted" : "fiveHourLimited";
  if (sample.used == null || held && sample.rejected) {
    head.append(el("b", prefix + "Limit reached", limitClass));
  } else {
    const left = complement(sample.used);
    const balance = left > 0 && left < 0.01 ? "<0.01%" : pct(left);
    const exhausted = left === 0 || sample.rejected;
    let tone = remainingTone(left, account.override ? 0 : reserve ?? 0);
    if (!weekly && tone === "metric-bad") tone = "metric-warn";
    if (!fresh && now - Date.parse(sample.at) > 75 * minute) tone = "";
    const age = !weekly && !fresh && !held && Date.parse(sample.at) <= now
      ? " · " + readingAge(Date.parse(sample.at), now) : "";
    head.append(el("b", prefix + balance + " left" + age, "num " + (exhausted ? limitClass : tone)));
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
  const origin = saved ? " · saved balance" : source === "passive" ? " · from requests" : source === "automatic" ? " · automatic" : "";
  head.append(el("small", "Resets " + date(reset) + " · in " + timeUntil(reset, now), "reset"));
  cell.append(el("small", (fresh ? "Updated " : "Measured ") + date(sample.at) + origin));
  if (!weekly && !held && check.at > Date.parse(sample.at))
    cell.append(el("small", check.detail + " · " + readingAge(check.at, now), "warn"));
  if (estimate && (weekly ? estimate.remaining > 0 : !estimate.reached)) {
    const limit = Date.parse(estimate.limit_at);
    const soon = limit < now + horizon * minute;
    if (soon) head.className += " atRisk";
    const when = limit > now ? "in " + timeUntil(limit, now) : "now";
    const threshold = reserve && !account.override ? "reserve" : "limit";
    const text = Number.isFinite(limit) ? `May reach the ${threshold} ${when}`
      : estimate.unused == null ? "Should last until reset" : `About ${pct(estimate.unused)} left at reset`;
    const note = el("small", weekly ? text : text + " · " + paceText(estimate.rate), soon ? "warn" : "");
    note.title = (weekly ? "Weekly forecast across all accounts" : "Usage in percentage points per hour") +
      (limit > now ? " · Estimated cutoff " + date(limit) : "");
    if (weekly && fresh && account.weekly_estimate?.rate)
      note.title += " · Recent usage on this account · " + paceText(account.weekly_estimate.rate);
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
  if (account.auto_refresh_paused && !account.refreshing) hint.push(quotaPauseLabel());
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
      : "The forecast excludes paused accounts."));
    return;
  }
  if (mode !== "all" && (!Number.isInteger(keep) || keep < 1 ||
      keep >= complement(Math.max(a.policy.limit, a.sample.used)))) {
    result.append(el("small", "Enter a valid emergency reserve to see how long quota may last."));
    return;
  }
  result.append(el("small", "Estimating time left…"));
  let preview;
  try {
    const res = await request(api + "/reserve-preview", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ account_id: a.id, mode, keep }),
    });
    preview = await res.json();
  } catch {
    result.replaceChildren(el("small", "Could not estimate time left.", "warn"));
    return;
  }
  if (!preview) {
    result.replaceChildren(el("small", "No forecast for this account yet."));
    return;
  }
  const { next_reset, added_seconds, gap_seconds } = preview;
  const times = el("div", undefined, "releaseTimes");
  function metric(label, value, tone) {
    const item = el("div");
    item.append(el("small", label), el("strong", coverageTime(value), tone));
    times.append(item);
  }
  metric("Extra time", added_seconds, added_seconds ? "ok" : "");
  metric("Time without quota", gap_seconds, gap_seconds ? "warn" : "ok");
  const scope = mode === "all" ? "" : mode === "session"
    ? " Assumes one session sends all requests with the header."
    : " Assumes every request can use the full amount you allow.";
  result.replaceChildren(el("small", "Next weekly reset · " + date(next_reset)), times,
    el("small", "Based on weekly quota only." + scope));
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
      : (mode.value === "session" ? "Only the first session to use the reserve within 15 minutes gets access. Access expires after 1 hour of inactivity. " : "") +
        "Access ends at weekly reset, on restart or if the reserve rule changes.";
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
        throw new Error("The account changed or its quota check expired. Refresh quota and try again.");
      if (!clients.length || client.selectedIndex === clients.length) {
        await save(a, { limit: a.policy.limit, override_until: a.sample.reset });
      } else {
        const floor = keep.valueAsNumber;
        if (!Number.isInteger(floor) || floor < 1 || floor >= complement(a.policy.limit) || floor >= complement(current.sample.used))
          throw new Error("Enter a whole percentage of at least 1%. It must be below both the reserve and the remaining quota.");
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
      : "No accounts can refresh yet.",
  );
  await load();
}

for (const name of ["settings", "traffic", "account", "coverage", "about"]) {
  const dialog = byId(name + "Dialog");
  dialog.onclick = (event) => {
    if (event.target.closest(".dismiss")) dialog.close();
    if (event.target !== dialog) return;
    const box = dialog.getBoundingClientRect();
    if (event.clientX < box.left || event.clientX > box.right || event.clientY < box.top || event.clientY > box.bottom)
      dialog.close();
  };
  if (name !== "account") byId(name + "Button").onclick = () => {
    if (name === "settings") byId("settingsNotice").textContent = "";
    dialog.showModal();
  };
}

byId("providers").onclick = (e) => chooseTab(e.target.closest('[role="tab"]'));
byId("providers").onkeydown = (e) => {
  const tabs = [...byId("providers").children].filter(tab => !tab.hidden),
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
  const limits = modelLimits(a, now);
  const meta = el("div", undefined, "cardMeta");
  meta.append(el("span", [a.provider, a.plan?.name, "Priority " + a.priority].filter(Boolean).join(" · "), "provider"));
  if (!limits.length && (preferred || upNext)) {
    const badges = el("span", undefined, "routeBadges");
    if (preferred) badges.append(preferred);
    if (upNext) badges.append(routeBadge("Up next", "upNext", state));
    meta.append(badges);
  }
  identity.append(meta, el("b", label(a)));
  appendRefreshControls(identity, a, now);
  if (upNext && !limits.length) return identity;

  const routing = el("div", undefined, "routing");
  routing.append(limits.length && !count ? el("b", "Model limits", "warn") : el("b", state, light));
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
  if (limits.length) routing.append(el("small", modelLimitText(limits), "warn"));
  if (a.requiresSignIn && !a.disabled && !a.accountRestricted) routing.append(signInLink(label(a)));
  identity.append(routing);
  return identity;
}

function modelLimitText(limits) {
  return limits.map(l => modelLabel(l.model) + (l.daily ? " · Daily limit" : "") +
    " · retry " + date(l.retry, true)).join(" / ");
}

function statusLabel(route, now) {
  const { count, blocked, light, upNext, account: a } = route;
  if (a.accountRestricted) return "Restricted";
  if (count && !blocked) return count + " active";
  if (a.disabled) return "Disabled";
  if (a.requiresSignIn) return "Sign in";
  if (route.quotaClass === "weeklyExhausted") return "Weekly limit";
  if (route.quotaClass === "fiveHourLimited") return "5h limit";
  if (blocked?.startsWith("Weekly reserve")) return "At reserve";
  if (blocked) return a.gate === "unknown" ? "Check quota" : "Unavailable";
  if (upNext) return "Next for " + (a.provider === "codex" ? "Codex" : "Claude");
  if (a.override || clientAccess(a, now)) return "Reserve access";
  return light === "next" ? "Preferred" : idleQuotaLabel(a, now);
}

function compactBalance(a, kind, now) {
  const weekly = kind === "weekly";
  const sample = weekly ? weeklyReading(a, now) : a.five_hour;
  const cell = el("span", undefined, "compactBalance");
  const period = weekly ? "Weekly" : "5-hour";
  const valid = Date.parse(sample?.reset) > now;
  const left = !valid ? NaN : sample.rejected ? 0 : Number.isFinite(sample.used) ? complement(sample.used) : NaN;
  if (!Number.isFinite(left)) {
    if (weekly) {
      const absent = a.weekly_absent_at;
      cell.title = period + (absent ? " · no window reported at " + date(absent) : " · current quota unknown");
      cell.append(el("span", absent ? "—" : "?"));
    } else {
      const check = fiveHourCheck(a, now);
      cell.title = period + " · " + check.detail + (check.at ? " · " + date(check.at) : "");
      cell.textContent = check.text + (check.at && !check.known ? " " + readingAge(check.at, now) : "");
    }
  } else {
    const reserve = weekly ? complement(weeklyLimit(a)) : 0;
    const stale = left > 0 && !freshReading(sample, now);
    const meter = el("span", undefined, "meter" + (stale || left <= reserve ? " historical" :
      left - reserve <= 25 ? " low" : ""));
    const fill = el("i");
    fill.style.width = left + "%";
    meter.append(fill);
    if (reserve) {
      const mark = el("em");
      mark.style.left = `clamp(0px, ${reserve}%, 100% - 2px)`;
      meter.append(mark);
    }
    const balance = left > 0 && left < 0.1 ? "<0.1%" : pct(Math.round(left * 10) / 10);
    cell.title = period + " · " + (stale ? "Last known · " : "") + balance + " left" +
      (reserve ? " · " + pct(reserve) + " reserved" : "") + " · Measured " + date(sample.at);
    const age = stale && Date.parse(sample.at) <= now ? readingAge(Date.parse(sample.at), now) : "";
    if (age) cell.title += " (" + age + ")";
    if (!weekly && stale)
      cell.append(el("span", balance + " · " + (age || "Last known"), "historicalValue"));
    else cell.append(meter, el("span", balance, stale ? "historicalValue" : ""));
  }
  cell.setAttribute("aria-label", cell.title);
  return cell;
}

function nextReset(a, now) {
  const short = Date.parse(a.five_hour?.reset);
  const weekly = Date.parse(weeklyReading(a, now)?.reset);
  const blocked = Date.parse(a.weekly_blocked_until);
  const reset = weekly > now ? weekly : blocked;
  if (short > now && (!(reset > now) || short < reset))
    return "5h · " + (localDay(new Date(short)) === localDay(new Date(now))
      ? "Today " + timeOfDay(short) : date(short));
  return reset > now ? date(reset) : "—";
}

function connectionCells(route, now) {
  const { account: a, light, state, blocked, count, rank, risk, model } = route;
  const identity = el("span", undefined, "connectionName");
  identity.append(rank ? el("span", rank, rank === 1 ? "sessionRank first" : "sessionRank") : providerMark(a.provider), el("b", connectionLabel(a)));
  identity.title = label(a);
  const activity = count ? count + " active · " : "";
  const status = el("span", (blocked ? activity : "") + statusLabel(route, now),
    "connectionState " + (count && blocked ? route.quotaClass || "blocked" : light));
  if (a.accountRestricted) status.className = "connectionState restricted";
  if (blocked?.startsWith("Weekly reserve")) status.className += " reserveHeld";
  status.title = state + (count && blocked ? " · " + blocked + " for new requests" : "");
  const limits = modelLimits(a, now).filter(l => !model || l.model === model);
  if (limits.length) {
    const reason = limits.every(l => l.daily) ? "Daily limit" : "Model limit";
    status.textContent = activity + reason;
    status.className = "connectionState blocked warn";
    status.title = activity + modelLimitText(limits);
  }
  if (a.error) {
    status.title += " · " + quotaWarning(a, now);
    status.append(el("span", "!", "readError"));
  }
  if (model && !count && !blocked && !limits.length && !a.models?.includes(model)) {
    status.textContent = a.models?.length ? "No " + modelLabel(model) : "Models unknown";
    status.className = "connectionState disabled";
    status.title = status.textContent;
  }
  const short = compactBalance(a, "five_hour", now);
  if (blocked && !(Date.parse(a.five_hour?.reset) > now)) short.textContent = "—";
  if (risk) short.append(el("small", "~" + timeUntil(risk.crossing, now) + " at this rate", "warn"));
  const week = compactBalance(a, "weekly", now);
  const reserve = complement(weeklyLimit(a));
  if (reserve > 0) week.append(el("small", "Reserve " + pct(reserve)));
  if (a.accountRestricted) return [identity, status, short, week, el("span", "—", "nextReset")];
  const retry = limits.length ? Math.max(route.availableAt || 0, limits[0].retry) : route.retry;
  const reset = route.reset?.at;
  const showsRetry = retry > now && Number.isFinite(retry) && (limits.length || retry !== reset);
  const time = el("span", showsRetry ? "Retry " + shortTime(retry, now) : nextReset(a, now), "nextReset");
  if (!showsRetry && reset > now && Number.isFinite(reset)) {
    const when = new Date(reset);
    const day = localDay(when) === localDay(new Date(now)) ? "Today" : timelineDayName.format(when) + " " + when.getDate();
    time.textContent = day + " " + timeOfDay(reset);
    time.append(el("small", route.reset.short ? "5-hour" : "Weekly"));
    time.title = date(reset, true);
  }
  return [identity, status, short, week, time];
}

// An empty model means all supported models share one order and retry schedule.
function sessionOrder(members, model, now) {
  const eligible = [], retries = [];
  let unknown = false;
  for (const route of members) {
    const a = route.account;
    if (!a.models?.length) {
      if (!route.blocked) unknown = true;
      continue;
    }
    if (model && !a.models.includes(model)) continue;
    const cooldown = model ? activeCooldowns(a, now).filter(c => c.scope === "model" && c.model_key === model) : [];
    const retry = Math.max(route.availableAt || 0, ...cooldown.map(c => Date.parse(c.retry_at)));
    if (Number.isFinite(retry) && retry > now) retries.push({ account: a, retry });
    else if (route.blocked || staleEstimate(a) || !(a.forecast?.rank > 0)) unknown = true;
    else eligible.push(a);
  }
  eligible.sort((a, b) => a.forecast.rank - b.forecast.rank);
  retries.sort((a, b) => a.retry - b.retry);
  return { eligible: unknown ? [] : eligible, retries, unknown };
}

// CLIProxyAPI adds jitter to each Claude retry, even for one shared quota reset.
function sharedQuotaRetry(account, cooldown, now) {
  if (account.provider !== "claude" || cooldown.reason !== "quota" || cooldown.daily) return false;
  const retry = Date.parse(cooldown.retry_at);
  const nearReset = reset => reset > now && retry >= reset && retry - reset <= minute;
  return nearReset(Date.parse(account.weekly_blocked_until)) ||
    [account.weekly ?? account.sample, account.five_hour].some(w =>
      (w?.rejected || w?.used >= 100) && nearReset(Date.parse(w.reset)));
}

function needsModelPicker(routes, models, now) {
  return models.length > 1 && routes.some(({ account, availableAt }) => {
    const supported = new Set(account.models);
    if (!supported.size) return false;
    if (supported.size !== models.length) return true;
    // availability() already includes account limits and the first retry if all models are held.
    return activeCooldowns(account, now).some(c =>
      c.scope === "model" && supported.has(c.model_key) && Date.parse(c.retry_at) > availableAt &&
      !sharedQuotaRetry(account, c, now));
  });
}

function chooseModel(select, routes, models) {
  const names = models.join("\n");
  if (select.dataset.models !== names) {
    const previous = select.value || select.dataset.savedModel;
    delete select.dataset.savedModel;
    const options = [], dated = [];
    for (const m of models) {
      const { label, date } = modelDisplay(m);
      const option = el("option", label);
      option.value = m;
      if (date) dated.push({ date, option });
      else options.push(option);
    }
    select.replaceChildren(...options);
    if (dated.length) {
      const group = el("optgroup");
      group.label = "Dated releases";
      dated.sort((a, b) => b.date.localeCompare(a.date));
      group.append(...dated.map(item => item.option));
      select.append(group);
    }
    select.dataset.models = names;
    if (models.includes(previous)) select.value = previous;
    else {
      const active = activeModels(routes.map(r => r.account));
      const recent = routes.map(r => r.account.last).filter(hit => models.includes(hit?.model))
        .sort((a, b) => Date.parse(b.at) - Date.parse(a.at));
      select.value = [...active].filter(([m]) => models.includes(m)).sort((a, b) => b[1] - a[1])[0]?.[0]
        || recent[0]?.model || options[0]?.value || dated[0]?.option.value || "";
    }
  }
  return select.value;
}

function drawSessionOrder(routes, name, now) {
  const panel = byId(name + "Order");
  const select = byId(name + "Model");
  const members = routes.filter(({ account }) => poolMember(account) && !account.requiresSignIn);
  const models = [...new Set(members.flatMap(r => r.account.models || []))].sort();
  panel.hidden = !models.length || !snapshot.settings?.routing_supported || !snapshot.settings[name + "_routing"];
  if (panel.hidden) return;
  select.hidden = !needsModelPicker(members, models, now);
  const model = select.hidden ? "" : chooseModel(select, members, models);
  const providerName = name === "claude" ? "Claude" : "Codex";
  byId(name + "OrderLabel").textContent = model ? providerName + " routing preview"
    : (provider === "all" ? providerName + " · " : "") + "New session order";
  const { eligible, retries, unknown } = sessionOrder(members, model, now);
  const choices = byId(name + "Choices");
  const focused = document.activeElement?.dataset?.choice;
  choices.replaceChildren();
  const sessions = model ? modelLabel(model) + " sessions" : "sessions";
  for (const route of routes) {
    route.model = model;
    route.rank = eligible.indexOf(route.account) + 1;
    route.retry = retries.find(r => r.account === route.account)?.retry;
    if (!route.count && !route.blocked) {
      route.state = route.rank ? "Choice for new " + sessions + " · #" + route.rank : idleQuotaLabel(route.account, now);
      route.light = route.rank === 1 ? "next" : "fallback";
    }
  }
  if (!eligible.length) {
    if (unknown || !retries.length) choices.append("Order unavailable");
    else {
      choices.append("Earliest retries");
      for (const { account, retry } of retries.slice(0, 4)) {
        const item = el("span");
        item.append(el("b", shortTime(retry, now)), " " + connectionLabel(account));
        choices.append(item);
      }
    }
    return;
  }
  for (const [i, a] of eligible.entries()) {
    const choice = button("", () => {
      const row = [...byId("accounts").querySelectorAll("button")].find(r => r.dataset.id === a.id);
      row?.focus();
    }, "sessionChoice");
    choice.dataset.choice = a.id;
    choice.title = label(a) + " · preference for new sessions only";
    choice.append(el("span", i + 1, i === 0 ? "sessionRank first" : "sessionRank"), connectionLabel(a));
    const check = fiveHourCheck(a, now);
    if (!check.known) {
      const marker = el("small", check.stale ? "5h stale" : "5h ?");
      marker.title = check.at ? check.detail + " · " + date(check.at) : "No current 5-hour reading";
      choice.append(marker);
    }
    choices.append(choice);
    if (focused === a.id) choice.focus({ preventScroll: true });
  }
}

function orderedConnections(routes, sort) {
  if (sort === "active") return [...routes].sort((a, b) => b.count - a.count);
  if (sort === "reset") return [...routes].sort((a, b) => (a.reset.at ?? Infinity) - (b.reset.at ?? Infinity));
  return [...routes].sort((a, b) => a.account.provider.localeCompare(b.account.provider) ||
    (a.rank || Infinity) - (b.rank || Infinity) ||
    (a.retry ?? a.availableAt) - (b.retry ?? b.availableAt));
}

let timelineHours = 168;
function drawConnections(routes, badges, plans, now) {
  byId("noConnections").hidden = !!routes.length;
  byId("quotaTimeline").hidden = !routes.length;
  const options = [["timelineShort", 5], ["timelineDay", 24], ["timelineWeek", 168]];
  for (const [id, hours] of options) {
    byId(id).setAttribute("aria-pressed", timelineHours === hours);
    byId(id).onclick = () => { timelineHours = hours; draw(); };
  }
  byId("weeklyKey").hidden = timelineHours === 5;
  byId("connectionOrder").onchange = draw;
  const end = now + timelineHours * 60 * minute;
  const axes = new Map();
  for (const name of ["claude", "codex"]) {
    const group = routes.filter(r => r.account.provider === name);
    byId(name + "Model").onchange = draw;
    drawSessionOrder(group, name, now);
    const plan = plans.get(name);
    axes.set(name, coverageScale(now, end, plan?.short_term));
    for (const route of group) {
      route.reset = timelineReset(route.account, plan, now, route.model);
      route.risk = accountRisk(route.account, plan?.short_term, now);
    }
  }
  routes = orderedConnections(routes, byId("connectionOrder").value);
  const container = byId("accounts");
  const inspector = byId("accountDialog");
  const previous = new Map([...container.querySelectorAll("button[data-id]")].map(row => [row.dataset.id, row]));
  const content = document.createDocumentFragment();
  const head = el("div", undefined, "connectionRow connectionLabels");
  for (const name of ["Account", "Status", "5h left", "Week left", "Next reset"])
    head.append(el("span", name));
  const warnings = [];
  content.append(head);
  const focused = document.activeElement;
  for (const [name, plan] of plans) {
    if (!routes.some(r => r.account.provider === name)) continue;
    const axis = axes.get(name);
    const periods = projectedGaps(plan, axis);
    if (!periods.length) continue;
    warnings.push(...periods);
    const existing = container.querySelectorAll(".gapSummary." + name)[0];
    content.append(gapSummary(name, plan, axis, periods, existing));
  }
  head.append(timelineHours === 168 ? weekScale("div", forecastDays(now, end), warnings) : axes.get("claude").dates);
  for (const route of routes) {
    const id = route.account.id;
    const row = previous.get(id) || el("button");
    row.className = "connectionRow" + (route.risk && route.count ? " isAtRisk" : route.count ? " isServing" : "");
    row.dataset.id = id;
    row.setAttribute("aria-haspopup", "dialog");
    const name = route.account.provider;
    const lane = accountCoverage(route.account, plans.get(name), axes.get(name), route);
    row.replaceChildren(...connectionCells(route, now), lane);
    row.onclick = () => {
      inspector.dataset.id = id;
      byId("accountNotice").textContent = "";
      drawConnection(route, badges.get(id), plans.get(route.account.provider), now);
      inspector.showModal();
    };
    content.append(row);
  }
  container.replaceChildren(content);
  if (container.contains(focused)) focused.focus({ preventScroll: true });
  if (inspector.open) {
    const selected = routes.find(r => r.account.id === inspector.dataset.id);
    if (!selected) inspector.close();
    else drawConnection(selected, badges.get(selected.account.id), plans.get(selected.account.provider), now);
  }
}

function drawConnection(route, preferred, plan, now) {
  const a = route.account;
  const content = byId("accountContent");
  const selector = document.activeElement?.tagName === "A" ? "a" : "button, .routeBadge";
  const focused = [...content.querySelectorAll(selector)].indexOf(document.activeElement);
  const row = el("article", undefined, "row" + (route.count ? " activeConnection" : ""));
  const windows = el("div", undefined, "quotaPair");
  const horizon = snapshot.forecast?.horizon_minutes;
  windows.append(quotaWindow(a, "five_hour", now, horizon),
    quotaWindow(a, "weekly", now, horizon, plan?.windows[a.forecast?.pool_key]));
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
      if (access.admissions != null) summary.title = number.format(access.admissions) + " requests used reserve access";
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
  row.append(cardHeader(route, preferred, now), windows, controls);
  if (a.usage) row.append(usageDetails(a.usage, a));
  content.replaceChildren(row);
  if (focused >= 0)
    content.querySelectorAll(selector)[focused]?.focus({ preventScroll: true });
}

function workerWait(data, selected, now) {
  const w = data.worker_pacing;
  if (!["all", "claude"].includes(selected) || !w || w.mode !== "active" || !(w.waiting > 0) ||
      !(w.observed_at * 1000 <= now && now < w.expires_at * 1000)) return "";
  const check = w.next_check * 1000;
  const when = check <= now ? "Check due" : "Next check " + (check - now > 86400000 ? date(check) : shortTime(check, now));
  return w.waiting + (w.waiting === 1 ? " worker start waiting" : " worker starts waiting") + " · " + when;
}

function drawBulkRefresh(refresh, visible, now) {
  refresh.title = provider === "all"
    ? "Refresh all quotas"
    : `Refresh ${provider === "claude" ? "Claude" : "Codex"} quotas`;
  if (visible.some(a => a.auto_refresh_paused && !a.disabled)) refresh.title += " (skips paused accounts)";
  refresh.setAttribute("aria-label", refresh.title);
  refresh.disabled = !visible.some(a => !a.auto_refresh_paused && canRefreshQuota(a, now));
}

function draw() {
  drawTabs();
  const refresh = byId("refresh");
  byId("settingsButton").hidden = reportTab() || !snapshot.settings;
  byId("updated").hidden = reportTab();
  if (reportTab()) {
    refresh.title = "Refresh " + provider;
    refresh.setAttribute("aria-label", refresh.title);
    refresh.disabled = false;
    return;
  }
  const now = Date.now();
  const visible =
    provider === "all" ? rows : rows.filter((a) => a.provider === provider);
  drawClaudeNotices(visible, now);
  drawBulkRefresh(refresh, visible, now);
  byId("updated").textContent = date(now);
  byId("updated").dateTime = new Date(now).toISOString();
  const routes = displayRoutes(rows, now, snapshot.settings, provider);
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
        " provider attempts/min · " +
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
  byId("inFlight").textContent = active + " active";
  const waiting = byId("workerWait");
  waiting.textContent = workerWait(snapshot, provider, now);
  waiting.hidden = !waiting.textContent;
  byId("trafficButton").classList.toggle("busy", active > 0);
  byId("attempts").textContent = seconds > 0 ? Math.round(attempts * 60 / seconds) + " attempts/min" : "";
  byId("attempts").title = byId("throughput").textContent;
  byId("subtitle").textContent = visible.length;
  byId("coverageButton").hidden = !routes.length;
  drawConnections(routes, badges, plans, now);
  drawTimeline(routes.map((r) => r.account), now, plans);
}

const timelineDayName = new Intl.DateTimeFormat("en-US", { weekday: "short" });

// Place local clock ticks on an elapsed-time axis, even across a DST change.
function coverageScale(now, end, outlook) {
  const x = t => Math.max(0, Math.min(100, 100 * (t - now) / (end - now)));
  const hourly = end - now <= 24 * 60 * minute;
  const horizon = Date.parse(outlook?.at) + 300 * minute;
  const measured = outlook?.rate > 0 && !outlook.unknown && horizon > now;
  const dates = el("div", undefined, "dates");
  dates.append(el("time", "Now"));
  const grid = [];
  const d = new Date(now);
  const step = end - now <= 300 * minute ? 1 : hourly ? 3 : 24;
  d.setHours(Math.floor(d.getHours() / step) * step + step, 0, 0, 0);
  const day = d => timelineDayName.format(d) + " " + d.getDate();
  for (; +d < end; d.setHours(d.getHours() + step)) {
    grid.push(x(+d));
    const pos = hourly ? x(+d) : x(+d + 12 * 60 * minute);
    if (pos < 7 || pos > 90 || (!hourly && localDay(d) === localDay(new Date(end)))) continue;
    const midnight = hourly && !d.getHours();
    const tick = el("time", midnight ? timelineDayName.format(d) + " 00:00" : hourly ? timeOfDay(d) : day(d));
    if (pos < 14 || pos > 84) tick.className = "edgeTick";
    else if (step > 1 && (hourly ? d.getHours() % 6 : d.getDate() % 2)) tick.className = "denseTick";
    tick.style.left = midnight ? `clamp(59px, ${pos}%, calc(100% - 68px))` : pos + "%";
    tick.title = date(d);
    dates.append(tick);
  }
  const last = el("time", hourly ? timeOfDay(end) : day(new Date(end)), "axisEnd");
  last.title = "Forecast ends " + date(end);
  dates.append(last);
  function lane() {
    const bar = el("div", undefined, "lane");
    if (horizon > now && horizon < end && end - now > 300 * minute) {
      const marker = el("span", undefined, "horizonTick");
      marker.title = "5h forecast ends " + date(horizon);
      marker.style.left = x(horizon) + "%";
      bar.append(marker);
    }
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
  return { now, end, horizon, measured, x, dates, lane, segment };
}

// A joint simulation supersedes the weekly projection during the first five
// hours. Missing readings and individual model holds do not imply a pool gap.
function projectedGaps(plan, { now, end, horizon }) {
  const outlook = plan.short_term;
  const joint = outlook?.options;
  const short = outlook?.modelNames ? [] : (joint || outlook)?.gaps ?? [];
  const until = Date.parse(plan.end);
  const periods = [];
  function add(gap, from, to, weekly) {
    const start = Math.max(from, Date.parse(gap.start));
    const stop = Math.min(to, Date.parse(gap.end));
    if (start < stop) periods.push({ start, stop, weekly, open: stop === to });
  }
  for (const gap of short) add(gap, now, horizon, false);
  for (const gap of plan.gaps) add(gap, joint ? horizon : now, until, true);
  // A single interruption may straddle the two forecasts or the selected
  // range. Clip the bar only, keeping the full duration and recovery time.
  const merged = [];
  for (const period of periods.sort((a, b) => a.start - b.start)) {
    const prev = merged.at(-1);
    if (!prev || prev.stop < period.start) {
      merged.push(period);
      continue;
    }
    prev.weekly &&= period.weekly;
    if (period.stop > prev.stop) {
      prev.stop = period.stop;
      prev.open = period.open;
    }
  }
  return merged.filter(p => p.start < end);
}

function gapSummary(name, plan, axis, periods, previous) {
  const row = previous || button(undefined, () => byId("coverageDialog").showModal(), "connectionRow gapSummary " + name);
  row.setAttribute("aria-haspopup", "dialog");
  const label = el("div", undefined, "gapTimes");
  const providerName = name === "claude" ? "Claude" : "Codex";
  const title = periods.every(p => p.weekly) ? "Possible weekly gap" : "Possible gap";
  label.append(el("b", providerName + " · " + title + (periods.length > 1 ? "s" : "")));
  const bar = axis.lane();
  const boundary = axis.horizon || axis.now + 300 * minute;
  const covered = axis.measured ? boundary : partialCoverage(plan.short_term, axis.now, boundary);
  let from = axis.now;
  function paintUntil(stop) {
    if (covered) axis.segment(bar, from, Math.min(covered, stop), "jointCoverage", "Both limits covered");
    axis.segment(bar, Math.max(from, covered || axis.now), Math.min(boundary, stop), "unestimated", "Incomplete 5h data");
    axis.segment(bar, Math.max(from, boundary), stop, "projected", "Weekly quota only");
  }
  for (const [i, period] of periods.entries()) {
    const { range, duration } = gapLabel(period.start, period.stop, axis.now, period.open);
    paintUntil(period.start);
    from = period.stop;
    axis.segment(bar, period.start, period.stop, "poolGap", title + " · " + range + " · " + duration);
    if (i < 2) {
      const interval = el("span", range);
      interval.append(el("span", duration, "gapDuration"));
      label.append(interval);
    }
  }
  paintUntil(Date.parse(plan.end));
  if (periods.length > 2) label.append(el("span", "+" + (periods.length - 2) + " more"));
  row.replaceChildren(label, bar);
  return row;
}

function coverageGaps(group, plan, axis) {
  const { now, end, horizon, measured, lane, segment } = axis;
  const line = el("div", undefined, "timelineRow poolRow");
  const bar = lane();
  const accounts = Object.values(plan.windows);
  const count = accounts.filter(w => w.remaining > 0).length;
  const outlook = plan.short_term;
  line.append(el("b", count + " of " + accounts.length + " with weekly quota"), bar);
  group.append(line);
  const list = el("ol", undefined, "gapList");
  const weeklyFrom = measured ? horizon : now;
  const covered = partialCoverage(outlook, now, horizon);
  function weeklyCoverage(start, stop, description) {
    if (covered > start) {
      segment(bar, start, Math.min(covered, stop), "jointCoverage", "Known quota covers demand through " + date(covered));
      start = Math.min(covered, stop);
    }
    if (outlook && !measured)
      segment(bar, start, Math.min(horizon, stop), "unestimated", outlook.modelNames || outlook.restricted
        ? "Availability depends on the model" : outlook.unknown ? "Incomplete 5h data" : "No recent pace");
    segment(bar, Math.max(horizon || now, start), stop, "projected", description);
  }
  let from = weeklyFrom;
  for (const gap of plan.gaps) {
    const start = Math.max(now, Date.parse(gap.start)), stop = Math.min(end, Date.parse(gap.end));
    if (stop <= start) continue;
    weeklyCoverage(from, start, "Usable weekly quota until " + date(start));
    const duration = gapDuration(start, stop, stop >= end);
    const range = (start === now ? "Now" : date(start)) + " → " +
      (stop >= end ? "forecast end" : date(stop));
    segment(bar, Math.max(weeklyFrom, start), stop, "poolGap", "No weekly quota at this usage · " + range, duration);
    const item = el("li");
    item.append(el("b", duration), el("span", range));
    list.append(item);
    from = Math.max(weeklyFrom, stop);
  }
  weeklyCoverage(from, end, "Usable weekly quota through " + date(end));
  // Only the first five hours have a joint simulation. Its gap times already
  // account for weekly allowance saved while accounts are blocked.
  if (measured) {
    const limits = outlook.gaps ?? [];
    const gaps = outlook.options ? outlook.options.gaps ?? [] :
      [...limits, ...plan.gaps].sort((a, b) => Date.parse(a.start) - Date.parse(b.start));
    let active = now;
    for (const gap of gaps) {
      const start = Math.max(now, Date.parse(gap.start)), stop = Math.min(horizon, Date.parse(gap.end));
      if (stop <= start) continue;
      segment(bar, active, start, "jointCoverage", "Both limits covered until " + date(start));
      if (!limits.some(g => g.start === gap.start && g.end === gap.end))
        segment(bar, start, stop, "poolGap", "No quota expected · " + date(start) + " → " + date(stop));
      active = Math.max(active, stop);
    }
    segment(bar, active, horizon, "jointCoverage", "Both limits covered through " + date(horizon));
  } else if (outlook) {
    for (const gap of outlook.possible_gaps ?? [])
      segment(bar, Date.parse(gap.start), Math.min(horizon, Date.parse(gap.end)), "shortGap possible",
        "Possible interruption · " + date(gap.start) + " → " + date(gap.end));
  }
  for (const gap of outlook?.gaps || [])
    segment(bar, Date.parse(gap.start), Math.min(horizon, Date.parse(gap.end)), "shortGap", interruptionText(gap, now, outlook));
  return list;
}

// When two limits overlap the later reset is the earliest possible return.
// The server may not yet have a forecast, but a rejection still has an end.
function timelineReset(a, plan, now, model) {
  if (!poolMember(a)) return {};
  const limit = modelLimits(a, now).find(l => !model || l.model === model);
  if (limit) return { at: Math.max(availability(a, now).availableAt, limit.retry), hold: true };
  const week = projectionReading(a, now, plan);
  const key = a.forecast?.pool_key;
  const win = plan?.windows[key];
  const blocked = Date.parse(a.weekly_blocked_until);
  const weekly = blocked > now ? blocked : Date.parse(win?.reset ?? week?.reset);
  const w = a.five_hour;
  const short = Date.parse(w?.reset);
  const hold = short > now && Date.parse(w.at) <= now && (w.rejected || w.used >= 100);
  const weeklyHold = blocked > now || win?.remaining === 0 || a.gate === "limit" ||
    (weekly > now && (week?.rejected || week?.used >= weeklyLimit(a)));
  const missing = plan?.short_term?.missing_keys?.includes(key);
  const firstShort = short > now && (hold ? !weeklyHold || short > weekly :
    !weeklyHold && !missing && freshReading(w, now) && (!(weekly > now) || short < weekly));
  const at = firstShort ? short : weekly;
  return { at: at > now ? at : undefined, short: firstShort, hold };
}

function accountCoverage(a, plan, axis, route) {
  const { now, end, x, lane, segment } = axis;
  const bar = lane();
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
  const horizon = axis.horizon || now + 300 * minute;
  if (!win) {
    if (status !== "Paused") {
      const blocked = empty || status === "Reserve";
      if (blocked && reset > now)
        segment(bar, now, reset, "depleted", "No usable weekly quota until " + date(reset));
      segment(bar, blocked && reset > now ? reset : now, end, "unestimated", "No forecast yet");
    }
  } else {
    const outlook = plan.short_term;
    const joint = axis.measured && outlook?.available;
    const weeklyFrom = joint || route ? horizon : now;
    const cut = win.limit_at ? Date.parse(win.limit_at) : reset;
    let detail = "Estimated weekly quota until " + date(Math.min(cut, end));
    if (a.weekly_estimate?.rate) detail += " · Recent usage on this account · " + paceText(a.weekly_estimate.rate);
    if (win.remaining > 0) {
      if (route && !joint) segment(bar, now, Math.min(horizon, cut), "unestimated", "No current 5-hour projection");
      segment(bar, weeklyFrom, cut, "projected", detail);
    }
    segment(bar, cut, reset, "depleted", "No usable weekly quota from " + date(cut) + " until " + date(reset));
    if (reset < end && win.next_limit > 0) {
      const next = win.next_limit_at ? Date.parse(win.next_limit_at) : end;
      segment(bar, Math.max(weeklyFrom, reset), next, "projected", "Usable after reset " + date(reset) + " until " + date(next));
      segment(bar, next, end, "depleted", "Weekly quota projected to run out " + date(next));
    }
    if (joint) {
      for (const span of joint[a.forecast.pool_key] || []) {
        const stop = Math.min(axis.horizon, Date.parse(span.end));
        const from = Date.parse(span.start);
        const future = route && from > now;
        segment(bar, from, stop, future ? "expected" : "jointCoverage",
          (future ? "Expected after reset" : "Both limits covered") + " · " + date(span.start) + " → " + date(stop));
      }
    }
  }
  const limits = modelLimits(a, now).filter(l => !route?.model || route.model === l.model);
  const block = plan?.short_term?.blocks?.[a.forecast?.pool_key];
  if (block && !(route && block.confirmed && route.availableAt >= Date.parse(block.end))) {
    const text = (block.confirmed ? "5-hour limit" : "Estimated 5-hour limit") +
      " · " + date(block.start) + " → " + date(block.end);
    segment(bar, Date.parse(block.start), Math.min(Date.parse(block.end), horizon),
      route && block.confirmed ? "blocked" : "shortGap", text);
  }
  function mark(at, kind) {
    if (!(at > now && at < end) || status === "Paused") return;
    const tick = el("span", undefined, "resetTick");
    tick.style.left = x(at) + "%";
    tick.title = kind + " reset " + date(at);
    tick.setAttribute("role", "img");
    tick.setAttribute("aria-label", tick.title);
    bar.append(tick);
  }
  mark(reset, "Weekly");
  if (route) {
    const { risk, count, retry, availableAt } = route;
    const until = Math.max(retry || 0, availableAt || 0);
    if (risk && !block) {
      const weeklyEnd = win?.limit_at ? Date.parse(win.limit_at) : reset;
      const stop = Math.min(weeklyEnd, horizon);
      if (left > 0 && validPoolReading(w, now)) {
        segment(bar, now, Math.min(risk.crossing, stop), "jointCoverage", "At recent usage until " + date(risk.crossing));
        segment(bar, risk.reset, stop, "expected", "Expected after 5-hour reset at " + date(risk.reset));
      }
      segment(bar, risk.crossing, Math.min(risk.reset, horizon), "shortGap", "5-hour limit possible at " + date(risk.crossing));
    }
    const short = Date.parse(a.five_hour?.reset);
    if (poolMember(a) && !a.requiresSignIn && (freshReading(a.five_hour, now) || route.reset.hold))
      mark(short, "5-hour");
    if (until > now && Number.isFinite(until)) {
      const reserve = status === "Reserve" && !route.reset.hold && !limits.length;
      segment(bar, now, until, reserve ? "reserve" : "blocked", limits.length ? modelLimitText(limits) : route.blocked);
    } else if (until === Infinity || (route.model && !a.models?.includes(route.model))) {
      segment(bar, now, end, "unestimated", route.blocked || "Model unavailable");
    }
    if (count) bar.append(el("span", undefined, "activeTick"));
    return bar;
  }
  if (limits.length) segment(bar, now, limits[0].retry, "shortGap", modelLimitText(limits));
  const line = el("div", undefined, "timelineRow");
  const name = el("small", connectionLabel(a), "timelineName");
  name.title = label(a);
  const balance = el("b", status);
  if (sample) balance.title = (w === a.forecast?.pool_sample ? "Saved balance " : "Measured ") + date(w.at);
  name.append(balance);
  line.append(name, bar);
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
  if (outlook.rate > 0) section.append(el("small", "Recent 5-hour usage across accounts · " + paceText(outlook.rate) +
    (outlook.mixed ? " · approximate across plan sizes" : "")));
  return section;
}

function coverageGroup(provider, accounts, now, plan) {
  const end = plan ? Date.parse(plan.end) : now + 7 * 86400000;
  const axis = coverageScale(now, end, plan?.short_term);
  const group = el("section", undefined, "coverageGroup");
  const header = el("div", undefined, "timelineRow coverageScale");
  const name = el("h3", provider === "claude" ? "Claude pool" : "Codex pool");
  if (!plan) {
    name.append(el("span", accounts.some(hasModelTraffic) ? "No forecast yet" : "No usage yet"));
  } else {
    const n = plan.gaps.length;
    const temporary = plan.short_term?.gaps?.length;
    const uncertain = plan.short_term?.unknown;
    const status = plan.short_term?.modelNames || plan.short_term?.restricted ? "Model limits" : n ? "Weekly quota runs out " + (n === 1 ? "once" : n + " times") :
      temporary ? "5h limits interrupt service" : uncertain ? "Partial 5h forecast" : "Weekly quota lasts 7 days";
    name.append(el("span", status, n ? "metric-bad" : temporary || uncertain ? "metric-warn" : ""));
  }
  header.append(name, axis.dates);
  group.append(header);
  const gaps = plan && coverageGaps(group, plan, axis);
  for (const a of accounts) group.append(accountCoverage(a, plan, axis));
  if (gaps?.childElementCount) {
    if (plan.short_term?.gaps?.length && !plan.short_term.modelNames)
      group.append(el("small", "The weekly forecast assumes steady demand. A 5-hour limit can make the weekly quota last longer."));
    group.append(gaps);
  }
  if (plan?.short_term?.gaps?.length) group.append(shortTimeline(plan.short_term, now));
  return group;
}

function drawTimeline(orderedAccounts, now, plans = new Map()) {
  const groups = [];
  for (const provider of ["claude", "codex"]) {
    const accounts = orderedAccounts.filter(a => a.provider === provider);
    if (accounts.length) groups.push([provider, accounts, now, plans.get(provider)]);
  }
  byId("windows").hidden = !groups.length;
  byId("timeline").replaceChildren(...groups.map(args => coverageGroup(...args)));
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
    if (rejected && (!headers.has(prefix + "utilization") ||
        (windowMinutes === 300 && (!Number.isFinite(fraction) || fraction < 0)))) used = null;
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
    const candidates = observations.map(obs => hostQuotaWindow(account.provider, obs, now, windowMinutes)).filter(Boolean);
    // Apply holds before evaluating later headers, regardless of model order.
    if (windowMinutes === 300) candidates.sort((a, b) => Date.parse(a.at) - Date.parse(b.at));
    for (const candidate of candidates) {
      const at = Date.parse(candidate.at);
      if (at <= absentAt || (["manual", "automatic"].includes(source) && at <= Date.parse(sample.at))) continue;
      // The host may retain an expired window on another model, or a stale
      // balance from before a reload. Neither can cancel a confirmed hold.
      if (windowMinutes === 300 && Date.parse(sample?.reset) > now &&
          (Date.parse(candidate.reset) <= now || (sample.rejected || sample.used >= 100) &&
            !candidate.rejected && candidate.used < 100 && !freshReading(candidate, now))) continue;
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
    const accountRestricted = a.provider === "claude" && (f?.disabled === true || f?.status === "disabled") &&
      (f.refresh_error?.code === "account_on_hold" || f.status_message === "account_on_hold");
    const poolSnapshot = data.capacity?.[a.provider] ? a : undefined;
    const tier = !poolSnapshot?.plan?.weight && (f?.organization_type || f?.rate_limit_tier) ? claudePlan(f) : a.plan;
    return {
      ...a,
      ...mergeQuotaWindows(a, f, now),
      poolSnapshot,
      plan: a.provider === "claude" ? tier : undefined,
      hostRequests: f?.success > 0 || f?.failed > 0,
      cooldowns: mergedCooldowns(f?.cooldowns, a.model_holds, now),
      model_quotas: f?.model_quotas,
      requiresSignIn: f?.requires_sign_in,
      access_token_expires_at: f?.access_token_expires_at,
      next_refresh_after: f?.next_refresh_after,
      unavailable: f?.unavailable ?? a.unavailable,
      accountRestricted,
      disabled: accountRestricted || (f?.disabled ?? a.disabled),
      next_retry_after: f?.next_retry_after ?? a.next_retry_after,
    };
  });
  return { data, accounts: connectionLabels(accounts) };
}

// A host reload recreates the embedded page with its original URL. Keep the
// view in this tab, independent of the management console's own fragment.
const viewKey = plugin + ":view:v1";
let viewReady = false;
function rememberView() {
  if (!viewReady || !key) return;
  try {
    sessionStorage.setItem(viewKey, JSON.stringify({
      provider, timelineHours, order: byId("connectionOrder").value,
      claude: byId("claudeModel").value || byId("claudeModel").dataset.savedModel,
      codex: byId("codexModel").value || byId("codexModel").dataset.savedModel,
      report: usageReport.view(),
    }));
  } catch { /* Storage can be disabled for embedded pages. */ }
}
globalThis.addEventListener?.("pagehide", rememberView);

function restoreView() {
  let saved;
  try {
    saved = JSON.parse(sessionStorage.getItem(viewKey));
  } catch { return; }
  if (!saved || typeof saved !== "object") return;
  if (saved.provider === "statistics" || (saved.provider === "projects" && snapshot.projects_enabled) ||
      rows.some(a => a.provider === saved.provider)) provider = saved.provider;
  if ([5, 24, 168].includes(saved.timelineHours)) timelineHours = saved.timelineHours;
  if (["route", "active", "reset"].includes(saved.order)) byId("connectionOrder").value = saved.order;
  for (const name of ["claude", "codex"]) {
    if (typeof saved[name] === "string") byId(name + "Model").dataset.savedModel = saved[name];
  }
  if (saved.report) usageReport.restore(saved.report);
}

async function load(afterSave = false) {
  if (!key || loading || (writing && !afterSave)) return;
  const read = loading = Symbol();
  try {
    const { data, accounts } = await readDashboard();
    if (read !== loading) return;
    rows = accounts;
    snapshot = data;
    const initial = !viewReady;
    if (initial) restoreView();
    viewReady = true;
    byId("dashboard").hidden = false;
    byId("refresh").hidden = false;
    byId("login").hidden = true;
    if (data.error) notify(data.error);
    draw();
    if (initial && reportTab()) void usageReport.refresh();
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
    "A 20% reserve lets you use up to 80% of the weekly quota.";
  if (input.value && input.validity.valid) {
    hint =
      reserve === 100
        ? "A 100% reserve pauses new requests on this account."
        : reserve === 0
          ? "You can use the full weekly quota."
          : "Pause new requests when " +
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
  if (writing) throw new Error("Wait for the current change to save, then try again.");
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
      }, "Saved · " + control.textContent);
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
  if (reportTab()) return usageReport.refresh();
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
// The first draw can restore a report tab, so wait for all deferred scripts.
document.addEventListener?.("DOMContentLoaded", () => {
  key = rememberedLogin();
  if (key) load();
  else byId("login").hidden = false;
  setInterval(() => {
    if (!document.hidden && !reportTab()) load();
  }, 2000);
}, { once: true });
