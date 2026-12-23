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
    missing: 0, cost: 0, priced: 0, pricedTokens: 0, unknown: 0, tracked: 0, shortReported: 0, longReported: 0,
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
      // A five-minute row can include requests with only a token total.
      sum.pricedTokens += Math.min(row.total_tokens, tokens.input + tokens.output + tokens.read + tokens.write);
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

// Duration spans the full task, even when its start precedes the selected dates.
function progressDurations(rows) {
  return durationDistribution(rows.filter(r => !r.incomplete && r.started_at > 0 && r.completed_at >= r.started_at)
    .map(r => r.completed_at - r.started_at));
}

function durationDistribution(times) {
  if (!times.length) return { count: 0 };
  times.sort((a, b) => a - b);
  function percentile(p) {
    const index = p * (times.length - 1), left = Math.floor(index);
    return times[left] + (times[Math.ceil(index)] - times[left]) * (index - left);
  }
  return {
    count: times.length, mean: times.reduce((a, b) => a + b, 0) / times.length,
    min: times[0], q1: percentile(.25), median: percentile(.5), q3: percentile(.75), max: times.at(-1),
  };
}

function epicDurationBounds(row) {
  const { started_at: start, completed_at: end, earliest_start: earliest } = row;
  if (!(start > 0 && end >= start)) return null;
  if (!row.incomplete) return [end - start, end - start];
  if (!(earliest > 0 && earliest <= start)) return null;
  return [end - start, end - earliest];
}

// Order statistics and both averages are monotone in each duration. Compute the
// two ends independently, since the ordering of epics can change between them.
function epicDurations(rows) {
  const timed = rows.filter(r => r.bounds);
  const done = timed.reduce((n, r) => n + r.done, 0);
  const ends = [0, 1].map(i => {
    const stats = durationDistribution(timed.map(r => r.bounds[i]));
    if (done) stats.weighted = timed.reduce((n, r) => n + r.done * r.bounds[i], 0) / done;
    return stats;
  });
  return { count: timed.length, done, ends };
}

