# Weekly Quota Router technical background

Start with the [installation and header setup](README.md). This guide explains what the dashboard measures and which decisions affect traffic.

- [Connections and quota checks](#connections-and-quota-checks)
- [Reserves and temporary access](#reserves-and-temporary-access)
- [Account selection and session restore](#account-selection-and-session-restore)
- [Quota forecast](#quota-forecast)
- [Claude worker pacing](#claude-worker-pacing)
- [Statistics](#statistics)
- [SQLite history](#sqlite-history)
- [Development and verification](#development-and-verification)

## Connections and quota checks

![Four example Claude accounts with a five-hour limit blocking requests until 10:55 and a possible second interruption at 11:41](docs/dashboard.png)

Each connection shows the remaining five-hour and weekly allowances and when each window resets. The five-hour balance explains how an account can run out while it still has weekly quota. The reserve applies only to the weekly allowance.

The dashboard uses quota headers from ordinary Claude and Codex responses when available. Click the refresh icon to check one account or use the button at the top to check the selected provider or all accounts.

The **Connections** table shows each account’s status, remaining allowances and next reset. An amber clock marks an older positive reading. Select a row to inspect measurement times, refresh that account, edit its reserve or see recent activity. Hover over the refresh icon or focus it for the next automatic check.

**New session order** groups accounts by provider and shows which accounts the router would try first for the selected model. Unranked accounts follow in order of expected availability. Choose **Active first** to sort by the number of requests in progress or **Next reset** to see which allowance renews soonest. Sorting changes only the display.

The live traffic summary beside **Connections** opens the full model chart. Dates use YYYY-MM-DD in your local time zone.

The 60-second chart colors concurrent requests by model. Each column shows the model mix at that second’s peak, and the legend shows how many are running now. Provider tabs filter the chart, 15-minute usage statistics and weekly quota coverage.

Weekly balances turn amber at 25 percentage points and red at 10. Account details subtract any active reserve when choosing a color. Low five-hour balances stay amber. For failures and account switches, green means zero, amber means below 5% and red means at least 5% of attempts or comparable requests. The colors only affect the display.

### Claude access and request warnings

The **All providers** and **Claude** tabs show the first applicable notice
for each affected account above the forecast.

- **Claude account restricted** appears when the proxy disables a Claude
  connection with the explicit `account_on_hold` code. [Sign in][review] with
  the affected account to request a review. The proxy may learn of a restriction
  only when it renews the login.
- **Check Claude access** means the latest quota check returned HTTP 401 or 403.
  Check your email and sign in to confirm the account status. Expired credentials
  can cause the same error.
- **Automatic quota checks paused** appears after two consecutive HTTP 401 or
  403 responses to quota checks for the same Claude account.
  **Refresh all** skips that account. To check it yourself, open the account
  under **Connections** and select **Refresh quota**. A successful check or
  a newer login saved by the proxy clears the pause. A failed manual check
  leaves it in place. If Claude denies the first check after renewal again,
  checks pause again.
- **Claude declined a request** shows the last [reasoning refusal][reasoning]
  for 24 hours. Review the conversation and scheduled follow-ups. See
  **Statistics → Routing** for recorded attempts and [Anthropic's guidance][help]
  for reporting a possible mistake.

The dashboard never submits feedback or appeals. With history enabled, the
plugin restores the most recent refusal time from SQLite after a restart.
The [optional worker pause][pause] works independently of the notice.

[review]: https://claude.ai/restricted
[reasoning]: https://code.claude.com/docs/en/errors#safeguards-flagged-a-request-for-claudes-reasoning
[help]: https://support.claude.com/en/articles/8241253-safeguards-warnings-and-appeals
[pause]: docs/projects.md#pause-a-worker-after-a-claude-refusal

### Refresh schedule and network access

**Claude OAuth renewal.** CLIProxyAPI needs HTTPS access to both `api.anthropic.com` for traffic and quota checks and `platform.claude.com` for OAuth renewal. Check both destinations after replacing the executable. After one HTTP 401 or 403, the next scheduled check stays in place. A newer login can bring it forward, subject to the existing cooldown. After a second consecutive denial the plugin pauses checks for that account, including checks triggered by requests. Normal traffic can still update readings. The pause leaves routing, reserves and the host's login renewal unchanged. With SQLite history enabled, the plugin restores the pause after a restart. With history off, it lasts only in memory.

**Automatic quota checks** are on by default, including after an upgrade. Each enabled Claude and Codex account with no reading gets a check after startup unless its checks are paused. Normal checks run independently for each account every 45–75 minutes, even with the dashboard closed. Traffic defers the next check only when it refreshes both the weekly balance and a numeric five-hour reading. With up to ten percentage points left above a reserve, the next check is due within 20–30 minutes or sooner if already scheduled. Provider backoff still applies. Set `auto_refresh: false` for manual checks and normal traffic only.

Quota checks use the account’s `proxy_url` first, then CLIProxyAPI’s `requests.proxy-url`, then the service’s `HTTPS_PROXY` and `NO_PROXY` environment variables. Set an account to `direct` to bypass proxies. If a configured proxy fails, the quota check reports an error.

### Missing readings and recovery

**Recovery from brief outages.** Network errors, HTTP 408 and server errors schedule another quota check after about 30 seconds, then one minute, two minutes and up to five minutes. Each account gets a small random delay variation. A longer provider `Retry-After` takes precedence. A successful reading restores the normal schedule.

If a reserve requires a missing weekly reading, concurrent requests can share one check per account. The plugin waits up to ten seconds total per request across account attempts. A saved balance cannot unlock a reserve. Once startup is complete, CLIProxyAPI can try another eligible account if the reading is still missing.

During the first 30 seconds after plugin startup, native restore can suggest a saved account awaiting its first quota reading. Automatic checks must be enabled and the account must otherwise qualify. The reserve still applies. If verification cannot finish within the shared ten seconds, the plugin requests a 503 for the entire request so the host can avoid a temporary account switch. This also covers new requests already assigned to an account waiting for that first reading. A confirmed limit follows normal routing rules.

Before streaming begins, a final `503 weekly_quota_unknown` carries `Retry-After` and `X-Should-Retry: true`. Recovery beyond the ten-second wait requires a client that retries. The last account tried can determine the response. For example, if the first account lacks a reading and the second has reached its reserve, CLIProxyAPI v8.1.29 can return the second account's 429 without the retry hints.

With fewer than five percentage points left above the reserve, a reading at least five minutes old requires verification before admission. Requests share the bounded wait described above. If automatic checks are off, refresh manually or supply a new reading through traffic. Farther from the reserve, a quiet account keeps its last measured balance until the weekly reset. For example, an account last seen with 98% left and a 20% reserve can still serve requests. A measurement at the reserve keeps it blocked. Without a reading for the current week, a configured reserve blocks new requests until the next successful check. The dashboard labels older readings **Last known**. Individual account forecasts and granting a new exception require a reading less than five minutes old. Usage from other clients, in-flight requests and reporting delays can take the balance below the reserve between checks.

## Reserves and temporary access

Open a row under **Connections** and click **Set reserve** or the existing reserve. Leave it blank for unrestricted routing, enter **20** to keep 20%, or **100** to pause new requests. **Release for all this week** unlocks the rest of the allowance for every client until the provider’s weekly reset. **Restore reserve** ends the override immediately.

Before you confirm, the dialog estimates how much additional time the release buys and how much of the gap remains until the next pool reset. It replays the weekly forecast for that provider without changing access. For a scoped release, it assumes all demand is marked and can use the full grant. A 15-minute grant only counts extra quota consumed before expiry. Session mode assumes one continuous session that claims access in the first 15 minutes. A missing forecast leaves the estimate unavailable.

### Reserve access for individual requests

Follow the [caller scope and header setup](README.md#optional-claude-code-headers) to register a client. Only use these headers with a local proxy running the corresponding plugin build.

In the account dialog, choose **Reserve access…**, the client name, a duration and a whole percentage to keep for emergencies. Registration alone grants no access. Choose 15 minutes, until the weekly reset, or one session. The first marked host session to need the reserve within 15 minutes claims a single-session grant. It expires after one hour without another admitted reserve request. All dashboard grants end at reset, on restart or when the applicable reserve or client changes. **Revoke access** stops new admissions. Requests already in flight can finish.

With a regular 20% reserve and a 5% emergency floor, `true` lets the marked request use the reserve down to 5%. The value `10%` keeps at least 10% when using the grant. Percentages can only narrow the exception. Missing, duplicate, malformed and false values leave normal routing in force. The plugin clears the header before upstream execution. Any process sharing the same API key can opt in deliberately. Use separate client keys when callers must be isolated.

The exception requires a fresh weekly reading and respects confirmed exhaustion, pauses and five-hour blocks. Active requests and reporting delays can cause overshoot. After the reserve is reached, a lower usage figure in a response header cannot reopen the account in that window. A direct quota check can confirm a correction. Forecasts, routing advice and session restoration keep the ordinary reserve. With history enabled, SQLite counts reserve admissions by account, model and grant type in five-minute buckets. No header values or client keys are saved there.

For automation, an account's optional `reserve_access` setting accepts `client`, `keep`, `until` and `reset`. Use ISO 8601 timestamps with a timezone. Set `reset` to the current weekly reset and `until` no later than that reset. This explicit file grant survives restarts until its deadline. Remove it or revoke it in the dashboard to end it early.

## Account selection and session restore

**Forecast routing** uses the [session binding advisor](docs/affinity-preference.md) in CLIProxyAPI RPC schema 14 or later and requires native session affinity. Standard builds through v8.1.28 show **Forecast only**. From v8.1.29 the host can ask for a recommendation when it needs a new binding and report its decision. Existing usable bindings take precedence. Turning off a provider's routing switch restores native selection for new bindings and leaves existing sessions alone.

The **Preferred** badge marks the forecast's recommendation for new sessions. **Up next** shows the host's priority order. Hover over either badge or focus it with the keyboard for details. The active count shows requests in progress. The status also accounts for model cooldowns.

Routing uses a short-term estimate for each account. It needs at least three five-minute buckets covering ten minutes or more, an increase in usage, and a reading less than five minutes old. It uses changes in the provider's reported utilization over the last 24 hours, with a one-hour half-life. A reset, a decrease in utilization, or a gap of at least an hour starts a new trend. This estimate does not set the weekly cutoff in the dashboard.

**New sessions.** The preview and the advisor use the same order. The host determines which accounts support the requested model. When all models share the same accounts and retry times, **New session order** shows a single ranking. If model support or cooldowns change the ranking or retry times, the dashboard shows a model picker. It changes only the preview. Your client chooses the model for each request.

CLIProxyAPI can add a small delay to individual Claude retries after an account exhausts its weekly or five-hour quota. While the account is blocked, quota retries within one minute of that reset do not trigger the picker. The proxy still enforces the exact retry times.

1. All applicable windows have at least 60 minutes left or reset first. Higher priority wins.
2. At least one window is unknown and none is short. Higher priority wins.
3. Any window has less than 60 minutes left. Prefer the longest time until the first cutoff, then the higher priority.

An explicitly absent window is ignored while the observation is fresh. A missing measurement for a configured reserve still blocks that account. A low forecast alone never blocks a request. For Claude the dashboard can suggest session affinity, a one-hour timeout and rebinding on quota failures. It reads only the routing section for these suggestions and leaves the host settings unchanged.

### Session continuity

Enable native session affinity, SQLite history and routing for the provider. On schema 16, the proxy can reuse an eligible assignment until the earlier of the host timeout and one hour after its last activity. Quota limits and reserves still apply. Raw session IDs stay out of SQLite.

**Upgrading from the v8.1.29 patch?** Schedule the first switch while chats are idle. The [new binding keys](docs/affinity-preference.md#restoring-bindings-after-a-proxy-restart) cannot be derived from the old hashes. A returning chat may get a different account once. The plugin learns the new assignment for subsequent restarts.

## Quota forecast

The first card shows when requests can resume and how long the wait may last. A later interruption can follow the first reset. If weekly quota may run out, the weekly card leads with the next gap and its estimated duration. **≥** marks a minimum when the forecast ends before demand is covered again. **Breakdown** shows how each account contributes to the balance after reserves.

**Connections** opens on **7 days**. Days start at local midnight. Choose **5 hours** or **24 hours** for a closer look. An amber row above the accounts marks projected gaps across a provider's accounts in the selected range. Select it to open **Forecast details**. The first five hours use the combined forecast when available. Later gaps reflect weekly quota alone. Missing readings and individual model limits do not trigger this row on their own.

- Green means both the five-hour and weekly forecasts show available quota. Amber stripes mark five-hour limits. A short gap can occur even when the weekly balance is positive.
- The dashed line marks the end of the five-hour forecast. Blue-gray shows weekly quota alone. Solid amber marks projected gaps in the overview. **Forecast details** uses red stripes for weekly gaps. White marks show weekly resets.
- Dots indicate incomplete data. Confirmed five-hour rejections and 100% readings hold through reset unless superseded. After traffic stops, a known reset can still be shown even when there is too little recent usage to estimate how long the new allowance will last.

Hover over the forecast to see when the plugin calculated it. Connection details may already show a newer reading from CLIProxyAPI. The forecast and Statistics use the readings that produced the simulation. A new reset time, a newly reached limit or reserve, or a cleared block invalidates the affected forecast until the next consistent update.

### Weekly pool balance

The weekly pool estimate combines usage across accounts of one provider. It subtracts reserves and excludes disabled or paused accounts. A positive balance expires at reset or after 75 minutes, whichever comes first. A confirmed 100% utilization counts as zero remaining through its weekly reset unless superseded by a new reading. The account keeps its weight in the pool. Open **Breakdown** for individual balances, reserves, weights and contributions. The denominator includes depleted accounts. For example, with six Max 20x and one Team 5x, a Max account at 42% and a Team account at 68% contribute (42 × 20 + 68 × 5) / 125 = 9.44% of the full pool if all other balances are exhausted or reserved. A saved reading cannot unlock a reserve. The dashboard uses the relative Claude rate limit tiers from CLIProxyAPI as approximate weights for both consumption and capacity. If comparable tiers or shared readings are missing, the dashboard omits weekly predictions.

The pool uses up to seven days of readings in a rolling window. It needs three five-minute buckets covering at least ten minutes. Unchanged readings overnight count as quiet time. A gap over 90 minutes on a spendable account, an interval crossing a reset or a fully depleted pool leaves demand unknown. Simultaneous use adds consumption while overlapping time counts once. A one-point correction within a week contributes its net change.

### Seven-day capacity

Open **Forecast details** below the timeline to see a provider’s projected balance, weekly resets, unused quota and periods of unmet demand. The chart and daily rates use percentage points of the full weighted weekly pool. A 14-point day consumes roughly one seventh of that pool. Sustainable demand is the normal weekly allowance after reserves divided by seven. A one-week reserve release increases only the current balance.

The simulation applies reserve changes from their recorded times. It starts with the average over the observed period. After 24 observed hours, it repeats a 24-hour demand profile across all seven forecast days. For each UTC clock hour it divides measured consumption by time covered across the available days. Two nights and one workday therefore still predict one night and one workday per cycle. Partial hours contribute proportionally. Each hour includes one hour at the mean to smooth sparse data, and missing hours use the mean. The profile is scaled to preserve the estimated daily total. Dates appear in local time.

The simulation draws from the highest-priority account first, breaking ties by earliest reset. When a reserve or limit is reached, the next account takes over immediately. Each allowance returns at its reported reset. The weekly projection and its accuracy scores assume uninterrupted demand. A temporary stop can delay weekly depletion.

### Five-hour coverage

When some accounts lack a current reading, the dashboard shows how far the known balances alone could carry recent demand. The end of that estimate marks where the data runs out. Other accounts may still serve requests. Without a recent five-hour usage trend the card shows current activity and the next confirmed five-hour reset when available. A weekly percentage cannot supply a missing five-hour reading.

The short-term forecast tracks both allowances for the next five hours. Its pace uses the last 60 minutes of observed consumption across the whole provider pool with a 30-minute half-life. Handoffs retain the outgoing account’s usage. Concurrent accounts add their consumption but share the same elapsed time. At least ten minutes of observations are required and the most recent interval must end within ten minutes. Measurements more than 15 minutes apart, resets and large downward corrections break an interval.

A reset restores one full short allowance. A fresh report that no window is open starts with a full allowance. A stale positive reading can produce a **Possible gap** if that account cannot serve. **Plan options** identifies the missing reading and withholds sizing when the estimate is uncertain. With sufficient evidence, it simulates how many full Max or Team plans could cover the interruptions, or how much to reduce demand until recovery. The weekly scenarios remain separate. Actual session bindings and model restrictions can affect availability.

Every 15 minutes the local history writer estimates Team 5x capacity relative to Max 20x from the last 14 days. It compares median API value per percentage point of the short allowance, using the same offline token prices as Statistics. Each account-window needs at least three aligned five-minute intervals and 40 points of measured consumption. At least three windows per tier must qualify, with two thirds of each group within 25% of its median. Until the estimates are consistent, or after two hours without a successful check, the short-term model uses the nominal 5:20 ratio. The estimate never changes weekly weights, routing or reserves.

### Forecast history and restarts

Every five minutes the background writer checks whether a complete pool reading is available. It keeps the first qualifying observation per provider and UTC hour for 90 days in `pool_forecasts`, even with the dashboard closed. Each record includes the weekly balance after reserves, recent pace, time observed, oldest balance age, next reset, projected exhaustion, plugin version and a digest of pool membership and policy. Missing tiers in a multi-account pool prevent an estimate. The plugin reads the two Claude plan fields locally from the host, including on accounts that see only normal traffic.

**Forecast accuracy** compares expected and observed usable balances after 6, 12 and 24 hours within the selected period. It reports mean absolute error in percentage points and sample count by method. Hover for signed error. A positive signed error means more quota remained than expected. Both readings must cover the same pool, match on plans, priorities and reserves and be within five minutes of the target horizon. Earlier linear forecasts remain visible. New observations without a shared projection can still score past forecasts. Since 0.5.0, `capacity_forecasts` keeps the original simulated balances and method for 90 days, including projections beyond resets. Comparisons within five minutes of a projected reset are skipped.

**First weekly gap** compares the first hourly warning within 24 hours of an observed weekly outage with the start of that outage. Every eligible account must be at its weekly limit or reserve. Five-hour limits alone do not count. The report shows the mean absolute timing error, early and late predictions, actual warning time and predicted and observed lengths. A missed outage requires a prior comparable forecast. A false alarm requires 24 hours of continuous availability and counts at most once per 24 hours. Pool or policy changes and recording gaps break comparisons. An open-ended duration is a lower bound. Earlier forecasts can score starts even if the predicted end was never recorded.

### Adaptive forecast

The plugin tests separate UTC weekday and weekend hourly profiles in the background. Training uses up to 28 days of recorded quota and historical reserve settings, excluding unknown stretches and depleted pools. Each hour needs two covered hours in its group. Other hours retain the dashboard's rate. The adaptive share counts the projected time with enough coverage. Only new hourly snapshots can enter the comparison.

At 6, 12 and 24 hours, both predictions use the same observed balance, pool mix and five-minute tolerance. Targets close to resets are excluded. MAE measures the average absolute error in pool percentage points. Positive bias means more quota remained than predicted. Review weekday and weekend results after at least four weeks. The production forecast stays in place until a separate decision.

## Claude worker pacing

Worker pacing is available from v0.8.0. By default, the router only records recommendations.

With SQLite history enabled, `pacing_observe: true` (default) checks the Claude models in the host registry about every 30 seconds. **Statistics → Routing → Claude worker starts** separates the model checks from the coordinator's reports. A single check may cover many requests. The homepage only shows a worker wait when a coordinator reports an actual delay. A confirmed model limit can still appear when the five-hour and weekly balances are positive. **Earliest retry** combines overlapping limits for each account and takes the earliest remaining opportunity across accounts.

The local advisory is `pacing.json` beside `history.db`, or `<database>.pacing.json` for a custom database name. It is replaced atomically with owner-only permissions and expires after 90 seconds. It contains model names, timing, rates and recommendations, without account identifiers or credentials. A coordinator can return aggregate results via `pacing-workers.json` (same prefix rule). The writer skips feedback buckets spanning a recording pause or restart. Set `pacing_observe: false` to stop this exchange. Missing, stale or contradictory evidence never authorizes a new restriction.

- A confirmed block can defer new starts immediately. A forecast needs two consecutive checks with a gap within 90 minutes and at least 10% less consumption required. A factor of 0.70 permits 70% of the reference consumption rate. Three clear checks start gradual recovery. The coordinator decides whether to apply the recommendation before reserving work.
- HTTP hints are **off by default**. On CLIProxyAPI v8.1.31 enable `pacing_retry_after`, list the worker's caller scope in `pacing_clients` (same format as reserve clients) and mark only that process with `X-Quota-Pacing: worker` for waits up to 30 seconds. The plugin strips the marker before forwarding. A free alternative, reserve override, ambiguous routing, token count or stream already in progress excludes the hint.
- Before sending a hint, the plugin checks the full account list against the proxy. A disabled account, a missing account index or a change in the list prevents a hint even if the affected account serves a different model. The proxy then handles the request normally.
- For longer waits, also enable `pacing_long_retry_after` and use the worker environment below. The router advertises `max_retry_after_seconds` in `pacing.json` as 0, 30 or 18,060 (five hours plus up to a minute of host cooldown). The plugin sends one HTTP 429 per blocked request with the seconds until the first eligible account can return, rounded up. Every candidate needs a rejection for this exact model or an enforced weekly reserve. Saved balances alone cannot extend the delay. Outside the configured interval the host handles the request normally. Turning off `pacing_retry_after` stops new plugin hints on reload. It cannot wake a sleeping client.

Choose one scope. The [private project settings](README.md#resume-work-automatically-after-a-quota-error) cover your own Claude Code sessions in that repository, including interactive chats and linked worktrees that load local settings. For selected workers only, supply the following values to those processes at launch. Append the marker on its own line if the process already uses custom headers. To limit hints to 30 seconds, use `X-Quota-Pacing: worker` and leave `pacing_long_retry_after` off.

```dotenv
CLAUDE_CODE_RETRY_WATCHDOG=1
CLAUDE_CODE_RETRY_WATCHDOG_MAX_WAIT_MS=21600000
CLAUDE_CODE_MAX_RETRIES=10
ANTHROPIC_CUSTOM_HEADERS="X-Quota-Pacing: worker-long"
```

[Claude Code stops retrying delays over 60 seconds without the watchdog](https://code.claude.com/docs/en/llm-gateway-protocol#response-headers). Its [wait budget](https://code.claude.com/docs/en/errors#tune-retry-behavior) applies per request. A shorter budget can cause an early final attempt. Six hours allows for client jitter on a five-hour reset. Use a compatible outer job timeout. A delay can outlast the five-minute or one-hour prompt cache. Local 429s do not renew it.

An HTTP response, a provider attempt and a completed job are separate counts. A policy refusal is terminal and does not trigger a quota delay. The plugin retains no refusal explanation. Wait percentiles use confirmed delayed starts, with at least 20 for p95. Worker reports require a participating coordinator. See the [staged rollout and acceptance tests](docs/claude-pacing-plan.md).

## Statistics

Open **Statistics** at the right of the provider tabs. **Overview** shows request results and requests per recorded minute. **Usage & API cost**, **Cache & sessions**, **Routing** and **Plans** share the same date and filter controls. Each view has a separate detail dialog. Choose a preset or a custom range within the last 90 local calendar days. A single day gives hourly bars. Longer periods give daily bars. Filter by provider, account and model, group the table by model, account or day, or export the filtered usage as CSV with UTC interval boundaries. The report reloads on filter changes and once a minute while visible.

The weekday heatmap shows when requests arrive. Timing histograms and costs follow the same filters as the counters. Quota and binding records cover all models. Routing filters refer to the destination and exclude events missing a selected dimension. Forecast accuracy covers the selected provider’s entire pool. Recording diagnostics such as dropped reports apply across filters.

### Request results and recovery

**Request results** counts each observed generation request once when CLIProxyAPI reports completion. A client retry starts a new request. Provider retries within one request count as separate attempts. A reserve rejection can end with HTTP 429 before any provider attempt. A successful fallback after a quota block counts once as a success. The table separates reserve and exhaustion rejections, missing quota readings (503), and other errors. The error rate divides errors by successes plus errors. Cancellations and unknown outcomes contribute only to the total.

Filters use the last monitored account and the requested model. Separate client retries count again. The proxy cannot verify delivery to a worker. The plugin tracks early worker pacing responses separately without an account. It marks a generated hint as unconfirmed until the host reports the outcome. Ordinary account results require a completion report. Tracking starts with v0.7.0 and requires SQLite history. Existing runs remain marked as untracked. Only aggregate counts go into `routing_5m`. The plugin discards the in-memory request digest after completion or expiry.

**Request recovery and quota coverage** counts successful responses after waiting for a quota check, successful fallbacks after waiting and successful retries by the last provider error. A retry requires distinct executions on one proxy trace with the same provider, model and session field, with the retry starting within a minute of failure. Only the aggregate error class is retained. Waits and retries can overlap.

#### Tracking recovery after a 429

**After a Claude 429** counts confirmed proxy responses in the selected dates. It groups them by model and the strongest available identifier. A repeated idempotency key identifies a request. A [Claude Code prompt ID](https://code.claude.com/docs/en/llm-gateway-protocol#gateway-hint-headers) identifies one prompt with separate counts for each agent. These matches also require the same caller and model. Without either identifier, a known issue worker can only show activity in the same worker session. Other responses have no match. A match cannot establish whether the user intervened.

The suggested delay is the first confirmed plugin Retry-After. The measured delay runs from the first 429 to the first successful response to a later request. Each match must start within six hours of a 429. Concurrent work already in progress is excluded. Failures and cancellations describe the last response when no success was observed. Silence remains unresolved. Selecting an account hides this comparison because a retry can switch accounts.

Participating coordinators can add a `finished` array to their private `pacing-workers.json` report. Each row has `worker` (lowercase hex SHA-256 of `quota-worker:v1`, one NUL byte and the lowercase session UUID), `at` (Unix seconds), and `result` (`completed`, `quota_aborted` or `other_aborted`). Publish at most 512 endings from the last 24 hours. Count a worker once per affected model, even if several prompts were blocked. An end report only covers the reported session and participating queue.

SQLite keeps these digests and response timing in `retry_blocks` and `retry_workers` for 90 days. The report exposes only totals and medians. No raw session or prompt IDs, request text, or answers are stored.

**Statistics → Routing → 5-hour readings from Claude** separates responses to explicit quota checks from traffic headers. No window means Claude returned an explicit null window. Omitted means no field or relevant headers were present. Incomplete values, invalid values, expired readings, confirmed limits and failures have separate counts. A model filter excludes account-wide checks. Recording starts with the first update that supports these counters.

**Statistics → Routing → 5-hour quota checks** counts the evidence available before each account attempt. A single client request may try several accounts. A reading becomes outdated after five minutes or at reset, whichever comes first. **No window** means the provider explicitly reported none. **Missing field** means the full response omitted it. **Invalid** means the window could not be interpreted. **Unknown** includes older records without this distinction. Missing or invalid fields cannot erase a confirmed block. Its reset remains effective even after its percentage becomes outdated.

Claude account availability requires a current five-hour reading as well as a usable weekly balance. A weekly balance on its own counts as unknown for availability and still contributes to weekly projections. Historical status records predating this distinction keep their original interpretation. For accounts with a weekly reserve the report also groups readings by age. Coverage and waits use the requested model. Retry statistics use the response model where available, so aliases can affect model filters.

#### Advance warnings vs. interruptions

The comparison uses confirmed Claude responses per model. A full five-minute interval with at least one 429 and no success starts an interruption. This measures the client experience across all quota causes. A reserve rejection alone cannot identify a five-hour limit. The table flags incidents with only weekly quota or reserve errors. The next success on the same model closes the incident. A quiet period, an incomplete interval or a recording gap makes its end uncertain.

An advance warning is a recorded recommendation to reduce starts 5–90 minutes before the first interrupted interval. Both warned and missed interruptions require a successful request in the preceding interval. A missed warning also requires a full 90 minutes of conclusive checks. Otherwise the incident is unclear. Consecutive warning updates count once. A false alarm requires successful traffic without a 429 throughout the warning and the following 90 minutes, with no reported deferral. Incomplete evidence leaves the warning unverified.

Lead time uses the first stored warning in that window. The table compares median absolute start errors for the first and last eligible forecasts. End error uses the latter forecast's first gap end. Older records only saved a reduction deadline, so their end error is unavailable. Errors compare forecasts with five-minute boundaries, which limits their precision. The selected dates apply to the start of an interruption or an unmatched warning. Matching reads adjacent history across date boundaries.

### Usage and API cost

**New input** excludes cache reads and writes. **Cache read share** is the fraction of all input tokens served from cache. P95 values use histogram upper bounds and require at least 20 measurements. Hatching marks intervals where usage recording was incomplete. Quota bars show the last weekly and five-hour balances observed in each interval, with gaps for missing observations. Only traffic observed since usage recording began is included.

The [offline price table](web/pricing.js) uses the [LiteLLM snapshot pinned by ccusage](https://github.com/ccusage/ccusage/blob/61271ec678b31137d112d03581962e820a2017fb/flake.lock) on 2026-12-15, with Opus and Sonnet 5.6 from the [updated ccusage pin](https://github.com/ccusage/ccusage/blob/604665151c24143c16f0905899d3428fd97ddd6a/flake.lock#L960-L972). It estimates the equivalent cost at base USD API rates. Subscription charges, historical price changes, long-context tiers and speed modifiers are excluded. As in [ccusage's aggregate calculation](https://github.com/ccusage/ccusage/blob/61271ec678b31137d112d03581962e820a2017fb/docs/guide/cost-modes.md), writes without a reported lifetime use the standard short rate. Missing prices or token counts leave the estimate incomplete. The dashboard displays priced attempts and the share of recorded tokens with itemized counts and a matching price. Missing token counts can leave the estimate partial even with 100% of known tokens priced. Updating the table recalculates past estimates when the report opens. SQLite stores the original counts.

Run `make check-prices` before tagging to find successful Claude models with token details but no rate. Use `HISTORY_DB=/absolute/path/to/history.db` to select another database. The check opens it read-only and excludes the aggregated Other models bucket. Both package targets warn if this check fails when local history is available.

### Cache and sessions

The 15-minute usage details include cache reads, cache creation, tracked requests and observed account switches. A switch counts on the destination account when successive successful generations for the same provider, model and session use different accounts less than an hour apart. The live comparison runs in memory. Statistics compares committed visits across reloads. Missing identity, late completions and restarts before a flush can leave gaps. A switch alone does not establish a cache miss.

**Cache Health** compares successful Claude follow-ups less than an hour apart with usable session, model and token data. The table separates requests with a parent link (including subagents and forks) from those without one. It shows five-minute and one-hour write tokens, the one-hour share of writes with a reported lifetime, and the share of requests starting at least five minutes apart. First turns are excluded. Frequent follow-ups can make five-minute writes the economical choice.

Open the details in **Cache & sessions** to inspect account changes, models and previous write lifetimes. A large write has positive cache creation at least as large as fresh input plus cache reads. Possible expiry counts large writes on the same account after at least five minutes since completion of a five-minute-only write. The counts cannot establish cache misses or savings.

**Saved bindings** covers up to 60 minutes. Each session and model combination can have its own assignment. **Restored** counts saved assignments the proxy confirmed after its latest start. On schema 16, confirmation happens before inference, so a failed request can still have a confirmed restore. **Binding events** follows the date filter and counts confirmations and observed account switches, including those whose bindings have since expired. A dash indicates missing restore tracking.

### Routing history

When the proxy reports a restart in the selected period, **Routing** offers the five-minute interval containing that restart and the next two intervals with recorded results. These controls narrow **Completed requests** and **Account switches** only. The first interval can include earlier traffic. Choose **Selected dates** to return to the full range. Reloading only the plugin keeps the original proxy start time.

**Routing → Completed requests** counts terminal outcomes. Each successful request that followed a quota rejection contributes once to the recovery table. It shows the first rejected account, the reason and the serving account. Older records only identify the serving account. **Provider attempts & retries** counts individual attempts, including those that preceded a successful response.

**Account switches** groups actual transitions by previous and next account. A return trip counts as two switches. Claude cache figures use only follow-ups with measurable input and cache writes. Older five-minute totals can be assigned to a pair only when exactly one previous account led to that destination for that provider and model. The report excludes the host's persistent failover flag because it can remain set for later requests.

Statistics groups decisions and HTTP failure categories in five-minute intervals for 90 days. Open **Routing details** to see how often the advisor suggested a change, what the host reported and which attempts succeeded. Schema 15 and later connect reports to usage via a short-lived selection digest held in memory. Reports can arrive late or go missing. Older hosts cannot confirm decisions.

**Reset routing** compares new-session choices when at least two eligible accounts have sufficient runway and known weekly resets. It separates actual recommendations, deferrals to the host and ties. Skipped evaluations show the first step that left fewer than two comparable candidates. Reasons include availability, missing reset times, short runway, unknown five-hour windows, stale weekly readings and insufficient history. The host calls the advisor only with multiple candidates and omits earlier model exclusions. The next seven days compare spending by priority with spending by earliest reset. Both scenarios use the same demand and reserves. Weekly simulations omit session affinity, model restrictions and five-hour limits. Routing is unchanged.

### Plan lifetime and capacity

**Weekly plan lifetime** groups completed weekly allowances by provider and plan tier. Each week counts once, on the first recorded 100% with a lower reading in the same window within the preceding 90 minutes. **Avg. to 100%** includes idle hours from the start of that weekly window to this reading, so the recorded time is an upper bound. The sample count follows the selected dates and accounts across all models. Weeks first seen empty, reserve stops and weeks without a reliable tier are excluded.

**At pool pace** compares two schedules for the same next 168 hours. **7 days** uses the dashboard forecast. **5 days** keeps that hourly profile from Monday through Friday and pauses demand on Saturday and Sunday in the browser's time zone. Both report hours per full plan at the average demand over the whole forecast, including idle hours. This is a weekly average. The next actual cutoff depends on when usage starts.

**Sustainable pace** scales each schedule uniformly until all demand fits between weekly resets. It includes even brief interruptions. A value of 75% means cutting current demand by 25% would avoid projected gaps. A value above 100% indicates headroom. The long-run daily allowance remains a separate average across complete weeks.

**Extra plans** gives alternatives for the whole provider, independent of the historical dates, account and model filters. Each schedule simulates existing reserves and resets, including weekend resets. Each extra plan starts full, has no reserve and serves only unmet demand. The estimate divides all unmet demand by one plan's share of the original pool and rounds up once. It uses approximate tier weights and excludes five-hour limits. A dash means there is no estimate.

### Claude plan value at API rates

The dashboard estimates the API cost of consuming a full weekly allowance. It always uses the last 90 days across all models, even when viewing a single day or model. Provider and account filters still apply. The estimate uses the same offline prices as the usage table. For example, $400 of observed API-priced work over 40 percentage points estimates $1,000 for a full week.

Each account-week contributes at most one continuous interval of at least 20 percentage points of consumption. Only complete five-minute buckets inside that interval count. Recording gaps shorter than one second are tolerated to allow plugin hot reloads. Longer gaps, missing token counts, dropped reports, missing execution IDs, plan changes and weekly resets still separate intervals.

Statistics shows the weekly median and model shares by estimated API cost from the first qualifying account-week per tier. The second adds the range. A **Preliminary** badge stays visible until the third. An unknown price invalidates the entire sample. Quota spent outside this proxy can lower the estimate. Rounding and timing can bias it in either direction. Billing, routing, plan weights and the forecast are unaffected.

### Account availability

**Availability** counts time in each observed quota state within recording intervals. It stops at gaps and expires a state after 75 minutes. Unused weekly quota is an estimate based on the last reading within 75 minutes before a reset, after the reserve in effect then. Hover over the estimate to see the age of that reading.

## SQLite history

### Settings and retention

The four switches in the dashboard update the plugin configuration. The defaults below apply to new installations and upgrades. Both providers retain their forecasts even if you disable routing. Set the database path in the configuration file only.

```yaml
plugins:
  configs:
    weekly-quota-router:
      enabled: true
      claude_routing: true
      codex_routing: false
      history_enabled: true
      auto_refresh: true
      history_path: "~/.local/share/cliproxyapi/weekly-quota-router/history.db"
```

**SQLite history.** Use an absolute path or a path starting with `~/`. Turning history off stops database writes and keeps the current forecast running in memory. The database stays on disk. Re-enabling history resumes with new readings. It never writes readings collected during the pause.

While enabled, a background worker saves observations every 15 seconds and keeps 90 days of data. Each row contains a hash of the provider and account ID, window, reset time, utilization and observation time. The newest reading per five-minute bucket and reset wins. A storage error falls back to memory and is retried after a minute. Restored data can inform a trend but cannot unlock a reserved account.

`quota_states` records policy and availability changes, plans, explicit window absences, known blocks, last check results and retry deadlines. The writer coalesces schedule changes and keeps hourly checkpoints. Startup honors an outstanding backoff and restores known blocks until reset. Accounts with reserves still require a live reading. Stored balances never unlock an account. Disabling history leaves the live trend in memory and stops adding snapshots.

### Usage report

The same **SQLite history** switch also records five-minute usage totals for 90 days. From the repository or an unpacked release, run the [seven-day report](docs/usage.sql) with the SQLite CLI. Use the configured history path if you changed it.

```sh
sqlite3 -readonly -header -column "$HOME/.local/share/cliproxyapi/weekly-quota-router/history.db" < docs/usage.sql
```

### Tables and counters

- With [project statistics](docs/projects.md) enabled, `project_usage_5m` records accepted Claude attempts by repository, optional worker group and issue within the same transaction. Both views use identical account, model, date and pricing rules. The read-only Projects query reconciles these rows with `usage_5m` and labels the difference **Not measured**. Session identifiers, working directories and remote URLs are absent from this table.
- The optional [GitHub helper](docs/projects.md#github-titles-and-parent-issues) refreshes `project_issues` by project ID and issue number after 60 minutes for open issues, 48 hours for closed issues and 24 hours for missing or inaccessible issues. Projects joins titles, direct parent links and the latest open or closed status after grouping usage. Closing or reopening an issue preserves historical worker assignments and totals. The proxy never calls GitHub for these labels. Cleanup removes cached metadata when the final usage bucket for an issue expires.
- With [progress tracking](docs/projects.md#project-progress) enabled, the standalone helper also maintains `project_progress`, `project_progress_sync` and `project_progress_queue`. It fetches GitHub pages outside write transactions. The statistics request loads timelines for one selected project and replays status, closure and reopening events up to the exclusive end of the local calendar range. It counts local activity once per issue across models and accounts. Tracked work is limited to the issues represented in retained usage. Repository history can extend further back.
- GitHub's Epic issue type takes precedence. Without a type, a top-level parent or an issue with an `EPIC:` title prefix qualifies. Epic timing starts with the first known task start, bounded by the date the task joined the epic. The latest known parent relationship is used. Former parents cannot be reconstructed after a move. A confirmed completion requires a completed parent and all children accounted for. A later child closure can move the completion date forward. Unavailable children prevent confirmation. Dropped tasks can delay closure but do not count as delivered work.
- `usage_5m` groups completed generation attempts by UTC interval, provider, account hash and response model (falling back to the requested model). Multiply `bucket` by 300 for Unix seconds. The report uses local calendar days. Each attempt counts separately, including retries. Only traffic observed by this plugin contributes. Other clients can still affect the provider's quota.
- Use `total_tokens` for the host-reported total. Claude reports cache reads and writes separately from input. Codex includes cache in input. Reasoning can already be included in output. Never sum all token fields. `missing_tokens` counts attempts with no positive token counters. The optional five-minute and one-hour cache writes are subsets of total writes. Check `cache_5m_reported` and `cache_1h_reported` for coverage.
- `extra_read_tokens` and `extra_write_tokens` capture cache tokens reported only through alternate fields. `unitemized` counts attempts with token telemetry but no priceable breakdown. For older development builds these three counters can only be inferred per five-minute aggregate.
- `continuations` counts comparable successful requests within one hour. `session_switches` counts those that changed accounts. `switch_cache_creation_tokens` measures writes on those attempts. It cannot establish how many tokens the switch caused.
- `usage_timing_5m` contains histograms for successful requests with measured latency and successful streams with measured time to first token. Sum counts by bin before calculating percentiles. The upper bound is `2^(bin/16)` milliseconds with a one-millisecond floor.
- `usage_runs` records the collection period, skipped reports, duplicate deliveries detected by SQLite and missing execution IDs. Records more than 15 minutes late or beyond the bounded backlog are skipped. The writer flushes every 15 seconds and on normal shutdown. Pausing discards unsaved data. A crash or storage outage can leave gaps.
- `usage_seen` stores only SHA-256 digests of execution IDs with one-hour expiry to recognize replays across reloads. Expired entries are removed on the next write. Attempts without IDs cannot be deduplicated across deliveries. No prompts, responses, raw account identifiers or session IDs are stored.
- `session_bindings` stores the latest assignment per scoped digest. On schema 16, `native` contains session, verified alias and model hashes, expiry and cross-account failover status. `observed_ns` records the last binding observation. A confirmed restoration sets `restored_ns`, which is cleared on reassignment or invalidation. An empty account invalidates a previous assignment. Expired rows are ignored and pruned while the writer runs.
- `binding_restores_5m` counts successful restores per five-minute interval and account hash for 90 days. The first upgrade imports any confirmations still present in the binding snapshot. Earlier history can be incomplete. Subsequent requests on a warm binding do not increment the counter.
- `routing_5m` separates evaluations, host outcomes, matched executions, quota recoveries, startup waits, restore lookups, returning assignments, serving-account switches and failed attempts. A successful return on the same account can happen without a confirmed restore. Silent chats are excluded from return counts.
- Switches include both accounts and the observed context on the previous account. A retry on the same trace can supply an error class. If evidence is insufficient the context is unknown. A temporary fallback and return can count twice without a permanent change.
- `cache_context_5m` keeps aggregate Claude follow-up counts and write tokens by model, evidence, start gap, parent linkage and previous TTL for 90 days.
- `usage_visits` retains a hashed session/model key, the last serving account hash, start and completion times and previous TTL category for up to one hour while recording. Only Statistics uses it. Pausing history resets comparisons. Execution traces and failure bodies stay out of SQLite.

- `cache_resumptions_5m` groups successful requests by the time between starts, account changes and previous cache lifetime. The in-memory comparison expires after seven hours.
- `pacing_5m` counts checks for each model. `worker_pacing_5m` holds aggregate reports from participating coordinators.

## Development and verification

### Build from source

Install Go 1.26 or later, a C compiler and Node.js. In the source checkout, run the tests and build the plugin.

```sh
make test
make build
```

Set `plugins.dir` to the absolute path of this checkout’s `dist` directory to load the local build. The setting applies to all plugins. Restart the proxy after rebuilding at the same path.

`make store-package` builds a store ZIP for the current platform. To run the isolated integration test, use `make integration CPA_SOURCE=/path/to/CLIProxyAPI-8.1.31` with Python 3.11+. The test uses fictitious accounts and a local HTTP server. A build overlay restricts the Go network dialer in the disposable host and plugin to loopback addresses.

### Testing with Claude Code

For an interactive check on macOS or Linux, run the following from the source checkout with Go, Python 3.11+ and the official Claude Code CLI installed.

```sh
python3 tests/claude_session.py
```

The launcher starts `claude` with a temporary [status line](https://code.claude.com/docs/en/statusline) for this invocation. It leaves authentication and network settings alone and sends no prompts. Use your normal interactive session. When Claude Code supplies `rate_limits` after a response, the helper reads only percentages and reset times. Repeated redraws of the same values do not create new readings. The test removes its temporary database on exit. This exercises the estimator for a single session. It cannot verify how a proxy chooses between accounts.

See the [worker pacing tests](docs/claude-pacing-plan.md#reproducing-the-tests) for isolated HTTP 429 tests and the [compatibility suite](docs/affinity-preference.md#local-verification) for session restore tests.

### Release packages

GitHub Actions builds and load-tests all six packages on pushes to `main`. To publish a release, update `pluginVersion` in `router.go` and push the matching `v<version>` tag. The workflow publishes the six ZIPs and a single `checksums.txt` once every platform passes.

[MIT license](LICENSE) · [CLIProxyAPI notice](LICENSE-CLIProxyAPI) · [Third-party notices](third_party/)