const usageReport = (() => {
  const compact = new Intl.NumberFormat("en-US", { notation: "compact", maximumFractionDigits: 2 });
  const usd = new Intl.NumberFormat("en-US", { style: "currency", currency: "USD" });
  const amount = (cost) => cost > 0 && cost < 0.01 ? "<$0.01" : usd.format(cost);
  const estimated = (sum) => sum.priced ? amount(sum.cost) + (sum.unknown || sum.missing ? "*" : "") : "—";
  const pricedShare = sum => observedShare(sum.pricedTokens, sum.total);
  const coverageLabel = sum => sum.total ? pricedShare(sum) + " of tokens priced" : "No token counts";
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
  let savedFilters;
  let choices = { accounts: {}, models: [] };

  function groupRows(rows, key) {
    const groups = new Map();
    for (const row of rows) {
      const label = key(row);
      if (!groups.has(label)) groups.set(label, []);
      groups.get(label).push(row);
    }
    return groups;
  }

  const projectColors = ["var(--green)", "#a3b8f5", "#c6abed", "#f2bc71"];
  const projectGroups = new Map([
    ["epic", { label: "Epic task", title: "Epic tasks", color: projectColors[0] }],
    ["bug", { label: "Bug", title: "Bugs", color: projectColors[1] }],
    ["issue", { label: "Issue", title: "Issues", color: projectColors[2] }],
    ["backlog", { label: "Backlog", title: "Backlog", color: projectColors[3] }],
    ["micro", { label: "Micro", title: "Micro", color: "#7ad1e6" }],
  ]);
  const projectLabels = { project_id: "Project", group: "Worker group", issue: "GitHub issue", model: "Model" };
  const isProject = id => id && id !== "unassigned" && id !== "unmeasured";

  function projectName(dimension, key, rows) {
    if (dimension === "project_id") return rows[0].project;
    if (dimension === "group") return projectGroups.get(key)?.title || key || "No worker group";
    if (dimension === "issue") return key ? "#" + key : "No issue linked";
    return modelLabel(key);
  }

  function issueLink(repo, number) {
    const link = el("a", "#" + number, "issueLink");
    link.href = "https://github.com/" + repo + "/issues/" + number;
    link.target = "_blank";
    link.rel = "noopener noreferrer";
    link.title = "Open " + repo + "#" + number + " on GitHub in a new tab";
    return link;
  }

  function issueCell(label, rows) {
    if (!rows?.length || !/^#[1-9]\d*$/.test(label)) return el("th", label);
    const first = rows[0];
    const repo = rows.every(r => r.github_repo === first.github_repo) && first.github_repo;
    // The current GitHub relationship supersedes historical launcher hints, even after removal.
    const current = repo && first.github_title && rows.every(r => r.github_title === first.github_title &&
      r.github_parent === first.github_parent && r.github_parent_title === first.github_parent_title);
    const parents = new Set(rows.map(r => r.parent || 0));
    const parent = current ? first.github_parent : first.parent;
    if (!repo && !parent && parents.size === 1) return el("th", label);

    function part(number, title, stateField) {
      const item = el("span", undefined, "issuePart");
      const link = repo ? issueLink(repo, number) : el("span", "#" + number);
      if (repo && title) {
        link.title = title;
        const checkedAt = stateField === "github_parent_state" ? first.github_parent_checked_at || first.github_checked_at : first.github_checked_at;
        const state = checkedAt && first[stateField];
        if ((state === "OPEN" || state === "CLOSED") && rows.every(r => r[stateField] === state)) {
          link.setAttribute("data-state", state);
          const status = state === "CLOSED" ? "Closed" : "Open";
          link.title = status + " · GitHub checked " + stamp(checkedAt) + "\n" + title;
          link.setAttribute("aria-label", "#" + number + " " + status + " · " + title);
        } else link.setAttribute("aria-label", "#" + number + " " + title);
      }
      item.append(link);
      if (title) {
        const caption = el("small", title);
        caption.title = title;
        item.append(caption);
      }
      return item;
    }

    const cell = el("th");
    const path = el("div", undefined, "issuePath");
    if (!current && parents.size > 1) path.append(el("span", "Multiple parents", "issuePart"));
    else if (parent) path.append(part(parent, current && first.github_parent_title, "github_parent_state"));
    if (path.children.length) path.append(el("span", "›", "issueNext"));
    path.append(part(first.issue, current && first.github_title, "github_state"));
    cell.append(path);
    return cell;
  }

  function projectTable(rows, sum, projectBy) {
    const table = el("table");
    const header = table.createTHead().insertRow();
    const issue = projectBy === "issue";
    byId("issueLegend").hidden = !issue || !rows.some(r => r.github_checked_at &&
      [r.github_state, r.github_parent_state].some(state => state === "OPEN" || state === "CLOSED"));
    const showGroup = issue && rows.some(r => r.group);
    if (issue) table.classList.add("issueTable");
    const labels = [projectLabels[projectBy]];
    if (showGroup) labels.push("Worker group");
    labels.push("Attempts", "Tokens", "Token share", "Tokens priced", "Est. API cost");
    header.append(...labels.map(name => el("th", name)));
    const groups = groupRows(rows, r => r[projectBy] || "");
    const entries = Array.from(groups, ([id, values]) => ({
      id, values, name: projectName(projectBy, id, values), totals: usageTotals(values),
      unknown: projectBy === "project_id" ? !isProject(id) : !id,
    })).sort((a, b) => a.unknown - b.unknown || b.totals.total - a.totals.total || a.name.localeCompare(b.name));
    const body = table.createTBody(), foot = table.createTFoot();
    function line(parent, entry, index) {
      const { id, name, totals, values, unknown } = entry;
      const tr = parent.insertRow();
      const first = issue ? issueCell(name, values) : el("th");
      first.scope = "row";
      if (unknown) tr.className = "projectUnknown";
      if (values && projectBy === "project_id" && !unknown) {
        const button = el("button", name, "projectLink");
        button.onclick = () => {
          selectedProject = { id, name };
          renderProjects();
          byId("projectsBack").focus();
        };
        first.append(button);
      } else if (!issue) first.textContent = name;
      tr.append(first);
      if (showGroup) {
        const group = values?.[0].group;
        const multiple = values?.some(r => r.group !== group);
        tr.append(el("td", !id ? "—" : multiple ? "Multiple" : projectGroups.get(group)?.label || group || "—"));
      }
      const tokens = el("td", compact.format(totals.total));
      tokens.title = fmt(totals.total);
      const shareCell = el("td", undefined, "projectShare");
      const meter = el("div", undefined, "projectMeter");
      if (values && sum.total) {
        const track = el("div", undefined, "statsTrack");
        const bar = el("i");
        bar.style.width = totals.total * 100 / sum.total + "%";
        const color = (projectBy === "group" || issue) && projectGroups.get(values[0].group)?.color;
        bar.style.background = unknown ? "#898e82" : color || projectColors[index % projectColors.length];
        track.append(bar);
        meter.append(track);
      }
      meter.append(el("span", observedShare(totals.total, sum.total)));
      shareCell.append(meter);
      const coverage = el("td", pricedShare(totals), totals.pricedTokens < totals.total ? "metric-warn" : "");
      coverage.title = fmt(totals.pricedTokens) + " of " + fmt(totals.total) + " tokens priced";
      tr.append(el("td", fmt(totals.attempts)), tokens, shareCell, coverage, el("td", estimated(totals)));
    }
    entries.forEach((entry, i) => line(body, entry, i));
    line(foot, { name: "Total", totals: sum });
    stackLabels(table, header, body);
    stackLabels(table, header, foot);
    byId("projectRows").replaceChildren(table);
  }

  function projectHeading() {
    const project = provider === "projects" && selectedProject;
    byId("statsTitle").hidden = !!project;
    byId("projectsBack").hidden = byId("projectName").hidden = !project;
    byId("projectName").textContent = project ? project.name || "…" : "";
    byId("statsFilters").hidden = !!project?.progress;
    byId("projectViews").hidden = !project?.synced && !project?.progress;
    for (const button of byId("projectViews").children)
      button.setAttribute("aria-pressed", String(button.value === (project?.progress ? "progress" : "usage")));
  }

  function renderProjects() {
    const { projects, available, enabled, run_dropped } = report;
    const all = projects?.rows || [];
    const project = selectedProject;
    const rows = project ? all.filter(row => row.project_id === project.id) : all;
    const synced = projects?.progress_projects || [];
    if (project) {
      const source = synced.find(p => p.project_id === project.id);
      project.synced = !!source;
      project.name = rows[0]?.project || source?.project || project.name;
      // Resolve restored IDs against fresh data. A removed project or sync
      // should leave a usable list, not an empty project with no name.
      if (available && projects?.available && !source && !projects.progress && (project.progress || !project.name)) {
        selectedProject = undefined;
        return project.progress ? reload() : renderProjects();
      }
    }
    projectHeading();
    const progress = !!project?.progress;
    byId("projectProgress").hidden = !progress;
    byId("projectTotals").hidden = byId("projectUsage").hidden = progress || !rows.length;
    // Keep synced repositories reachable for dates without any local usage.
    const others = project ? [] : synced.filter(p => !rows.some(r => r.project_id === p.project_id));
    const links = byId("progressProjects");
    links.hidden = !others.length;
    links.replaceChildren();
    if (others.length) {
      links.append(el("small", "Progress without usage in this selection"));
      for (const p of others) {
        const button = el("button", p.project, "projectLink");
        button.onclick = () => {
          selectedProject = { id: p.project_id, name: p.project, progress: true };
          reload();
          byId("projectsBack").focus();
        };
        links.append(button);
      }
    }
    byId("projectsContent").hidden = !available || !(progress || rows.length || others.length);
    refusalSummary("project", project && !progress && available && rows.length
      ? report.refusals?.filter(row => row.project_id === project.id) : []);
    if (progress) return renderProgress();
    const info = [];
    if (!enabled) info.push("SQLite history is paused.");
    if (run_dropped) info.push("Some usage reports were dropped. Totals may be incomplete.");
    if (!available) info.push("No SQLite history available.");
    else if (!projects) info.push("Project tracking is disabled. Reload the dashboard.");
    else {
      if (!projects.available) info.push("Project data source unavailable. Check the local project registry.");
      if (!rows.length) info.push("No recorded Claude usage for these dates and filters.");
      else if (rows.every(r => r.project_id === "unmeasured"))
        info.push("Only new Claude usage after setup can be linked to projects.");
      else if (rows.every(r => r.project_id === "unassigned"))
        info.push("No project matches. Check the SessionStart hook and start Claude Code in a Git repository.");
      else if (rows.some(r => r.project_id === "unmeasured")) {
        if (projects.first_bucket >= report.edges[0])
          info.push("Project data starts around " + stamp(projects.first_bucket) + ".");
        info.push("Not measured includes earlier usage and gaps in tracking.");
      }
    }
    notice(info.join(" "));
    if (!rows.length || !available) return;
    const sum = project ? usageTotals(rows) : report.sum;
    const groups = byId("projectGroup");
    const dimensions = project
      ? ["issue", "group", "model"].filter(field => field === "model" || rows.some(r => r[field]))
      : ["project_id"];
    const projectBy = dimensions.includes(project?.by) ? project.by : dimensions[0];
    groups.hidden = dimensions.length < 2;
    for (const button of groups.children) {
      button.hidden = !dimensions.includes(button.value);
      button.setAttribute("aria-pressed", String(projectBy === button.value));
    }
    byId("projectBreakdown").textContent = projectBy === "issue" ? "By GitHub issue" : "By " + projectLabels[projectBy].toLowerCase();
    const attributed = rows.reduce((tokens, r) => tokens + (isProject(r.project_id) ? r.total_tokens : 0), 0);
    metrics("projectTotals", [
      ["Tokens", compact.format(sum.total)], ["Provider attempts", fmt(sum.attempts)],
      ["Est. API cost", estimated(sum), coverageLabel(sum)],
      project ? ["Input from cache", share(sum)] :
        ["Tokens linked to projects", observedShare(attributed, sum.total), "", attributed ? "metric-good" : ""],
    ]);
    projectTable(rows, sum, projectBy);
    const since = project && projects.first_bucket > report.edges[0] ? " · Project data since " + stamp(projects.first_bucket) : "";
    byId("projectPricing").textContent = fmt(sum.priced) + " of " + fmt(sum.attempts) +
      " attempts priced at API rates" + (sum.priced < sum.attempts ? " · * Partial estimates" : "") + since;
  }

  const progressModes = {
    in_progress: ["In progress", "On the board at the end of the period"],
    worked: ["Worked on", "Successful local requests during the period"],
    started: ["Started", "First moved to In progress during the period"],
    completed: ["Completed", "Completed on GitHub during the period"],
  };

  function durationLabel(seconds, minimum = false) {
    if (seconds < 86400) return elapsed(minimum ? Math.floor(seconds / 60) * 60 : seconds);
    const hours = minimum ? Math.floor(seconds / 3600) : Math.round(seconds / 3600);
    return Math.floor(hours / 24) + "d" + (hours % 24 ? " " + hours % 24 + "h" : "");
  }

  function durationMetrics(rows) {
    const s = progressDurations(rows);
    const span = (a, b) => durationLabel(a) + " – " + durationLabel(b);
    const coverage = fmt(s.count) + " of " + fmt(rows.length);
    metrics("progressDurations", [
      [s.count && s.count < rows.length ? "Average · " + coverage : "Average", s.count ? durationLabel(s.mean) : "—"],
      ["Median", s.count ? durationLabel(s.median) : "—", "", "metric-good"],
      ["Middle 50%", s.count > 1 ? span(s.q1, s.q3) : "—"],
      ["Measured", coverage],
    ]);
    return s.count > 1 ? "Measured range · " + span(s.min, s.max) + ". " : "";
  }

  function epicTime([low, high]) {
    if (low == null) return "—";
    const approx = low < high ? "≈ " : "";
    if (low < 86400) {
      const a = durationLabel(low), b = durationLabel(high);
      return a === b ? approx + a : a + " – " + b;
    }
    const days = seconds => (seconds / 86400).toFixed(1);
    const a = days(low), b = days(high);
    return a === b ? approx + a + (a === "1.0" ? " day" : " days") : a + " – " + b + " days";
  }

  function filterEpicStarts(rows) {
    const all = rows.map(r => ({ ...r, bounds: epicDurationBounds(r) }));
    const known = all.filter(r => r.bounds && !r.incomplete);
    const exact = !!selectedProject.knownStarts;
    byId("epicStarts").hidden = !exact && (!known.length || known.length === all.length);
    byId("allEpics").textContent = all.length === 1 ? "All epics (1)" : "All " + fmt(all.length) + " epics";
    byId("knownEpics").textContent = fmt(known.length) + " with known starts";
    byId("allEpics").setAttribute("aria-pressed", String(!exact));
    byId("knownEpics").setAttribute("aria-pressed", String(exact));
    return exact ? known : all;
  }

  const epicSizes = [
    { name: "Small", label: "1–3", max: 3 }, { name: "Medium", label: "4–10", max: 10 },
    { name: "Large", label: "11–20", max: 20 }, { name: "XL", label: "21+", max: Infinity },
  ];

  function epicSize(row) {
    return row.done > 0 ? epicSizes.find(size => row.done <= size.max) : null;
  }

  function completionBySize(rows, issues) {
    const measured = (count, total) => count === total ? fmt(count) : fmt(count) + " of " + fmt(total);
    const tracked = progressDurations(issues);
    const comparison = [["Tracked issue", measured(tracked.count, issues.length),
      tracked.count ? durationLabel(tracked.median) : "—"]];
    for (const size of epicSizes) {
      const group = rows.filter(r => epicSize(r) === size);
      const s = epicDurations(group);
      const title = el("span", size.name + " epic");
      title.append(el("small", size.label + " sub-issues done"));
      comparison.push([title, measured(s.count, group.length), epicTime(s.ends.map(t => t.median))]);
    }
    byId("epicSizes").hidden = false;
    summaryTable("epicSizeRows", ["Work", "Measured", "Median time"], comparison, false);
  }

  function epicMetrics(rows) {
    const { count, done, ends } = epicDurations(rows);
    const field = key => epicTime(ends.map(s => s[key]));
    const largest = rows.find(r => r.bounds && r.done);
    const share = largest && observedShare(largest.done, done);
    const ranges = rows.filter(r => r.bounds && r.incomplete).length;
    const coverage = ranges ? fmt(count - ranges) + " exact · " + fmt(ranges) + (ranges === 1 ? " range" : " ranges")
      : "Measured " + fmt(count) + " of " + fmt(rows.length);
    metrics("progressDurations", [
      ["Median per epic", field("median"), coverage, "metric-good"],
      ["Average weighted by sub-issues", field("weighted"),
        largest ? "#" + largest.issue + " accounts for " + share + " of the weight" : "No eligible sub-issues", "epicWeighted"],
    ]);
    return { count, done, ends, ranges };
  }

  function epicWeight(value, total) {
    const meter = el("div", undefined, "projectMeter");
    if (total && value != null) meter.append(bar([[value, "#c6abed"]], total));
    meter.append(el("span", value != null ? observedShare(value, total) : "—"));
    return meter;
  }

  function progressIssues(issues, epics, tracked) {
    const cards = byId("progressCards");
    const mode = !tracked && selectedProject.mode === "worked" ? "in_progress" : selectedProject.mode || "in_progress";
    const buttons = [];
    for (const [key, [label]] of Object.entries(progressModes)) {
      if (!tracked && key === "worked") continue;
      const subset = issues.filter(r => r[key]);
      const tasks = subset.filter(r => r.parent).length;
      const epicCount = epics.filter(r => tracked && key === "in_progress" ? r.tracked_in_progress : r[key]).length;
      const button = el("button");
      button.setAttribute("aria-pressed", String(key === mode));
      const counts = el("strong", fmt(subset.length) + (subset.length === 1 ? " issue " : " issues "));
      counts.append(el("span", "· " + fmt(epicCount) + (epicCount === 1 ? " epic" : " epics")));
      button.append(el("span", label), counts, el("small", fmt(tasks) + (tasks === 1 ? " sub-issue" : " sub-issues") +
        " · " + fmt(subset.length - tasks) + " standalone"));
      const index = buttons.length;
      button.onclick = () => {
        selectedProject.mode = key;
        selectedProject.parent = undefined;
        renderProgress();
        cards.children[index].focus();
      };
      buttons.push(button);
    }
    cards.replaceChildren(...buttons);
    let rows = issues.filter(r => r[mode]);
    const groups = byId("progressGroups");
    const parents = groupRows(rows, r => r.parent || 0);
    if (!parents.has(selectedProject.parent)) selectedProject.parent = undefined;
    groups.replaceChildren();
    groups.hidden = parents.size < 2;
    if (!groups.hidden) {
      const options = [[undefined, "All", rows.length]];
      for (const [id, children] of parents) {
        const title = children[0].parent_title?.replace(/^epic:\s*/i, "");
        options.push([id, id ? "#" + id + (title ? " " + title : "") : "Standalone", children.length]);
      }
      if (options.length > 9) {
        const select = el("select");
        select.setAttribute("aria-label", "Filter by parent");
        for (const [id, name, n] of options) {
          const option = el("option", name + " (" + fmt(n) + ")");
          option.selected = selectedProject.parent === id;
          select.append(option);
        }
        select.onchange = () => {
          selectedProject.parent = options[select.selectedIndex][0];
          renderProgress();
          groups.children[0].focus();
        };
        groups.append(select);
      } else {
        for (const [index, [id, name, n]] of options.entries()) {
          const button = el("button");
          button.title = name;
          button.setAttribute("aria-pressed", String(selectedProject.parent === id));
          button.append(el("span", name), el("b", fmt(n)));
          button.onclick = () => {
            selectedProject.parent = id;
            renderProgress();
            groups.children[index].focus();
          };
          groups.append(button);
        }
      }
    }
    if (selectedProject.parent !== undefined) rows = parents.get(selectedProject.parent);
    rows.sort((a, b) => mode === "completed" ? b.completed_at - a.completed_at :
      mode === "started" ? b.started_at - a.started_at : (a.parent || Infinity) - (b.parent || Infinity) || a.issue - b.issue);
    return { rows, mode };
  }

  function progressTable(p, rows, epic, open, weights) {
    byId("progressRows").setAttribute("data-weights", String(!!weights));
    if (!rows.length) return byId("progressRows").replaceChildren(el("small", "No matches for this period."));
    const link = (n, name) => {
      const node = issueLink(p.github_repo, n);
      if (name) node.title = name;
      return node;
    };
    const elapsedTime = r => {
      const end = r.completed_at || (r.open && p.as_of);
      return r.started_at > 0 && end >= r.started_at ? end - r.started_at : null;
    };
    const max = rows.reduce((v, r) => Math.max(v, r.incomplete ? 0 : elapsedTime(r)), 0);
    const headers = weights
      ? ["Epic", "First recorded start", "Completed", "Epic duration", "Size", "Weight by sub-issues"]
      : [epic ? "Epic" : "Issue", epic ? "First task" : "Started", open ? "In progress" : "Completed", "Elapsed time"];
    summaryTable("progressRows", headers, rows.map(r => {
      const title = el("div", undefined, "issuePart");
      if (!epic && r.parent) title.append(link(r.parent, r.parent_title), el("span", " › ", "issueNext"));
      title.append(link(r.issue, r.title));
      if (r.title) {
        const caption = el("small", r.title);
        caption.title = r.title;
        title.append(caption);
      }
      if (epic) {
        const parts = [fmt(r.done) + " done"];
        if (open || r.remaining) parts.push(fmt(r.remaining) + " open");
        if (open || r.dropped) parts.push(fmt(r.dropped) + " dropped");
        if (r.incomplete) parts.push("Partial history");
        title.append(el("small", parts.join(" · ")));
      }
      if (weights) {
        const duration = r.bounds ? epicTime(r.bounds) : r.started_at > 0 && r.started_at <= r.completed_at ?
          "≥ " + durationLabel(r.completed_at - r.started_at, true) : "—";
        const time = el("span", duration, r.incomplete ? "metric-warn" : "");
        if (r.bounds && r.incomplete) time.title = "Earliest possible start · " + stamp(r.earliest_start);
        return [title, r.started_at ? stamp(r.started_at) : "—", stamp(r.completed_at), time,
          epicSize(r)?.name || "—", epicWeight(r.bounds && r.done, weights.done)];
      }
      let end = r.completed_at ? stamp(r.completed_at) : r.in_progress ? "In progress" : r.open ? "Open" : "—";
      if (open && r.active_issues?.length) {
        end = el("span", undefined, "progressLinks");
        for (const number of r.active_issues) end.append(link(number));
      } else if (open) end = "—";
      else if (!epic && !r.open && r.reason !== "COMPLETED")
        end = ({ NOT_PLANNED: "Not planned", DUPLICATE: "Duplicate" })[r.reason] || "Closed";
      const meter = el("div", undefined, "projectMeter");
      const seconds = elapsedTime(r);
      if (seconds != null && !r.incomplete)
        meter.append(bar([[seconds, r.completed_at ? "var(--green)" : "#c6abed"]], max));
      meter.append(el("span", seconds == null ? "—" : (r.incomplete ? "≥ " : "") + durationLabel(seconds, r.incomplete),
        r.incomplete ? "metric-warn" : ""));
      return [title, r.started_at ? stamp(r.started_at) : "—", end, meter];
    }));
  }

  function renderProgress() {
    const p = report.projects?.progress;
    if (!report.available || !p || p.project_id !== selectedProject.id) {
      byId("projectsContent").hidden = true;
      return notice("Progress unavailable. Check the GitHub sync for this project.");
    }
    const { scope = "tracked" } = selectedProject;
    const tracked = scope === "tracked", open = scope === "open", epic = open || scope === "completed";
    const info = [];
    if (!p.complete) info.push("GitHub sync in progress. Counts are partial.");
    else if (p.partial) info.push("Partial GitHub history. Some activity may be missing.");
    if (p.since > report.edges[0]) info.push("GitHub coverage since " + stamp(p.since) + ".");
    if (epic && p.unverified_epics) info.push("Unverified epic completions excluded · " + fmt(p.unverified_epics));
    if (p.parent_changes) info.push("Some tasks moved after this period. Historical epic totals may be incomplete.");
    if (tracked && !p.first_activity) info.push("No issues linked to local usage. Select Repository to see GitHub activity.");
    else if (tracked && p.first_activity > report.edges[0]) info.push("Local activity since " + stamp(p.first_activity) + ".");
    if (tracked && report.run_dropped) info.push("Some local usage is missing.");
    if (tracked && !report.enabled) info.push("Local usage recording paused.");
    notice(info.join(" "));
    byId("progressChecked").textContent = p.checked_at ? "GitHub checked " + stamp(p.checked_at) : "Awaiting GitHub sync";
    for (const b of byId("progressScope").children) b.setAttribute("aria-pressed", String(scope === b.value));
    byId("progressCards").hidden = epic;
    byId("progressGroups").hidden = epic;
    let rows, mode, heading, context;
    if (epic) {
      mode = scope;
      rows = p.epics.filter(r => r[scope]).sort((a, b) => open ?
        Number(b.in_progress) - Number(a.in_progress) || a.issue - b.issue :
        b.done - a.done || b.completed_at - a.completed_at);
      heading = open ? "Open epics" : "Completed epics";
      context = open ? fmt(rows.filter(r => r.in_progress).length) + " in progress at period end"
        : "Epic and all its tasks closed · Dropped tasks shown separately";
    } else {
      const included = r => !tracked || r.tracked;
      ({ rows, mode } = progressIssues(p.issues.filter(included), p.epics.filter(included), tracked));
      [heading, context] = progressModes[mode];
    }
    const trackedIssues = scope === "completed" ? p.issues.filter(r => r.tracked && r.completed) : [];
    const showTimes = mode === "completed" && (rows.length > 0 || trackedIssues.length > 0);
    byId("progressTiming").hidden = !showTimes;
    byId("progressTimingTitle").textContent = epic ? "Epic completion time" : "Issue completion time";
    byId("progressDurations").setAttribute("data-epics", String(epic));
    byId("epicSizes").hidden = byId("epicStarts").hidden = true;
    let weights, note = "";
    if (showTimes && epic) {
      const hasEpics = rows.length > 0;
      if (hasEpics) rows = filterEpicStarts(rows);
      weights = epicMetrics(rows);
      completionBySize(rows, trackedIssues);
      const done = rows.reduce((n, r) => n + r.done, 0);
      context = rows.length ? fmt(done) + (done === 1 ? " completed sub-issue" : " completed sub-issues") :
        hasEpics ? "Choose All epics to include incomplete histories." : "";
      if (weights.ranges) note += "A sub-issue may have started before the first recorded start. ";
      if (weights.count < rows.length) note += fmt(rows.length - weights.count) + " excluded from timing. ";
      if (weights.count > 1) {
        const field = key => epicTime(weights.ends.map(s => s[key]));
        note += "Middle 50% · " + field("q1") + " to " + field("q3") +
          " · Shortest " + field("min") + " · Longest " + field("max") + ". ";
      }
    } else if (showTimes) note = durationMetrics(rows);
    byId("progressDurations").hidden = !rows.length;
    byId("progressHeading").textContent = heading + " · " + fmt(rows.length);
    byId("progressContext").textContent = context;
    if (scope === "repo" && (p.dropped || p.unresolved))
      note += fmt(p.dropped) + " dropped · " + fmt(p.unresolved) + " unknown close reasons excluded. ";
    if (open) note += "Elapsed since the first task started. ≥ marks a minimum.";
    if (!epic) note += "Elapsed since the first move to In progress, including pauses.";
    byId("progressFootnote").textContent = note;
    progressTable(p, rows, epic, open, weights);
  }

  function metrics(id, entries) {
    const cells = entries.map(([name, value, note, tone]) => {
      const cell = el("div");
      cell.append(el("span", name), el("strong", value, tone));
      if (note) cell.append(el("small", note));
      return cell;
    });
    byId(id).replaceChildren(...cells);
  }

  function summaryTable(id, labels, rows, stack = true) {
    const table = el("table");
    const header = table.createTHead().insertRow();
    header.append(...labels.map(name => el("th", name)));
    const body = table.createTBody();
    for (const values of rows) {
      const tr = body.insertRow();
      for (const [i, value] of values.entries()) {
        const cell = el(i ? "td" : "th");
        if (!i) cell.scope = "row";
        if (typeof value === "string") cell.textContent = value;
        else cell.append(value);
        tr.append(cell);
      }
    }
    if (stack) stackLabels(table, header, body);
    byId(id).replaceChildren(table);
  }

  function modelLabel(name) {
    return name.replace(/^claude-(opus|sonnet|haiku)-(\d+)-(\d+)$/i,
      (_, family, major, minor) => family[0].toUpperCase() + family.slice(1) + " " + major + "." + minor);
  }

  function modelTag(name) {
    const tag = el("span", modelLabel(name), "statsKey");
    tag.style.setProperty("--model-color", modelStyle(name).color);
    tag.title = name;
    return tag;
  }

  function bar(segments, scale) {
    const track = el("div", undefined, "statsTrack");
    for (const [amount, color] of segments) {
      if (!(scale > 0 && amount > 0)) continue;
      const fill = el("i");
      fill.style.width = Math.min(100, amount / scale * 100) + "%";
      fill.style.background = color;
      track.append(fill);
    }
    return track;
  }

  function comparison(name, fraction, color, note) {
    const row = el("div", undefined, "statsCompare");
    row.append(el("span", name), bar([[fraction, color]], 1),
      el("b", fraction == null ? "—" : observedShare(fraction, 1)));
    if (note) row.append(el("small", note));
    return row;
  }

  const errors = {
    weekly_reserve_429: "blocked by the weekly reserve",
    weekly_exhausted_429: "blocked because weekly quota ran out",
    five_hour_429: "blocked by the 5-hour limit",
    quota_unknown_503: "blocked because quota could not be checked",
    pacing_429: "asked to retry when a model becomes available (429)",
    other_429: "hit another rate limit (429)", other_503: "failed because the service was unavailable (503)",
    rejected: "rejected for other reasons", failed: "failed for other reasons",
  };
  const outcomes = [
    ["direct", "Succeeded without a quota block", "var(--green)"],
    ["recovered", "Succeeded after a quota block", "#8acaff"],
    ["failed", "Failed", "var(--red)"],
    ["canceled", "Canceled", "var(--amber)"],
    ["unknown", "Result unknown", "var(--muted)"],
  ];

  function outcomeTotals(counts) {
    const total = Object.values(counts).reduce((sum, n) => sum + n, 0);
    const failed = Object.keys(errors).reduce((n, key) => n + (counts[key] || 0), 0);
    const { succeeded: direct = 0, succeeded_after_gate: recovered = 0, canceled = 0 } = counts;
    const succeeded = direct + recovered, known = succeeded + failed;
    return { total, direct, recovered, succeeded, failed, known, canceled, unknown: total - known - canceled };
  }

  function requestSummary(records, note) {
    const list = byId("statsOutcomeSummary"), period = byId("statsOutcomePeriod");
    period.textContent = note;
    list.replaceChildren();
    if (!records.length) return;
    const counts = completedCounts(records);
    const totals = outcomeTotals(counts);
    const info = el("div"), numbers = el("dl");
    const headline = el("h4", undefined, totals.failed ? "metric-bad" : "");
    headline.append(el("strong", totals.known ? fmt(totals.failed) : "—"),
      el("span", totals.known ? (totals.failed === 1 ? "request failed" : "requests failed") : "No known results"));
    info.append(headline);
    const top = Object.keys(errors).filter(key => counts[key]).sort((a, b) => counts[b] - counts[a])[0];
    if (top && top !== "failed" && top !== "rejected")
      info.append(el("small", fmt(counts[top]) + " " + errors[top], "failureReason"));
    const intervals = report.request_intervals || [];
    if (intervals.length) {
      const seconds = intervals.reduce((n, i) => n + i.seconds, 0);
      const duration = seconds < 60 ? "<1 min" : seconds < 3600 ? fmt(Math.floor(seconds / 60)) + " min" :
        fmt(Math.floor(seconds / 3600)) + "h " + Math.floor(seconds % 3600 / 60) + "m";
      const times = report.hourly ? " · " + stamp(intervals[0].start).slice(11) + "–" + stamp(intervals.at(-1).end).slice(11) : "";
      info.append(el("small", duration + " recorded" + times));
    }
    for (const [key, name] of [["total", "Total requests"], ["succeeded", "Succeeded"], ["recovered", "↳ After a quota block"],
      ["canceled", "Canceled"], ["unknown", "Result unknown"]]) {
      if (!totals[key] && (key === "unknown" || key === "recovered")) continue;
      const cls = key === "recovered" ? "afterGate" : "";
      numbers.append(el("dt", name, cls), el("dd", fmt(totals[key]), cls));
    }
    info.append(numbers);
    list.append(info);
    if (!intervals.length) return;
    const plot = el("div", undefined, "statsRates"), legend = el("div", undefined, "statsLegend");
    const rows = intervals.map(i => ({ ...i, ...outcomeTotals(i.outcomes) }));
    const max = Math.max(...rows.map(i => i.seconds ? i.total * 60 / i.seconds : 0));
    const unit = el("small", "Requests per minute");
    unit.title = "Average over the time the proxy was recording in each interval";
    plot.append(unit);
    for (const i of rows) {
      const row = el("div", undefined, "statsRate");
      const time = stamp(i.start), end = stamp(i.end);
      const label = report.hourly ? time.slice(11) + "–" + end.slice(11) : time.slice(5);
      const scale = i.seconds * max / 60;
      const track = bar(outcomes.map(([key, , color]) => [i[key], color]), scale);
      if (!i.seconds) track.classList.add("missing");
      const rate = i.seconds ? i.total * 60 / i.seconds : 0;
      row.append(el("span", label), track, el("b", !i.seconds ? "—" : rate && rate < .01 ? "<0.01" : fmt(rate)));
      const hint = [time + " – " + end, fmt(i.seconds) + " seconds recorded",
        ...outcomes.filter(([key]) => i[key]).map(([key, label]) => label + " · " + fmt(i[key]))].join("\n");
      row.title = hint;
      row.setAttribute("aria-label", hint);
      row.setAttribute("role", "img");
      plot.append(row);
    }
    for (const [key, name, color] of outcomes) {
      if (totals[key]) legend.append(legendItem(name, color, ""));
    }
    plot.append(legend);
    list.append(plot);
  }

  function cacheSummary({ sum, cache_health, cache_health_since }) {
    metrics("statsCacheHead", [
      ["Input read from cache", share(sum), compact.format(sum.read) + " tokens"],
      ["5-minute cache", compact.format(sum.short), "tokens written"],
      ["1-hour cache", compact.format(sum.long), "tokens written"],
      ["Account switches", observedShare(sum.switches, sum.continuations),
        fmt(sum.switches) + " of " + fmt(sum.continuations) + " session follow-ups"],
    ]);
    const plot = byId("statsCacheBars");
    plot.replaceChildren();
    if (!cache_health?.some(r => r.eligible)) {
      if (!byId("statsCacheHealth").hidden) plot.append(el("small", byId("statsCacheNote").textContent));
      return;
    }
    const since = cache_health_since > report.edges[0] ? " · Since " + stamp(cache_health_since) : "";
    plot.append(el("small", "Claude follow-ups that wrote at least half the input to cache" + since));
    for (const switched of [false, true]) {
      const rows = cache_health.filter(r => r.switched === switched);
      const n = rows.reduce((sum, row) => sum + row.eligible, 0);
      const large = rows.reduce((sum, row) => sum + row.large, 0);
      plot.append(comparison(switched ? "Switched account" : "Same account",
        n ? large / n : null, switched ? "var(--amber)" : "var(--green)", fmt(large) + " of " + fmt(n)));
    }
  }

  function attempts({ sum, timing, routing, usage, cache_context_since }) {
    const { ms, n } = usagePercentile(timing, "ttft");
    const retries = (routing || []).filter(r => r.kind === "retry_success");
    const recovered = retries.reduce((sum, r) => sum + r.events, 0);
    const rateLimit = retries.reduce((sum, r) => sum + (r.detail === "rate_limit" ? r.events : 0), 0);
    const timingText = ms == null ? "—" : ms < 1000 ? Math.ceil(ms) + " ms" : fmt(ms / 1000) + " s";
    metrics("statsAttemptHead", [
      ["Provider attempts", fmt(sum.attempts), "Includes retries"],
      ["Failed attempts", fmt(sum.failed), observedShare(sum.failed, sum.attempts) + " of attempts", failureTone(sum.failed, sum.attempts)],
      ["Successful retries", recovered || cache_context_since ? fmt(recovered) : "—", rateLimit ? fmt(rateLimit) + " after a rate limit" : ""],
      ["Time to first token", timingText, "95th percentile · " + fmt(n) + " samples"],
    ]);
    const rows = Array.from(groupRows(usage, r => r.model), ([name, rows]) => [name, usageTotals(rows)]);
    rows.sort((a, b) => b[1].attempts - a[1].attempts);
    summaryTable("statsAttemptRows", ["Model", "Provider attempts", "Failed attempts", "Failure rate"],
      rows.map(([name, r]) => [modelTag(name), fmt(r.attempts), fmt(r.failed), observedShare(r.failed, r.attempts)]));
  }

  function totals(sum) {
    metrics("statsUsageHead", [
      ["Tokens incl. cache", compact.format(sum.total)], ["New input", compact.format(sum.input)],
      ["Output", compact.format(sum.output)], ["Est. cost at API rates", estimated(sum), coverageLabel(sum)],
    ]);
    const coverage = byId("statsPriceCoverage");
    coverage.replaceChildren();
    if (sum.pricedTokens < sum.total || sum.missing || sum.unknown) {
      const notes = [];
      if (sum.unknown) {
        const models = Array.from(groupRows(report.usage, r => r.model))
          .filter(([, rows]) => usageTotals(rows).unknown).map(([name]) => modelLabel(name));
        notes.push("No price for " + models.join(", "));
      }
      if (sum.missing) notes.push(fmt(sum.missing) + " attempts without itemized token counts");
      if (sum.total > sum.pricedTokens) {
        coverage.append(bar([[sum.pricedTokens, "var(--green)"], [sum.total - sum.pricedTokens, "var(--amber)"]], sum.total));
        notes.unshift(observedShare(sum.total - sum.pricedTokens, sum.total) + " of tokens unpriced");
      }
      coverage.append(el("small", notes.join(" · ")));
    }
    byId("statsPriced").textContent = fmt(sum.priced) + " of " + fmt(sum.attempts) + " attempts with a cost estimate" +
      (sum.priced < sum.attempts ? " · * Partial estimates" : "");
    const summary = byId("statsTotals");
    summary.replaceChildren();
    for (const [label, value, note, tone] of [
      ["Tokens", compact.format(sum.total), fmt(sum.total) + " incl. cache"],
      ["Provider attempts", fmt(sum.attempts), fmt(sum.failed) + " failed", failureTone(sum.failed, sum.attempts)],
      ["Input from cache", share(sum), compact.format(sum.read) + " tokens read"],
      ["Est. cost at API rates", estimated(sum), fmt(sum.priced) + " of " + fmt(sum.attempts) + " attempts with a cost estimate"],
    ]) {
      const cell = el("div");
      cell.append(el("span", label), el("strong", value), el("small", note, tone));
      cell.title = note;
      summary.append(cell);
    }
    const heading = el("div", undefined, "statsTotalPeriod");
    const start = Math.max(report.from || 0, report.edges[0]), end = Math.min(report.through || 0, report.edges.at(-1));
    const duration = end > start ? (report.hourly ? stamp(start).slice(11) + "–" + stamp(end).slice(11)
      : title(start) + " – " + title(end - 1)) : "";
    heading.append(el("b", "Usage"), el("span", duration));
    summary.append(heading);
    const notes = ["USD at base API rates from ccusage, including Opus and Sonnet 5.6. Subscription fees and request-specific pricing are excluded."];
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
      const item = legendItem(modelLabel(name), color, metric === "cost" ? estimated(sum) : compact.format(sum[metric]));
      item.title = metric === "cost" ? estimated(sum) : format(sum[metric]);
      legend.append(item);
      for (const [slot, part] of groupRows(rows, r => r.slot)) {
        const value = usageTotals(part)[metric];
        if (value) slots[slot].push({ value, color, name });
      }
    }
    while (slots.length && report.coverageBySlot[slots.length - 1] === "future" && !slots.at(-1).length) slots.pop();
    byId("statsChartUnit").textContent = ({ total: "Tokens", cost: "Estimated cost at API rates", attempts: "Provider attempts" })[metric] +
      (hourly ? " per hour" : " per day");
    plotBars(byId("statsPlot"), slots, format, metric === "cost" ? amount : compact.format,
      metric === "cost" ? "No cost estimate for this period." : metric === "attempts" ? "No attempts recorded." : "No tokens recorded.");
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
    const step = Math.max(1, Math.ceil(slots.length / 7));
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
    for (const name of [labels[group], "Attempts", "Failed", "New input", "Output", "Cache write", "Cache read", "Total", "Input from cache", "Est. cost at API rates"])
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
    byId("statsBreakdownTitle").textContent = "By " + labels[group].toLowerCase();
    summaryTable("statsCompactRows",
      [labels[group], "Token share", "New input", "Output", "Cache write", "Cache read", "Tokens priced", "Est. cost at API rates"],
      sorted.map(([name, v]) => [group === "model" ? modelTag(name) : name, observedShare(v.total, sum.total),
        compact.format(v.input), compact.format(v.output), compact.format(v.write), compact.format(v.read), pricedShare(v),
        v.unknown && !v.priced ? "No price" : estimated(v)]));
  }

  function details({ sum, timing }) {
    function duration(metric) {
      const { n, ms } = usagePercentile(timing, metric);
      const value = ms == null ? "—" : ms < 1000 ? Math.ceil(ms) + " ms" : fmt(ms / 1000) + " s";
      return value + " (" + fmt(n) + " samples)";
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
      ["Read from cache", fmt(sum.read)],
      ["Written for 5 min", fmt(sum.short)],
      ["Written for 1 hour", fmt(sum.long)],
    ];
    if (sum.write > sum.short + sum.long)
      writes.push(["Other writes", fmt(sum.write - sum.short - sum.long)]);
    panel("Cache tokens", writes);
    panel("Session follow-ups", [
      ["Comparable follow-ups", fmt(sum.continuations)],
      ["Account switches", fmt(sum.switches), failureTone(sum.switches, sum.continuations)],
      ["Cache tokens written on switches", fmt(sum.switchWrites)],
    ]);
    panel("Performance", [
      ["First token (95th percentile)", duration("ttft")],
      ["Total time (95th percentile)", duration("latency")],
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
    else if (!request_outcome_since && !records.length) notes.push("Request results are unavailable for this period.");
    else if (request_outcome_partial || coverageBySlot.some(state => state === "missing" || state === "partial"))
      notes.push("Recording covered only part of this period.");
    if (!records.length && request_outcome_since) notes.push("No requests recorded for these filters.");
    note.textContent = notes.join(" ");
    requestSummary(records, note.textContent);
    if (!records.length) return;
    const table = el("table"), header = table.createTHead().insertRow();
    table.setAttribute("aria-labelledby", "statsRequestTitle");
    for (const name of ["Provider", "Requests", "Succeeded", "Failed", "Failure rate", "Canceled", "Result unknown"])
      header.append(el("th", name));
    const body = table.createTBody();
    list.append(table);
    for (const provider of ["claude", "codex"]) {
      const counts = Object.create(null);
      for (const r of records) {
        if (r.provider === provider) counts[r.detail] = (counts[r.detail] || 0) + r.events;
      }
      const { total, recovered, succeeded, failed, known, canceled } = outcomeTotals(counts);
      if (!total) continue;
      const tone = failureTone(failed, known);
      const name = provider === "claude" ? "Claude" : "Codex";
      const tr = body.insertRow(), th = el("th", name);
      th.scope = "row";
      tr.append(th, el("td", fmt(total)), el("td", fmt(succeeded)), el("td", fmt(failed), tone),
        el("td", observedShare(failed, known), tone),
        el("td", fmt(canceled)), el("td", fmt(total - known - canceled)));
      const parts = Object.entries(errors).filter(([key]) => counts[key]).map(([key, label]) => fmt(counts[key]) + " " + label);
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
    for (const name of ["Time between starts · account", "Follow-ups", "Large writes", "Per 100 follow-ups", "Tokens written", "Tokens in large writes"])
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
      note.textContent = (note.textContent + " No cache write details for these follow-ups.").trim();
      return;
    }
    if (cache_context_since > edges[0] && cache_context_since !== cache_health_since)
      note.textContent = (note.textContent + " Cache write details since " + stamp(cache_context_since) + ".").trim();
    cacheTTL(cache_contexts);
    container.append(cacheContextTable(cache_contexts));
  }

  // A missing subagentPromptCacheTtl can be intentional. For short-lived
  // agents, pricier 1h writes can outweigh all savings from longer reuse.
  // Show the gap distribution and evidence of expiry without recommending a TTL.
  function cacheTTL(contexts) {
    const list = byId("statsCacheTTL");
    const table = el("table"), header = table.createTHead().insertRow();
    table.setAttribute("aria-label", "Claude cache writes by session and cache lifetime");
    const columns = ["Session", "Follow-ups", "Tokens written for 5 min", "Tokens written for 1 hour", "1-hour share"];
    for (const name of [...columns, "Starts ≥5 min apart", "Possible expiry¹"])
      header.append(el("th", name));
    const body = table.createTBody();
    list.replaceChildren(table);
    list.hidden = false;
    const summary = [];
    for (const child of [true, false]) {
      const rows = contexts.filter(c => c.child === child);
      const sum = key => rows.reduce((n, r) => n + r[key], 0);
      const n = sum("eligible"), short = sum("short_tokens"), long = sum("long_tokens");
      const name = child ? "Subagent or fork" : "No parent session reported";
      const tr = body.insertRow(), th = el("th", name);
      if (n) summary.push([name, fmt(n), compact.format(short), compact.format(long), observedShare(long, short + long)]);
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
    byId("statsSessionWrites").hidden = !summary.length;
    summaryTable("statsSessionRows", columns, summary);
    list.append(el("small", "Only follow-ups count. A reported parent session indicates a subagent or fork. The 1-hour share counts only tokens with a known cache lifetime."),
      el("small", "¹ A large write on the same account after at least 5 minutes idle may mean the previous 5-minute cache expired. Actual misses and savings are unknown."));
  }

  const beforeSwitch = {
    previous_auth_failure: "Access denied (401 or 403)", previous_rate_limit: "Rate limit (429)",
    previous_upstream_error: "Provider error", previous_weekly_exhausted: "Weekly limit reached",
    previous_five_hour_exhausted: "5-hour limit reached", previous_reserve: "Weekly reserve reached",
    unknown: "No clear signal",
  };

  function cacheContextTable(contexts) {
    const labels = {
      same_account: "Same account · no clear signal", overlap: "Same account · overlapping calls",
      possible_expiry: "Same account · cache may have expired",
    };
    const details = el("div");
    const table = el("table");
    table.setAttribute("aria-label", "Claude cache writes by account change and previous cache lifetime");
    const header = table.createTHead().insertRow();
    for (const name of ["Observation", "Model · session", "Time between starts", "Previous cache lifetime", "Large writes / follow-ups", "Tokens in large writes", "Tokens written for 5 min / 1 hour"])
      header.append(el("th", name));
    const body = table.createTBody();
    let same = 0, total = 0;
    for (const c of contexts) {
      total += c.large_tokens;
      if (["same_account", "overlap", "possible_expiry"].includes(c.evidence)) same += c.large_tokens;
      const tr = body.insertRow();
      const th = el("th", labels[c.evidence] || "Switched · " + (beforeSwitch[c.evidence] || "Unknown"));
      th.scope = "row";
      tr.append(th, el("td", c.model + (c.child ? " · Subagent or fork" : " · No parent reported")),
        el("td", c.idle ? "5 to <60 min" : "Under 5 min"), el("td", c.previous_ttl),
        el("td", fmt(c.large) + " / " + fmt(c.eligible)), el("td", fmt(c.large_tokens)),
        el("td", (c.short_tokens ? fmt(c.short_tokens) : "—") + " / " + (c.long_tokens ? fmt(c.long_tokens) : "—")));
    }
    stackLabels(table, header, body);
    const share = total ? " · " + pct(100 * same / total) + " of tokens in large writes came from follow-ups on the same account" : "";
    details.append(el("h4", "Cache writes and account switches" + share), table,
      el("small", "Previous cache lifetime comes from the last successful call. A switch may coincide with a limit on the previous account or an error during the same request. Neither proves why the account changed."),
      el("small", "The last column counts tokens written on all comparable follow-ups. A dash means the provider reported no positive count."));
    return details;
  }

  function bindings({ bindings, restore_supported }) {
    byId("statsBindings").hidden = !bindings;
    if (!bindings) return;
    const container = byId("statsBindingRows");
    const note = byId("statsBindingNote");
    if (!bindings.length) {
      container.replaceChildren();
      note.textContent = "No account choices saved in the last hour.";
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
    note.textContent = "One saved account per session and model. " + (restore_supported
      ? "Restored counts the choices the proxy recovered since startup."
      : "This proxy does not report which choices it restored.");
  }

  function bindingEvents({ usage, restores, edges, hourly, restore_since, restore_partial }) {
    const show = restores && (usage.length || restores.length);
    byId("statsEvents").hidden = !show;
    if (!show) return;
    byId("statsEventTitle").textContent = "Account restores and switches by " + (hourly ? "hour" : "day");
    const slots = edges.slice(0, -1).map(() => []);
    const legend = byId("statsEventLegend");
    legend.replaceChildren();
    for (const [name, rows, key, color] of [
      [filters.model ? "Restored choices (all models)" : "Restored choices", restores, "restored", "#77d5eb"],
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
    plotBars(byId("statsEventPlot"), slots, fmt, fmt, "No restores or account switches recorded in this period.", true);
    byId("statsEventNote").textContent = !restore_since
      ? (restores.length ? "Restore history may be incomplete." : "Restore history is unavailable.")
      : restore_partial ? "Restore tracking was unavailable for part of this period."
      : restore_since > edges[0] ? "Restores before " + stamp(restore_since) + " may be incomplete." : "";
  }

  const recoveryKinds = ["quota_wait", "retry_success", "five_hour_reading", "reserve_reading"];
  const readingSources = { five_hour_check: "Quota check", five_hour_headers: "Request" };

  function readingHistory(records) {
    const readings = records.filter(r => Object.hasOwn(readingSources, r.kind));
    byId("statsFiveSources").hidden = !readings.length;
    if (!readings.length) return;
    const groups = groupRows(readings, r => JSON.stringify([r.account, r.kind]));
    const rows = Array.from(groups.values(), values => {
      const { account, kind } = values[0];
      const count = key => fmt(values.reduce((sum, r) => sum + (r.detail === key ? r.events : 0), 0));
      return [account, readingSources[kind], ...["measured", "absent", "missing", "partial", "invalid", "stale", "rejected", "failed"].map(count)];
    });
    summaryTable("statsFiveSourceRows",
      ["Account", "Source", "Current", "No window", "Omitted", "Incomplete", "Invalid", "Outdated", "Limit hit", "Failed"],
      rows.sort((a, b) => a[0].localeCompare(b[0]) || a[1].localeCompare(b[1])));
  }

  function fiveHourChecks(records) {
    const checks = records.filter(r => r.kind === "five_hour_reading" && r.account);
    byId("statsFiveChecks").hidden = !checks.length;
    byId("statsFiveCheckRows").replaceChildren();
    if (!checks.length) return;
    const groups = groupRows(checks, r => r.account);
    const rows = Array.from(groups, ([name, values]) => {
      const count = key => fmt(values.reduce((sum, r) => sum + (r.detail === key ? r.events : 0), 0));
      return [name, ...["measured", "absent", "stale", "missing", "invalid", "unknown"].map(count)];
    });
    summaryTable("statsFiveCheckRows", ["Account", "Current", "No window", "Outdated", "Missing field", "Invalid", "Unknown"],
      rows.sort((a, b) => a[0].localeCompare(b[0])));
  }

  function recovery({ routing, cache_context_since, edges }) {
    const records = (routing || []).filter(r => recoveryKinds.includes(r.kind));
    fiveHourChecks(records);
    const section = byId("statsRecovery"), list = byId("statsRecoveryRows");
    section.hidden = !records.length;
    list.replaceChildren();
    if (section.hidden) return;
    const table = el("table"), header = table.createTHead().insertRow();
    for (const name of ["Provider", "Succeeded after waiting", "Succeeded on a backup after waiting", "Successful retries", "5-hour limit unknown", "Reserve reading ≥5 min old or missing"])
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
      const unknown = five - count("five_hour_reading", "measured") - count("five_hour_reading", "absent");
      const name = provider === "claude" ? "Claude" : "Codex";
      const tr = body.insertRow();
      tr.append(el("th", name), el("td", ratio(count("quota_wait", "succeeded"), waits)),
        el("td", ratio(count("quota_wait", "fallback_succeeded"), waits)),
        el("td", fmt(count("retry_success"))), el("td", ratio(unknown, five)),
        el("td", ratio(weekly - count("reserve_reading", "under_5m"), weekly)));
      const parts = [];
      for (const [kind, label, labels] of [
        ["quota_wait", "Other wait outcomes", { failed: "failed", canceled: "canceled", rejected: "rejected", unknown: "unknown" }],
        ["retry_success", "Errors before successful retries", null],
        ["five_hour_reading", "5-hour limits", { measured: "measured", absent: "no window reported",
          stale: "outdated", missing: "missing field", invalid: "invalid", unknown: "unknown" }],
        ["reserve_reading", "Age of weekly reading for reserve checks", { under_5m: "<5 min", "5m_to_1h": "5 min to <1 hour", at_least_1h: "≥1 hour", missing: "missing" }],
      ]) {
        const keys = labels ? Object.keys(labels) : [...new Set(rows.filter(r => r.kind === kind).map(r => r.detail))];
        const details = keys.filter(k => count(kind, k)).map(k => (labels?.[k] || k.replaceAll("_", " ")) + " " + fmt(count(kind, k)));
        if (details.length) parts.push(label + " · " + details.join(", "));
      }
      if (parts.length) list.append(el("small", name + " · " + parts.join(" · ")));
    }
    stackLabels(table, header, body);
    if (filters.model) list.append(el("small", "Waits and quota checks use the requested model. Retries use the model in the response when available. These names can differ."));
    if (cache_context_since > edges[0]) list.append(el("small", "Tracking since " + stamp(cache_context_since) + "."));
  }

  const decisions = { applied: "Used plugin choice", superseded: "Another choice won", unbound: "No account assigned" };
  const routingEvents = {
    evaluation: ["Plugin review", { native: "Left to proxy", suggested: "Recommended top priority", lower_priority: "Recommended lower priority" }],
    outcome: ["Proxy decision", decisions],
    lookup: ["Saved account", { suggested: "Suggested for reuse", missing_quota: "Quota unknown", expired: "Expired", blocked: "Blocked", ineligible: "Unavailable for this request" }],
    return: ["Session resumed", { confirmed: "Restore confirmed", same_account: "Same account", changed: "Different account" }],
    switch: ["Account switch", beforeSwitch],
    failure: ["Provider attempt failed", { authentication: "Access denied", cancelled: "Canceled", rate_limit: "Rate limit",
      policy_refusal: "Claude declined the request", other_client: "Other client error", server: "Server error", timeout: "Timeout", unknown: "Unknown error" }],
    startup_wait: ["Quota check after restart", { verified: "Quota confirmed", interrupted: "Wait interrupted",
      retry: "Asked client to retry", blocked: "Limit confirmed" }],
    reserve_access: ["Reserve access", { "15m": "15 minutes", session: "Single session", week: "Until weekly reset", until: "Until configured time" }],
  };
  function routingLabels(kind, detail) {
    if (kind === "execution") {
      const [decision, result] = detail.split("_");
      if (decisions[decision]) return ["Provider attempt " + result, decisions[decision]];
    }
    const [label, observations] = routingEvents[kind] || [];
    return [label || kind.replaceAll("_", " "), observations?.[detail] || detail.replaceAll("_", " ")];
  }

  function wait(seconds) {
    if (seconds == null) return "—";
    if (seconds > 0 && seconds < 1) return "<1s";
    const s = Math.round(seconds);
    if (s < 60) return fmt(s) + "s";
    return (s >= 3600 ? Math.floor(s / 3600) + "h " : "") + Math.floor(s % 3600 / 60) + "m " + s % 60 + "s";
  }

  const refusalTime = new Intl.DateTimeFormat("en-US", {
    month: "short", day: "numeric", hour: "2-digit", minute: "2-digit", hourCycle: "h23",
  });

  function refusalSummary(prefix, rows) {
    const id = prefix + "RefusalRows";
    byId(prefix + "Refusals").hidden = !rows?.length;
    if (!rows?.length) return byId(id).replaceChildren();
    const time = seconds => {
      const d = new Date(seconds * 1000);
      if (!seconds || !Number.isFinite(d.getTime())) return "—";
      const node = el("time", refusalTime.format(d));
      node.dateTime = d.toISOString();
      node.title = date(d, true);
      return node;
    };
    summaryTable(id, ["Project & issue", "Model", "First declined", "Last declined", "Attempts"],
      rows.map(row => {
        const name = el("span", row.project || "Unassigned");
        if (isProject(row.project_id) && Number.isSafeInteger(row.issue) && row.issue > 0) {
          if (/^[a-z0-9_][a-z0-9_.-]{0,99}\/[a-z0-9_][a-z0-9_.-]{0,99}$/.test(row.github_repo))
            name.append(issueLink(row.github_repo, row.issue));
          else name.textContent += " #" + row.issue;
        }
        return [name, modelLabel(row.model), time(row.first_at), time(row.last_at),
          el("strong", fmt(row.attempts), "metric-warn")];
      }));
  }

  function retrySummary({ retries = [], endings = [] } = {}) {
    byId("statsRetries").hidden = !retries.length;
    if (!retries.length) return;
    const names = {prompt: "Prompts", request: "Requests", worker: "Worker sessions"};
    const rows = retries.filter(r => r.jobs);
    byId("statsRetryRows").hidden = !rows.length;
    if (rows.length) summaryTable("statsRetryRows",
      ["Model", "Matched by", "429s", "Affected", "Resumed", "Retry-After", "To success", "Failed", "Canceled", "Unresolved"],
      rows.map(r => [modelLabel(r.model), names[r.kind], fmt(r.responses), fmt(r.jobs), fmt(r.resumed),
        wait(r.median_hint_seconds), wait(r.median_wait_seconds), fmt(r.failed), fmt(r.canceled),
        fmt(r.jobs - r.resumed - r.failed - r.canceled)]));
    const missing = retries.filter(r => !r.jobs).reduce((sum, r) => sum + r.responses, 0);
    byId("statsRetryNote").textContent = [missing ? fmt(missing) + " responses without a matching ID" : "",
      rows.some(r => r.kind === "worker") ? "Worker activity alone cannot confirm a prompt retry" : ""].filter(Boolean).join(" · ");
    byId("statsFinishedWorkers").textContent = endings.map(e => modelLabel(e.model) + " workers after a 429 · " +
      fmt(e.completed) + " completed · " + fmt(e.quota_aborted) + " stopped by quota · " +
      fmt(e.other_aborted) + " stopped for other reasons").join(" / ");
  }

  function warningSummary({ warnings = [] } = {}) {
    byId("statsWarnings").hidden = !warnings.length;
    if (!warnings.length) return;
    const error = (seconds, samples) => seconds == null || !samples ? "—" : elapsed(seconds) + " (n=" + fmt(samples) + ")";
    const startError = w => (w.median_first_error_seconds == null ? "" : elapsed(w.median_first_error_seconds) + " → ") +
      error(w.median_start_error_seconds, w.start_samples);
    summaryTable("statsWarningRows",
      ["Model", "Warned", "Missed", "Unclear incidents", "Lead time", "Start error", "End error", "False alarms", "Unverified warnings"],
      warnings.map(w => [modelLabel(w.model), fmt(w.warned), fmt(w.missed), fmt(w.unclear), elapsed(w.median_lead_seconds),
        startError(w), error(w.median_end_error_seconds, w.end_samples),
        fmt(w.false_alarms), fmt(w.unverified)]));
    byId("statsUnclearEnds").textContent = warnings.filter(w => w.unknown_ends || w.weekly_only)
      .map(w => [modelLabel(w.model), w.weekly_only && ("Only weekly quota or reserve errors in " + fmt(w.weekly_only) + " of " + fmt(w.incidents)),
        w.unknown_ends && ("Recovery time unknown for " + fmt(w.unknown_ends) + " of " + fmt(w.incidents))].filter(Boolean).join(" · ")).join(" / ");
  }

  function pacingSummary({ pacing, routing }, live) {
    retrySummary(pacing);
    warningSummary(pacing);
    const checks = pacing?.checks || [], workers = pacing?.workers || [];
    const hints = (routing || []).filter(r => r.kind === "pacing_hint");
    const count = key => hints.reduce((n, r) => n + (r.detail === key ? r.events : 0), 0);
    const generated = count("generated"), confirmed = count("confirmed"), canceled = count("canceled");
    const failed = live?.data.pacing_error && !filters.account && filters.provider !== "codex";
    const current = pacing?.current;
    byId("statsPacing").hidden = !checks.length && !workers.length && !generated && !failed && !current;
    byId("statsPacingDetails").hidden = !checks.length && !workers.length;
    const mode = w => w.mode === "active" ? "Active" : "Simulation";
    const group = w => modelLabel(w.model) + " · " + w.queue + " · " + mode(w);
    byId("statsPacingMode").textContent = failed ? "Recording incomplete" :
      current ? group(current) + " · " + fmt(current.open) + " open · " + fmt(current.waiting) + " waiting now" :
      workers.length ? "" : "No coordinator reports";
    byId("statsWorkerRows").hidden = byId("statsPacingWaits").hidden = !workers.length;
    if (workers.length) {
      summaryTable("statsWorkerRows", ["Queue", "Delayed", "Median wait", "Started", "Completed", "Stopped by quota", "Other stops"],
        workers.map(w => [group(w), w.mode === "active" ? fmt(w.deferred) : fmt(w.would_defer) + " predicted",
          wait(w.median_seconds), fmt(w.started), fmt(w.completed), fmt(w.quota_aborted), fmt(w.other_aborted)]));
      summaryTable("statsPacingWaits", ["Queue", "Started after waiting", "Total wait", "Median", "95th percentile"],
        workers.map(w => [group(w), fmt(w.delayed), wait(w.wait_seconds), wait(w.median_seconds), wait(w.p95_seconds)]));
    }
    const sum = key => checks.reduce((n, c) => n + c[key], 0);
    const covered = sum("total") - sum("uncertain");
    byId("statsPacingNote").textContent = checks.length ? fmt(covered) + " of " + fmt(sum("total")) +
      " model checks conclusive" + (covered ? " · " + fmt(sum("reduce")) + " recommended fewer starts · " +
      fmt(sum("hold")) + " found no available account" : "") : "";
    byId("statsHintNote").textContent = generated ? "Proxy retry hints (429) · " + fmt(confirmed) +
      " confirmed · " + fmt(canceled) + " canceled · " + fmt(Math.max(0, generated - confirmed - canceled)) + " unknown" : "";
    byId("statsPacingChecks").hidden = !checks.length;
    if (checks.length) summaryTable("statsPacingChecks", ["Model", "Checks", "Reduce starts", "All blocked", "Inconclusive"],
      checks.map(c => [modelTag(c.model), fmt(c.total), fmt(c.reduce), fmt(c.hold), fmt(c.uncertain)]));
  }

  function resumeSummary({ cache_resumptions: rows }) {
    byId("statsResumptions").hidden = byId("statsResumeDetails").hidden = !rows?.length;
    if (!rows?.length) return;
    const gaps = { under_5m: "Under 5 min", "5m_to_1h": "5 to <60 min", "1h_to_150m": "1h to <2h 30m",
      "150m_to_3h": "2h 30m to <3h", "3h_to_5h": "3h to <5h", "5h_to_7h": "5h to <7h", unknown: "No comparison" };
    const labels = { same: "Same", switched: "Changed", unknown: "—" };
    const totals = [], details = [];
    for (const [gap, label] of Object.entries(gaps)) {
      const subset = rows.filter(r => r.gap === gap);
      if (!subset.length) continue;
      const sum = key => subset.reduce((n, r) => n + r[key], 0);
      const switches = subset.reduce((n, r) => n + (r.account_change === "switched" ? r.requests : 0), 0);
      totals.push([label, fmt(sum("requests")), gap === "unknown" ? "—" : fmt(switches),
        observedShare(sum("large"), sum("requests")), compact.format(sum("read_tokens")), compact.format(sum("written_tokens"))]);
      for (const r of subset) details.push([label, labels[r.account_change], r.previous_ttl, fmt(r.requests),
        fmt(r.large), fmt(r.read_tokens), fmt(r.written_tokens)]);
    }
    summaryTable("statsResumeRows", ["Interval", "Requests", "Switches", "Large writes", "Tokens read", "Tokens written"], totals);
    summaryTable("statsResumeDetailRows", ["Interval", "Account", "Previous lifetime", "Requests", "Large writes", "Tokens read", "Tokens written"], details);
  }

  function completedCounts(records) {
    const counts = Object.create(null);
    for (const r of records) {
      if (r.kind === "request_outcome") counts[r.detail] = (counts[r.detail] || 0) + r.events;
    }
    return counts;
  }

  let selectedWindow = 0;
  function routingPeriods() {
    const windows = report.restart_windows || [];
    byId("statsRestart").hidden = !windows.length;
    const control = byId("statsRestartPeriods");
    const active = windows.find(w => w.start === selectedWindow);
    selectedWindow = active?.start || 0;
    control.replaceChildren();
    if (windows.length) {
      byId("statsRestartTime").textContent = "Proxy restarted " + date(report.host_started * 1000, true) + " · Requests & switches";
      for (const [index, start] of [0, ...windows.map(w => w.start)].entries()) {
        const label = start ? stamp(start).slice(11) + "–" + stamp(start + 300).slice(11) : "Selected dates";
        const button = el("button", label);
        button.setAttribute("aria-pressed", String(start === selectedWindow));
        button.onclick = () => {
          selectedWindow = start;
          routingPeriods();
          control.children[index].focus();
        };
        control.append(button);
      }
    }
    const records = (active || report).routing || [];
    const sum = active || report.sum;
    switchHistory(records, sum);
    const totals = outcomeTotals(completedCounts(records));
    const waits = records.filter(r => r.kind === "startup_wait");
    byId("statsResults").hidden = !totals.total && !waits.length;
    if (byId("statsResults").hidden) return;
    const startup = byId("statsStartupWaits");
    startup.hidden = !waits.length;
    startup.textContent = Object.entries(routingEvents.startup_wait[1]).flatMap(([key, label]) => {
      const n = waits.reduce((sum, r) => sum + (r.detail === key ? r.events : 0), 0);
      return n ? [label + " · " + fmt(n)] : [];
    }).join(" / ");
    const notes = [];
    if (active) {
      if (active.start < report.host_started) notes.push("Includes time before restart");
      if (statisticsCoverage([active.start, active.start + 300], report.coverage || [], Math.floor(Date.now() / 1000))[0] !== "full")
        notes.push("Partial recording");
    } else notes.push(byId("statsRequestNote").textContent);
    routingResults(totals, notes.join(" · "), sum, records);
  }

  function routingResults(totals, note, sum, records) {
    const { succeeded, failed, canceled, unknown, recovered } = totals;
    const { switches, continuations } = sum;
    byId("statsResultNote").textContent = [unknown ? fmt(unknown) + " results unknown" : "", note].filter(Boolean).join(" · ");
    metrics("statsResultHead", [
      ["Succeeded", totals.total ? fmt(succeeded) : "—", recovered ? fmt(recovered) + " after a quota block" : "", succeeded ? "metric-good" : ""],
      ["Failed", totals.total ? fmt(failed) : "—", "After all attempts", failed ? "metric-bad" : ""],
      ["Canceled", totals.total ? fmt(canceled) : "—", "Counted separately"],
      ["Account switches", continuations ? fmt(switches) : "—", fmt(continuations) + " session follow-ups", switches ? "metric-warn" : ""],
    ]);

    // Historical recoveries identify the serving account only. Never infer
    // which account was skipped from a nearby switch or a quota reading.
    const list = byId("statsRecoveries");
    list.hidden = !recovered;
    list.replaceChildren();
    if (!recovered) return;
    const reasons = { quota_unknown_503: "Quota unknown", weekly_exhausted_429: "Weekly limit",
      weekly_reserve_429: "Weekly reserve", five_hour_429: "5-hour limit" };
    const rows = [];
    for (const [account, events] of groupRows(records, r => r.account)) {
      let missing = completedCounts(events).succeeded_after_gate || 0;
      const causes = groupRows(events.filter(r => r.kind === "quota_recovery"), r => JSON.stringify([r.previous, r.detail]));
      for (const group of causes.values()) {
        const n = group.reduce((sum, r) => sum + r.events, 0);
        const { previous, detail } = group[0];
        rows.push([previous || "Unknown", reasons[detail] || "Unknown", account, fmt(n)]);
        missing -= n;
      }
      if (missing > 0) rows.push(["Unknown", "Not recorded", account, fmt(missing)]);
    }
    summaryTable("statsRecoveries", ["First account skipped", "Reason", "Served by", "Succeeded"], rows);
  }

  function switchHistory(records, sum) {
    const switches = records.filter(r => r.kind === "switch" || r.kind === "switch_cache");
    const pairs = groupRows(switches, r => JSON.stringify([r.provider, r.previous, r.account]));
    const rows = [];
    for (const events of pairs.values()) {
      const { previous, account } = events[0];
      let count = 0, measured = 0, large = 0;
      for (const r of events) {
        if (r.kind === "switch") count += r.events;
        else {
          measured += r.events;
          large += r.detail === "large" ? r.events : r.large || 0;
        }
      }
      if (count) rows.push({ previous, account, count, measured, large });
    }
    byId("statsSwitches").hidden = !sum.continuations && !rows.length;
    const list = byId("statsSwitchRows");
    list.replaceChildren();
    list.hidden = !rows.length;
    byId("statsSwitchNote").textContent = !rows.length
      ? sum.switches ? "Account pairs unavailable for this period" : "No switches in " + fmt(sum.continuations) + " session follow-ups"
      : "Between successful requests in the same session";
    if (!rows.length) return;
    summaryTable("statsSwitchRows", ["Previous account → Next account", "Switches", "Rewrote ≥50% of input to cache"],
      rows.sort((a, b) => b.count - a.count).map(({ previous, account, count, measured, large }) =>
        [previous + " → " + account, fmt(count), measured ? fmt(large) + " of " + fmt(measured) + (measured < count ? " measured" : "") : "—"]));
  }

  function routing({ routing, routing_since, outcome_coverage, edges }) {
    routingPeriods();
    readingHistory(routing || []);
    routing = routing?.filter(r => !recoveryKinds.includes(r.kind) && !Object.hasOwn(readingSources, r.kind) &&
      !["reset_comparison", "reset_excluded", "request_outcome", "pacing_hint", "failover", "switch_cache", "quota_recovery"].includes(r.kind));
    byId("statsRouting").hidden = !routing?.length;
    byId("statsRoutingSummary").hidden = true;
    if (!routing?.length) return;
    const count = (kind, detail) => routing.reduce((n, r) =>
      n + (r.kind === kind && (!detail || detail === r.detail) ? r.events : 0), 0);
    const evaluated = count("evaluation");
    const suggested = evaluated - count("evaluation", "native");
    const results = count("outcome");
    if (evaluated || results) {
      const applied = count("outcome", "applied");
      byId("statsRoutingSummary").hidden = false;
      byId("statsReportCoverage").textContent = outcome_coverage === "unavailable" ? "No proxy reports" :
        outcome_coverage === "partial" ? "Partial proxy reports" : "Reported by the proxy";
      metrics("statsRoutingHead", [
        ["Decisions reviewed", fmt(evaluated)], ["Plugin recommendations", fmt(suggested)],
        ["Proxy reports", outcome_coverage === "unavailable" ? "—" : fmt(results)],
        ["Used plugin choice", observedShare(applied, results), results ? fmt(applied) + " of " + fmt(results) + " reports" : "",
          results ? failureTone(results - applied, results) : ""],
      ]);
      byId("statsApplied").hidden = !results;
      byId("statsApplied").replaceChildren(bar([[applied, "var(--green)"], [results - applied, "var(--amber)"]], results));
    }
    const summary = [];
    if (evaluated) summary.push(fmt(evaluated) + " decisions reviewed", fmt(suggested) + " plugin recommendations");
    if (results) summary.push("Proxy used the plugin choice in " + fmt(count("outcome", "applied")) + " of " + fmt(results) + " reports");
    if (count("return")) summary.push(fmt(count("return") - count("return", "changed")) + " of " + fmt(count("return")) + " session returns used the same account");
    if (count("switch")) summary.push(fmt(count("switch")) + " account switches");
    if (count("failure")) summary.push(fmt(count("failure")) + " failed provider attempts");
    byId("statsRouteSummary").textContent = summary.join(" · ");
    const table = el("table");
    const header = table.createTHead().insertRow();
    for (const name of ["Event", "Observation", "Provider", "Previous account", "Account", "Model", "Count"])
      header.append(el("th", name));
    const body = table.createTBody();
    for (const r of routing) {
      const tr = body.insertRow();
      for (const v of [...routingLabels(r.kind, r.detail), r.provider, r.previous, r.account, r.model, fmt(r.events)])
        tr.append(el("td", v || "—"));
    }
    byId("statsRouteRows").replaceChildren(table);
    const note = routing_since > edges[0] ? "Tracking since " + stamp(routing_since) + ". " : "";
    const coverage = outcome_coverage === "unavailable"
      ? "The proxy could not report its decisions during this period."
      : (outcome_coverage === "partial" ? "The proxy could report decisions for only part of this period. " : "") +
        "Proxy reports can arrive late or be missing.";
    byId("statsRouteNote").textContent = note + coverage + " Switches count changes between successful calls in a session. Switching back counts again. A prior limit or error does not prove why the account changed.";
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
      if (changed + count("same")) info.push(fmt(changed) + " of " + fmt(changed + count("same")) + " plugin recommendations would change");
      if (deferred + count("native_same")) info.push("When the proxy decides, " + fmt(deferred) + " of " +
        fmt(deferred + count("native_same")) + " would differ from the highest-priority account");
      if (count("tie")) info.push(fmt(count("tie")) + " priority ties excluded");
      // Both counters started with the same history writer in v0.6.0-pre1.
      const since = cache_health_since > edges[0] ? "Tracking since " + stamp(cache_health_since) + ". " : "";
      const empty = cache_health_since ? "No decisions qualified for comparison." :
        "Comparisons were unavailable for this period.";
      list.append(el("small", since + (info.join(" · ") || empty)));
      if (exclusions.length) {
        const reasons = {
          none_available: "no account available", only_one: "only one account available", missing_reset: "weekly reset unknown",
          short_runway: "under 60 min of quota left", five_hour_unknown: "5-hour limit unknown", weekly_stale: "outdated weekly reading",
          missing_pace: "too little usage history",
        };
        list.append(el("small", "Skipped · " + exclusions.map(r => fmt(r.events) + " " +
          (reasons[r.detail] || r.detail.replaceAll("_", " "))).join(" · ")));
        list.append(el("small", "One reason per skipped decision. The proxy excludes accounts that cannot serve the model and skips the plugin when only one choice remains."));
      }
      const alt = plan?.reset_first;
      if (!alt) {
        list.append(el("small", "7-day simulation unavailable."));
        continue;
      }
      const table = el("table");
      const header = table.createTHead().insertRow();
      for (const name of ["Next 7 days · simulated", "Quota left at reset", "Quota shortfall", "Time without quota"])
        header.append(el("th", name));
      const body = table.createTBody();
      const seconds = plan.gaps.reduce((s, g) => s + (Date.parse(g.end) - Date.parse(g.start)) / 1000, 0);
      const points = n => (n > 0 && n < 0.01 ? "<0.01" : fmt(n)) + " pts";
      for (const [label, scenario, duration] of [["Highest priority first", plan, seconds], ["Earliest reset first", alt, alt.gap_seconds]]) {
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
    const gaps = metric("Time without weekly quota"), first = metric("Weekly quota first runs out");
    const pace = metric("Usage the plans can support"), reduction = metric("Usage cut needed");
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

  function planCard(title, note) {
    const card = el("section", undefined, "statsChart");
    const header = el("div", undefined, "statsHeading");
    header.append(el("h3", title), el("span", note));
    card.append(header);
    byId("statsCapacity").append(card);
    return card;
  }

  function spanLabel(start, end, includeDate = false) {
    const a = date(start), b = date(end);
    return (includeDate ? a : a.slice(11)) + "–" + (a.slice(0, 10) === b.slice(0, 10) ? b.slice(11) : b);
  }

  function shortPlans(pool, accounts, valid, now) {
    const outlook = valid && currentOutlook(pool, accounts, now);
    const start = Date.parse(outlook?.at);
    const horizon = start + 300 * minute;
    const card = planCard("Next 5 hours at current usage", !outlook ? "Claude" :
      "Claude · " + spanLabel(start, horizon, true));
    const option = outlook?.options;
    const calibration = pool?.team_calibration;
    const capacity = option?.team_weight ?? calibration?.weight;
    const footer = el("div", undefined, "statsPlanFoot");
    if (option) footer.append(el("small", "Includes existing reserves · New plans start full"));
    if (capacity > 0) {
      const basis = calibration?.applied ? "Measured" : "Assumed";
      const weight = el("small", basis + " 5h capacity · Team 5x ≈ " + pct(100 * capacity / 20) + " of Max 20x");
      if (calibration?.at) {
        weight.textContent += " · " + fmt(calibration.team_windows) + " Team / " + fmt(calibration.max_windows) + " Max windows";
        weight.title = "Last 14 days · At least 3 consistent windows per plan required";
      }
      footer.append(weight);
    }
    const gaps = option?.gaps ?? outlook?.gaps ?? [];
    const duration = g => Date.parse(g.end) - Date.parse(g.start);
    const gapText = g => {
      const current = Date.parse(g.start) <= now && now < Date.parse(g.end);
      if (Date.parse(g.end) >= horizon)
        return (current ? "Now" : date(g.start).slice(11)) + " through at least " + date(horizon).slice(11);
      if (current) return "Now until " + date(g.end).slice(11);
      return duration(g) < minute ? "under 1 min near " + date(g.start).slice(11) : spanLabel(g.start, g.end);
    };
    if (gaps.length) {
      const row = el("div", undefined, "statsGaps");
      row.append(el("span", "Expected downtime · " + gaps.map(gapText).join(" · "), "preliminary"));
      const resets = accounts.map(a => [a, outlook.blocks?.[a.forecast?.pool_key]?.end])
        .filter(([, end]) => end && Date.parse(end) > now)
        .sort((a, b) => Date.parse(a[1]) - Date.parse(b[1]));
      if (resets.length) row.append(el("small", resets.map(([a, end]) =>
        label(a) + " resets at " + date(end).slice(11)).join(" · ")));
      card.append(row);
    }
    if (!option) {
      const missing = accounts.filter(a => a.forecast?.pool_key && outlook?.missing_keys?.includes(a.forecast.pool_key)).map(label);
      const possible = outlook?.possible_gaps;
      const fallback = !outlook ? "Waiting for updated quotas" : outlook.unknown ? "Some 5h balances are missing" :
        !(outlook.rate > 0) ? "Not enough recent usage data" : "No estimate available";
      if (possible?.length) {
        const condition = missing.length ? "If " + missing.join(", ") + (missing.length === 1 ? " is" : " are") + " unavailable" :
          "If the accounts with missing data are unavailable";
        card.append(el("p", condition + " · Possible downtime " + possible.map(gapText).join(" · "), "metric-warn"));
      }
      const reason = missing.length ? "Waiting for a 5h quota update" + (possible?.length ? "" : " for " + missing.join(", ")) : fallback;
      card.append(el("small", reason + " · Cannot estimate how many plans to add"));
      if (capacity > 0) card.append(footer);
      return;
    }
    const row = el("div", undefined, "statsSolution"), plans = el("div");
    const additional = n => n < 0 ? ">64" : "+" + fmt(n);
    if (gaps.length) {
      plans.append(el("small", "Extra plans to cover this demand"),
        el("strong", additional(option.extra_max) + " Max 20x", "metric-warn"),
        el("span", " or ≈" + additional(option.extra_team) + " Team 5x"));
    } else plans.append(el("strong", "No extra plans needed"), el("span", "No downtime expected"));
    row.append(plans);
    if (option.gap_free_factor >= .01 && option.gap_free_factor < 1 && option.reduce_until &&
        !gaps.some(g => Date.parse(g.start) <= now && now < Date.parse(g.end))) {
      const cut = Math.ceil(100 * (1 - option.gap_free_factor) - 1e-8);
      const reduction = el("div");
      reduction.append(el("small", "With existing plans · until " + date(option.reduce_until).slice(11)),
        el("b", "Reduce usage by " + pct(cut)), el("small", " to ~" + pct(Math.floor(option.gap_free_factor * 1000) / 10) + " of current usage"));
      row.append(reduction);
    }
    card.append(row, footer);
  }

  function weeklyPlans(plans, projection, provider) {
    const note = provider === "claude" ? "Claude pool" : "Codex pool";
    const card = planCard("Weekly quota · next 7 days", note + (projection ?
      " · " + date(projection.start).slice(0, 10) + " – " + date(projection.end).slice(0, 10) + " · after reserves" : ""));
    if (!projection) {
      card.append(el("small", "Weekly forecast unavailable"));
      return;
    }
    const grid = el("div", undefined, "statsScenarios");
    card.append(grid);
    for (const [key, scenario, days, schedule] of [
      ["daily", projection, "7 days", "Mon–Sun"], ["workweek", projection.workweek, "5 days", "Mon–Fri"],
    ]) {
      const item = el("div"), header = el("div", undefined, "statsSchedule");
      header.append(el("b", days), el("small", " · " + schedule),
        el("span", key === "daily" ? "Daily use" : "Weekends off"));
      item.append(header);
      grid.append(item);
      const tiers = plans.filter(t => t[key]);
      if (!tiers.length) {
        item.append(el("small", "No estimate available"));
        continue;
      }
      const row = el("div", undefined, "statsWeekCost");
      const extra = tiers.map(t => "+" + fmt(t[key].extra) + " " + planLabel(t.name, t.weight));
      const demand = tiers[0][key].extra;
      row.append(el("strong", demand ? extra.join(" or ") : "No extra plans needed", demand ? "metric-warn" : ""));
      const factor = scenario?.gap_free_factor;
      if (Number.isFinite(factor) && factor >= 0) {
        const pace = el("small", "Can support ");
        pace.append(el("b", (factor > 0 && factor < .01 ? "<0.01" : fmt(factor)) + "× current usage"));
        row.append(pace);
      }
      item.append(row);
      if (scenario?.gaps?.length)
        item.append(el("small", "Without weekly quota · " + spanLabel(scenario.gaps[0].start, scenario.gaps[0].end, true), "metric-warn"));
      item.append(el("small", "How much of the week one plan covers"));
      for (const t of tiers)
        item.append(comparison(planLabel(t.name, t.weight), t[key].hours / 168, t.name === "Team" ? "var(--green)" : "#b5a4ec"));
    }
  }

  function planLifetime({ plan_lifetimes = [], filters, accounts }, live) {
    const measured = [];
    byId("statsCapacity").replaceChildren();
    const section = byId("statsPlans");
    const list = byId("statsPlanRows");
    const basis = byId("statsPlanBasis");
    basis.hidden = true;
    list.replaceChildren();
    const hours = n => n < 0.1 ? "<0.1 h" : n.toFixed(1) + " h";
    for (const provider of ["claude", "codex"]) {
      if (filters.provider && filters.provider !== provider ||
          filters.account && accounts?.[filters.account] !== provider) continue;
      const members = live?.accounts.filter(a => a.provider === provider) ?? [];
      const now = Date.now(), raw = live?.data.capacity?.[provider];
      const { plans, projection } = statisticsPlans(
        plan_lifetimes.filter(r => r.provider === provider), members, raw, now);
      const pool = live?.data.forecast?.providers?.[provider];
      if (provider === "claude" && pool) shortPlans(pool, members, !raw || projection, now);
      if (!plans.length) continue;
      weeklyPlans(plans, projection, provider);
      const header = el("div", undefined, "planHeading");
      header.append(el("strong", provider === "claude" ? "Claude" : "Codex"));
      if (projection) {
        basis.hidden = false;
        header.append(el("small", date(projection.start) + " → " + date(projection.end)));
      } else header.append(el("small", "Weekly forecast unavailable"));
      const table = el("table");
      const head = table.createTHead();
      const labels = head.insertRow(), metrics = head.insertRow();
      for (const name of ["Plan", "Time to run out"]) {
        const label = el("th", name);
        label.rowSpan = 2;
        labels.append(label);
      }
      for (const [days, schedule] of [["5 days", "Mon–Fri"], ["7 days", "Mon–Sun"]]) {
        const label = el("th", days, "planSchedule");
        label.colSpan = 2;
        label.append(el("small", schedule));
        labels.append(label);
        metrics.append(el("th", "One plan lasts"), el("th", "Extra plans"));
      }
      const body = table.createTBody();
      for (const t of plans) {
        const tr = body.insertRow();
        const name = planLabel(t.name, t.weight);
        const observed = t.windows ? hours(t.seconds / t.windows / 3600) : "—";
        if (t.windows) {
          const samples = el("span", fmt(t.windows));
          if (t.windows < 3) samples.append(el("span", "Preliminary", "preliminary"));
          measured.push([name, samples, observed]);
        }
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
        list.append(el("small", "No complete measurements of time to run out for these dates and accounts."));
    }
    section.hidden = !list.children.length;
    byId("statsMeasured").hidden = !measured.length;
    byId("statsMeasuredDates").textContent = byId("statsDates").textContent;
    summaryTable("statsMeasuredRows", ["Plan", "Weeks measured", "Avg. time to run out"], measured);
  }

  function planValue({ plan_equivalents, filters, accounts }, live) {
    byId("statsValue").hidden = true;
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
      (tiers.some(t => t.n) ? "Estimated API cost for a full weekly allowance." : "No weeks with enough data yet.");
    if (!tiers.length) return;
    byId("statsValue").hidden = false;
    summaryTable("statsValueRows", ["Plan", "Weeks measured", "Est. cost at API rates", "Estimate"],
      tiers.map(t => [t.name, fmt(t.n), t.n ? amount(t.median) : "—",
        !t.n ? "Not enough data yet" : t.n < 3 ? el("span", "Preliminary", "preliminary") : "Median"]));
    const table = el("table");
    table.setAttribute("aria-labelledby", "statsEquivalentTitle");
    const header = table.createTHead().insertRow();
    for (const name of ["Plan", "Weeks measured", "Median / week", "Range", "Model mix by API cost"]) header.append(el("th", name));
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
    if (v === 0) return "0% (live forecast only)";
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
      s.hours + "h " + mae(s) + " pts (n=" + fmt(s.samples) + (s.coverage === 0 ? " · live forecast only" : "") + ")");
    item.append(el("small", lines.length ? "Average forecast error · live → test · " + lines.join("   /   ") :
      "Waiting for both forecasts to cover the same period."));
    if (!scores.length) return;
    const table = el("table");
    table.setAttribute("aria-label", provider + " paired forecast errors in pool percentage points");
    const header = table.createTHead().insertRow();
    for (const name of [provider, "Ahead", "Comparisons", "Test share", "Avg. error · live → test", "Signed difference · live → test", "Forecast starts"])
      header.append(el("th", name));
    const body = table.createTBody();
    for (const [period, label] of [["all", "All"], ["weekday", "Weekdays"], ["weekend", "Weekends"]]) {
      const rows = scores.filter(s => s.period === period);
      if (!rows.length) {
        const empty = el("td", "No matching forecasts");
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

  function elapsed(seconds) {
    if (seconds == null) return "—";
    if (seconds === 0) return "0m";
    if (seconds < 60) return "<1m";
    const minutes = Math.round(seconds / 60);
    return minutes < 60 ? minutes + "m" : Math.floor(minutes / 60) + "h" + (minutes % 60 ? " " + minutes % 60 + "m" : "");
  }

  function outageAccuracy(item, score) {
    const details = el("div"), summary = el("h4", "When weekly quota ran out · ");
    details.id = "outage-" + score.provider;
    const n = score.warned + score.missed;
    if (score.warned)
      summary.append(el("span", elapsed(score.mae_seconds) + " mean timing error · " + elapsed(score.lead_seconds) + " mean warning · "));
    if (n || score.false_alarms) {
      summary.append(el("span", fmt(score.warned) + " of " + fmt(n) + " warned", n && !score.missed ? "metric-good" : ""),
        el("span", " · " + fmt(score.missed) + " missed", score.missed ? "metric-bad" : ""),
        el("span", " · " + fmt(score.false_alarms) + (score.false_alarms === 1 ? " false alarm" : " false alarms"), score.false_alarms ? "metric-warn" : ""));
    } else summary.append(el("span", "No weekly outage or complete warning period to check yet"));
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
        el("small", "Last weekly forecast " + latest + (sample.empty_at ? " · projected limit " + stamp(sample.empty_at) : "") +
          (covered ? " · 24h test share " + adaptiveShare(sample.adaptive_coverage) : "")));
      const pairs = (adaptive_scores || []).filter(r => r.provider === sample.provider && r.samples > 0);
      if (covered || pairs.length) adaptiveComparison(item, provider, pairs);
      if (outages.has(sample.provider)) outageAccuracy(item, outages.get(sample.provider));
      outages.delete(sample.provider);
      list.append(item);
    }
    for (const score of outages.values()) {
      if (!score.recent?.length) continue;
      const item = el("div");
      item.append(el("strong", score.provider === "claude" ? "Claude" : "Codex"));
      outageAccuracy(item, score);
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
      grid.append(el("p", "Provider attempts matching the filters"),
        el("span", "Session tracking " + fmt(sum.tracked) + " / " + fmt(sum.attempts - sum.failed) + " successes"),
        el("span", "Missing token details " + fmt(sum.missing)),
        el("span", "5m / 1h cache reports " + fmt(sum.shortReported) + " / " + fmt(sum.longReported)));
    }
    if (run_missing_ids != null && report.coverage?.length) grid.append(el("p", "Data quality across all accounts"),
      el("span", "Dropped " + fmt(run_dropped)), el("span", "Duplicates skipped " + fmt(run_duplicates)),
      el("span", "Missing execution IDs " + fmt(run_missing_ids)));
    byId("statsQuality").hidden = !grid.children.length;
  }

  function options({ accounts = {}, models = [] }) {
    choices = { accounts, models };
    const projects = provider === "projects";
    const fields = [
      ["provider", "All providers", Object.values(accounts)],
      ["account", "All accounts", Object.keys(accounts).filter(a => !filters.provider || accounts[a] === filters.provider)],
      ["model", "All models", models],
    ];
    for (const [field, label, values] of fields) {
      const node = filterNode(field);
      if (projects && field === "provider") {
        const claude = el("option", "Claude");
        claude.value = "claude";
        node.replaceChildren(claude);
        node.title = "Project usage is available for Claude Code only";
        continue;
      }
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
    for (const id of ["statsUsage", "statsTotals", "statsAttempts", "statsCacheSummary", "statsHeat", "statsCacheHealth"])
      byId(id).hidden = !usage.length;
    byId("statsSessionWrites").hidden = true;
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
      cacheSummary(report);
      attempts(report);
      heatmap();
    }
    bindings(report);
    bindingEvents(report);
    recovery(report);
    routing(report);
    refusalSummary("stats", report.refusals);
    pacingSummary(report, live);
    resumeSummary(report);
    planLifetime(report, live);
    planValue(report, live);
    byId("statsNoRouting").hidden = !!usage.length || !byId("statsRoutingSummary").hidden ||
      !byId("statsResults").hidden || !byId("statsSwitches").hidden || !byId("statsFiveSources").hidden ||
      !byId("statsPacing").hidden || !byId("statsFiveChecks").hidden || !byId("statsRetries").hidden ||
      !byId("statsWarnings").hidden || !byId("statsRefusals").hidden;
    byId("statsNoPlans").hidden = !!byId("statsCapacity").children.length || !byId("statsMeasured").hidden || !byId("statsValue").hidden;
    updateDetailsButton();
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
    if (usage.length) notes.push("The 95th percentile needs 20 measurements. Provider attempts include retries.");
    if (filters.model) notes.push("Quotas and saved session accounts include all models.");
    if (filters.model || filters.account) notes.push("Forecast accuracy covers all accounts for this provider. Routing includes only account choices that match your filters.");
    if (report.quota.length || report.five_hour?.length) notes.push("Bars show the last quota reading per " + (report.hourly ? "hour" : "day") + ". Gaps have no reading.");
    byId("statsFootnote").textContent = notes.join(" ");
  }

  function close(leaving = true) {
    const dialog = byId("more-" + section);
    if (dialog.open) dialog.close();
    pending?.abort();
    pending = null;
    report = null;
    byId("statsExport").disabled = true;
    byId("statsContent").hidden = true;
    byId("projectsContent").hidden = true;
    refusalSummary("stats", []);
    refusalSummary("project", []);
    if (leaving && savedFilters) {
      Object.assign(filters, savedFilters);
      savedFilters = undefined;
      for (const id of ["projectRows", "progressProjects", "progressRows", "progressGroups", "epicSizeRows", "progressDurations"])
        byId(id).replaceChildren();
      byId("projectName").textContent = "";
    }
    byId("statisticsPanel").removeAttribute("aria-busy");
  }

  async function refresh() {
    if (!reportTab() || !key) return;
    const projects = provider === "projects";
    if (projects && !savedFilters) {
      savedFilters = { ...filters };
      if (filters.provider === "codex" || choices.accounts[filters.account] === "codex" || filters.model.startsWith("gpt-"))
        filters.account = filters.model = "";
      filters.provider = "claude";
    }
    byId("statsTitle").textContent = projects ? "Projects" : "Statistics";
    projectHeading();
    byId("statsProvider").disabled = byId("statsExport").hidden = byId("statsTabs").hidden = projects;
    if (!report) options(choices);
    pending?.abort();
    const now = new Date();
    const earliest = new Date(now);
    earliest.setDate(now.getDate() - 89);
    const from = byId("statsFrom"), through = byId("statsThrough");
    from.min = through.min = localDay(earliest);
    from.max = through.max = localDay(now);
    const edges = statisticsEdges(range, now, from.value, through.value);
    if (range !== "custom") {
      from.value = title(edges[0]);
      through.value = title(edges.at(-2));
    }
    byId("statsFromLabel").textContent = from.value || "From";
    byId("statsThroughLabel").textContent = through.value || "Through";
    if (!edges.length) {
      close(false);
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
      byId("projectsContent").hidden = true;
    }
    byId("statsDates").textContent = title(edges[0]) + (hourly ? "" : " – " + title(edges.at(-2)));
    byId("statisticsPanel").setAttribute("aria-busy", "true");
    if (!report) notice("Loading statistics…");
    const timeout = setTimeout(() => read.abort(), 15000);
    try {
      const query = projects && selectedProject?.progress
        ? { provider: "claude", progress_project: selectedProject.id } : filters;
      const res = await request(api + "/statistics", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ edges, ...query, ...(projects && { projects: true }) }),
        signal: read.signal,
      });
      const data = await res.json();
      if (pending !== read) return;
      // Overview polling pauses on this tab. Reuse its host-validated live
      // projection, independently of the selected history period.
      let live;
      if (!projects && data.available && data.plan_lifetimes) {
        try {
          live = await readDashboard(read.signal, Intl.DateTimeFormat().resolvedOptions().timeZone);
        } catch (e) {
          if (!key) throw e; // A missing projection must not hide SQLite history.
        }
        if (pending !== read) return;
      }
      const coverageBySlot = statisticsCoverage(edges, data.coverage ?? [], Math.floor(Date.now() / 1000));
      report = { ...data, edges, hourly, filters: { ...filters }, coverageBySlot, sum: usageTotals(data.usage) };
      if (projects) {
        options(report);
        renderProjects();
      } else render(live);
    } catch (e) {
      if (pending !== read) return;
      byId("statsContent").hidden = true;
      byId("projectsContent").hidden = true;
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
    close(false);
    void refresh();
  }
  function filterNode(field) {
    return byId("stats" + field[0].toUpperCase() + field.slice(1));
  }
  for (const field of Object.keys(filters)) {
    filterNode(field).onchange = e => {
      filters[field] = e.target.value;
      if (field === "provider") filters.account = filters.model = "";
      if (savedFilters) savedFilters = { ...filters };
      if (report) options(report);
      reload();
    };
  }
  byId("statsExport").onclick = () => {
    if (provider !== "statistics" || !report?.usage.length) return;
    const link = el("a");
    link.download = "usage-" + title(report.edges[0]) + "-to-" + title(report.edges.at(-2)) + ".csv";
    link.href = URL.createObjectURL(new Blob([statisticsCSV(report)], { type: "text/csv;charset=utf-8" }));
    link.click();
    setTimeout(() => URL.revokeObjectURL(link.href), 1000);
  };
  let section = "overview";
  const detailViews = {
    overview: ["Request failures & data quality", "statsRequests"],
    usage: ["Usage details & heatmap", "statsUsage"],
    cache: ["Cache details & saved accounts", "statsCacheHealth", "statsBindings", "statsEvents", "statsResumeDetails"],
    routing: ["Account choices & retries", "statsRouting", "statsRecovery", "statsReset", "statsPacingDetails"],
    plans: ["Plan details & quota history", "statsPlans", "statsEquivalent", "statsQuota", "statsFiveHour", "statsForecast", "statsAvailability"],
  };
  function updateDetailsButton() {
    const [title, ...ids] = detailViews[section];
    const btn = byId("statsMore");
    btn.textContent = title + " →";
    btn.hidden = ids.every(id => byId(id).hidden);
    btn.setAttribute("aria-controls", "more-" + section);
  }
  function show(value, pool) {
    if (!Object.hasOwn(detailViews, value)) return;
    // A direct link from a live pool must not inherit another pool's filters.
    if (pool) Object.assign(filters, { provider: pool, account: "", model: "" });
    section = value;
    for (const button of byId("statsTabs").children) {
      const active = section === button.value;
      button.setAttribute("aria-pressed", String(active));
      byId("view-" + button.value).hidden = !active;
    }
    updateDetailsButton();
  }
  select("statsTabs", show);
  byId("statsMore").onclick = () => byId("more-" + section).showModal();
  byId("statsFrom").onchange = byId("statsThrough").onchange = () => {
    range = "custom";
    for (const btn of byId("statsRange").children) btn.setAttribute("aria-pressed", "false");
    reload();
  };
  select("statsRange", value => {
    range = value;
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
  select("projectViews", value => {
    if (!selectedProject) return;
    selectedProject.progress = value === "progress";
    reload();
  });
  select("progressScope", value => {
    if (!selectedProject?.progress) return;
    selectedProject.scope = value;
    selectedProject.parent = undefined;
    if (report) renderProgress();
  });
  select("epicStarts", value => {
    if (selectedProject?.scope !== "completed") return;
    selectedProject.knownStarts = value === "known";
    if (report) renderProgress();
  });
  byId("projectGroup").onclick = event => {
    const button = event.target.closest("button");
    if (!selectedProject || !button) return;
    // Clicking the current fallback also makes it the preferred grouping.
    selectedProject.by = button.value;
    if (report) renderProjects();
  };
  byId("projectsBack").onclick = () => {
    const fromProgress = selectedProject?.progress;
    selectedProject = undefined;
    if (fromProgress) reload();
    else if (report) renderProjects();
    else projectHeading();
    byId("tab-projects").focus();
  };
  setInterval(() => {
    if (!document.hidden && !pending && reportTab()) void refresh();
  }, 60000);
  function view() {
    let project;
    if (selectedProject) {
      const { id, by, progress, scope, mode, parent, knownStarts } = selectedProject;
      project = { id, by, progress, scope, mode, parent, knownStarts };
    }
    const selection = savedFilters || filters;
    return {
      section, metric, group, range, project,
      filters: selection, accountProvider: choices.accounts[selection.account],
      ...(range === "custom" && { from: byId("statsFrom").value, through: byId("statsThrough").value }),
    };
  }

  function restore(saved) {
    const buttons = (id, value, fallback) => {
      const items = [...byId(id).children];
      const choice = items.some(b => b.value === value) ? value : fallback;
      for (const b of items) b.setAttribute("aria-pressed", String(b.value === choice));
      return choice;
    };
    const custom = saved.range === "custom" && typeof saved.from === "string" && typeof saved.through === "string" &&
      statisticsEdges("custom", new Date(), saved.from, saved.through).length > 0;
    range = buttons("statsRange", saved.range, custom ? "custom" : "today");
    if (custom) {
      byId("statsFrom").value = saved.from;
      byId("statsThrough").value = saved.through;
    }
    metric = buttons("statsMetric", saved.metric, "total");
    group = buttons("statsGroup", saved.group, "model");
    if (typeof saved.section === "string") show(saved.section);
    const f = saved.filters;
    if (["claude", "codex"].includes(f?.provider)) filters.provider = f.provider;
    if (typeof f?.model === "string" && f.model.length <= 128) filters.model = f.model;
    if (typeof f?.account === "string" && f.account && f.account.length <= 1024) {
      filters.account = f.account;
      // Projects opens before the first statistics response can identify Codex accounts.
      if (["claude", "codex"].includes(saved.accountProvider))
        choices.accounts = { [f.account]: saved.accountProvider };
    }
    const p = saved.project;
    if (snapshot.projects_enabled && typeof p?.id === "string" && /^[a-f0-9]{64}$/.test(p.id)) {
      selectedProject = {
        id: p.id, progress: p.progress === true, knownStarts: p.knownStarts === true,
        by: ["issue", "group", "model"].includes(p.by) ? p.by : undefined,
        scope: ["tracked", "repo", "open", "completed"].includes(p.scope) ? p.scope : "tracked",
        mode: typeof p.mode === "string" && Object.hasOwn(progressModes, p.mode) ? p.mode : "in_progress",
        parent: Number.isSafeInteger(p.parent) && p.parent >= 0 ? p.parent : undefined,
      };
    }
  }
  return { refresh, close, show, view, restore };
})();
