# Pacing Claude workers when quota runs low

**December 20, 2026 · Observation by default.** This pilot requires a development build with worker pacing. The v0.7.0 release predates it. The router records recommendations by default. A coordinator reports outcomes only when configured to participate. Observation leaves worker starts, HTTP responses, reserve checks, session bindings and cache lifetimes unchanged.

When demand threatens to exhaust the pool, defer new workers first. This gives active sessions a chance to finish with their current context. If every eligible account is already blocked, the router can tell participating workers when to try again, before selecting an account. [Long waits](#long-waits-for-one-worker-group) require explicit opt-in on both sides.

## Operating the pilot

### Observation

With SQLite history enabled and `pacing_observe: true`, the router updates `~/.local/share/cliproxyapi/weekly-quota-router/pacing.json` every 30 seconds. A snapshot is valid for at most 90 seconds. When you specify a custom database path, the router prefixes the status files with the database filename. Set `pacing_observe: false` to stop the exchange.

The Vendis pilot uses `.claude/hook-state/v-loop/pacing-observe.json` in the main checkout. This private file (mode `0600`) takes precedence over environment variables. It can enable observation only.

```json
{"version":1,"mode":"observe","queue":"epic","model":"claude-opus-5-5"}
```

Set the file to `{"version":1,"mode":"off"}` to opt out. The coordinator reports aggregate counts and wait times in `pacing-workers.json`. The router skips reporting intervals that span a restart or a recording pause.

- **Statistics → Routing → Claude worker starts** shows coordinator activity. Jobs without a completion report stay open. An HTTP 429 alone cannot establish that a job ended.
- **Statistics → Cache & sessions → Cache use after a pause** shows what happened when sessions resumed.

A `reasoning_extraction` refusal is terminal. The host can report HTTP 400 internally even if the stream started with HTTP 200. The router records only the category `policy_refusal` and discards the explanation. The coordinator flags the refusal for review without automatically restarting the job or switching accounts.

### Separate controls for worker starts and HTTP responses

For automatic retries across your own project sessions, follow the [private Claude Code setup](../README.md#resume-work-automatically-after-a-quota-error). The coordinator can stay in observation mode. It can still report simulated starts while the proxy gives real retry times to opted-in clients. The coordinator's `mode` describes worker starts. The router's `hints_enabled` and `max_retry_after_seconds` describe HTTP retries.

To control starts or supply the header through the coordinator instead, back up the observation file and move it out of the active path. Set `VENDIS_QUOTA_PACING_QUEUE` and `VENDIS_QUOTA_PACING_MODEL` only on the participating coordinator.

- **Worker starts.** Set `VENDIS_QUOTA_PACING_STARTS=1` to defer new starts. Supply the measured cost per worker in `VENDIS_QUOTA_PACING_WORKER_RATE`, expressed in weighted five-hour quota points per hour. Without that estimate, the coordinator withholds at most one free slot per check.
- **HTTP responses.** Set `VENDIS_QUOTA_PACING_HINTS=1`. The pilot requires a local proxy, `pacing_retry_after: true` and an allowed caller scope in `pacing_clients`. A participating worker sends `X-Quota-Pacing: worker` for waits of up to 30 seconds.
- **Rollback.** Set either coordinator switch to `0` independently. Running workers retain their original environment. To stop the plugin from issuing new hints immediately, reload the router with `pacing_retry_after: false`.

### Watchdog and cache settings

The following shorter budget is suitable for brief outages. Skip this example when using the six-hour configuration.

```dotenv
CLAUDE_CODE_RETRY_WATCHDOG=1
CLAUDE_CODE_RETRY_WATCHDOG_MAX_WAIT_MS=1600000
CLAUDE_CODE_MAX_RETRIES=10
```

The watchdog gives each request **26 minutes and 40 seconds** to wait out eligible 429 and 529 errors. It can retry capacity errors beyond the limit of ten retries that applies to other transient failures. Claude Code has a separate `CLAUDE_CODE_RETRY_WATCHDOG_MAX_USAGE_LIMIT_WAIT_MS` setting for recognized plan limits. Test that case separately before setting a cap.

Check just these three effective values in the **actual worker process**. An older worktree may have a separate environment. Also check the calling tool's timeout and automatic resume rules. An active retry must never trigger a second worker for the same job.

Main agents and finalizers keep their one-hour cache. Subagents keep the default five minutes. Reusing the matching prompt prefix refreshes its [cache lifetime](https://platform.claude.com/docs/en/build-with-claude/prompt-caching). Measure from the previous request's start, including the time spent generating its response. A delay can outlast the remaining cache lifetime even when the delay itself is shorter than five minutes or one hour. Switching accounts or changing context can also cause new writes.

Local 429 responses never reach the model cache. Breaking a long outage into short retries cannot keep the cache warm. Avoid artificial keepalive requests.

### Long waits for one worker group

To limit long waits to one worker group, leave the header out of the project settings. Set both `pacing_retry_after: true` and `pacing_long_retry_after: true` on the router and list the authorized caller scope in `pacing_clients`. The router publishes the maximum supported delay in `pacing.json`.

| `max_retry_after_seconds` | Plugin behavior |
|---:|---|
| 0 | No hints |
| 30 | Short waits only |
| 18060 | One full five-hour window plus up to one minute of additional host cooldown |

The private observation file still takes precedence. Move it only when leaving observation mode. Apply the following settings exclusively to the participating coordinator. The worker start limit remains independent.

```dotenv
VENDIS_QUOTA_PACING_QUEUE=epic
VENDIS_QUOTA_PACING_MODEL=claude-opus-5-5
VENDIS_QUOTA_PACING_HINTS=1
VENDIS_QUOTA_PACING_LONG_HINTS=1
```

For a matching model, an approved local proxy and a current router snapshot, the launcher gives new workers the following environment. It appends the marker on its own line, preserves other headers and leaves the shared `.env` unchanged.

```dotenv
CLAUDE_CODE_RETRY_WATCHDOG=1
CLAUDE_CODE_RETRY_WATCHDOG_MAX_WAIT_MS=21600000
CLAUDE_CODE_MAX_RETRIES=10
ANTHROPIC_CUSTOM_HEADERS="X-Quota-Pacing: worker-long"
```

Six hours is the per-request budget, allowing for client jitter. If the first account can retry in 14 minutes, the response specifies about 840 seconds. An account added earlier can serve new requests. HTTP cannot wake an already sleeping Claude process.

Reload with `pacing_long_retry_after: false` to limit new plugin hints to 30 seconds again. CLIProxyAPI can still issue its own errors and retry guidance.

## Decision rules

The proxy observes limits and requests it actually serves. The coordinator tracks queued jobs, active workers and completions. Each controls its own part of the process.

| Situation | New workers | Running sessions |
|---|---|---|
| Sufficient capacity | Keep existing concurrency limits | Continue as usual |
| Reliable forecast of a shortage | Gradually defer starts | Keep serving with existing bindings |
| One blocked account with possible alternatives | Factor in remaining capacity | Allow normal host fallback |
| All eligible accounts for the model confirmed blocked briefly | Wait until the next check | Send a short retry hint to opted-in workers before streaming |
| Longer confirmed block | Hold new starts for the model until reassessment | If both sides opted in, wait until the earliest confirmed retry time. Otherwise leave error handling to the host. |
| Missing, stale or conflicting data | Apply no additional forecast restriction | Keep reserves, confirmed blocks and checks for missing quota readings in force |
| Unmarked chat, Codex, token counting or uncertain attribution | Outside the pilot | Continue as usual |

A specific model can be blocked while weekly quota remains. The dashboard distinguishes **available now**, **earliest retry** and **projected usage**. Only a successful request confirms recovery.

## Historical simulations

### How much warning did the forecast give?

| December 19, local time | First recommendation to slow starts | Simulated block | Lead time | Earliest retry |
|---|---|---|---|---|
| Afternoon | 13:35:30 | 14:48:30 | 73 min | 16:50 |
| Evening | 18:53:00 | 20:08:30 | 75 min | 22:10 |

The simulation reevaluated saved five-minute samples every 30 seconds and assumed Opus was registered. Timestamps correspond to simulation steps. From the first warning onward, estimated consumption had to fall by 58.0% and 58.4% respectively to avoid a gap. The earlier estimates of 44% and 41% covered each entire period of high demand. Without the historical queue and demand per job, we cannot tell how much deferring starts alone would have saved.

### Would a different account distribution help?

The replay covered two periods with a combined 18,633 successful requests in five-minute buckets. We estimated demand per session, assigned new sessions to accounts at random and let their demand decay with a 30-minute half-life. Each comparison used 1,000 simulated allocations with observed capacities and reset times held fixed. Max first became available at 12:10 and 17:30 respectively. With Max available from 17:15, the median time of the first simulated evening block would move to 19:57.

| Event | Midday | Evening |
|---|---:|---:|
| First observed block | 12:57 | 17:51 |
| Median first block with 75% of starts on Max | 14:41 | 19:02 |
| Both accounts exhausted | 14:48 | 20:08 |
| Next reset | 16:50 | 22:10 |

Holding both total demand and total capacity fixed leaves the pool-wide outage unchanged. Even assuming every token rewritten on an account switch could have been read from cache, the gain at average usage would be about eight and nine minutes respectively. These estimates use API list prices. Demand lost during the outage is unknown.

Avoiding the two-hour gap at the observed average load would require **44% and 41% less consumption** respectively through the reset. Deferred work stays in the queue.

## Retry experiments

### End-to-end checks

**Live model call.** An isolated Claude Code 2.1.353 process ran through the Claude Code MCP server in mcp-agents 0.51.0. A local fixture answered only the first attempt with the weekly reserve error, HTTP 429 and `Retry-After: 5`. The client retried after **5.458 seconds**. Only this second attempt reached the regular local proxy. Opus 5.5 returned HTTP 200 over SSE and the correct answer `8411` to `647 × 13`. The fixture simulated the rejection without exhausting provider quota or granting reserve access.

**Host interception.** In a separate loopback-only CLIProxyAPI v8.1.31 instance, a temporary plugin returned two 429s from `request.intercept_before`. Hints of four and six seconds produced intervals of **4.027 and 6.520 seconds**. The test provider received exactly one call and the client got its response.

On all three attempts the host saw the model name, path, test marker and a Claude session header. The canonical session key and an idempotency key were absent before account selection in this test. The host stripped the marker before contacting the test provider.

### Fifteen clients during a 15-second outage

We started 15 real Claude Code processes together using the [short-wait watchdog settings](#watchdog-and-cache-settings). A local test provider returned the reserve 429 during the block and a synthetic successful streaming response afterward. Times run from the shared start signal to the arrival of each client's first successful attempt. They exclude model execution. The peak counts successful retries in a rolling one-second window.

| First run | HTTP requests | 429s | Successful clients | Median | Last success | Peak in 1 s |
|---|---:|---:|---:|---:|---:|---:|
| No hint | 90 | 75 | 15/15 | 17.241 s | 18.800 s | 9 |
| 15 seconds for all | 30 | 15 | 15/15 | 17.378 s | 18.671 s | 6 |
| Staggered over 15–19 seconds | 30 | 15 | 15/15 | 18.905 s | 22.186 s | 4 |

Both hint strategies eliminated **80% of rejections** and **two thirds of all HTTP requests** in the first run. Staggering delayed the last success by about 3.5 seconds compared with a common deadline. Claude already adds jitter. Start with a shared delay based on the confirmed deadline and consider further staggering only if measurements show overload.

We repeated the run twice more with 15 simultaneous clients per strategy. All 135 calls succeeded. Each median covers 45 clients. The peak column gives the range across the three runs.

| All three runs | HTTP requests | 429s | Successful clients | Median | Last success | Peak in 1 s |
|---|---:|---:|---:|---:|---:|---:|
| No hint | 270 | 225 | 45/45 | 17.331 s | 18.903 s | 8–9 |
| 15 seconds for all | 90 | 45 | 45/45 | 16.835 s | 18.671 s | 6–8 |
| Staggered over 15–19 seconds | 90 | 45 | 45/45 | 19.115 s | 22.701 s | 4–6 |

The reduction in attempts was identical in all three runs. These samples are too small to draw general conclusions about speed. Every client recovered even without a hint. The coordinator must measure job completions separately to tell whether the watchdog prevents aborted jobs.

**Error type check.** Another 15-second outage using `rate_limit_error` in place of `weekly_quota_limit` produced 90 requests and 75 rejections without hints. With `Retry-After: 15`, it took 30 requests and 15 rejections. All 15 clients succeeded on exactly one retry. None arrived early. The median was 17.065 seconds and the last success arrived after 18.750 seconds.

The gateway handled all blocked attempts locally. Fewer 429s reduced gateway traffic. The tests did not measure savings in quota or cache writes.

### Three-second outage

All 15 clients also recovered in the shorter test. Request and rejection counts stayed the same in a repeat run.

| Strategy | HTTP requests | 429s | First median | Repeat median |
|---|---:|---:|---:|---:|
| No hint | 60 | 45 | 4.152 s | 3.906 s |
| `Retry-After: 3` | 30 | 15 | 3.429 s | 3.246 s |

**All 15 successful attempts arrived within one second of each other in both cases.** Limiting the provider's peak load requires separate concurrency controls.

### Watchdog limits

| Local provider test | Observed result |
|---|---|
| No hint, watchdog off | First retry after 0.539 s |
| 3 s and 7 s hints, watchdog off | 3.517 s and 8.582 s |
| Same hints, watchdog on | 3.160 s and 8.548 s |
| 60 s, watchdog off | Success after 64.868 s |
| 61 s, watchdog off | Stopped after the first 429 |
| 61 s, watchdog on | Success after 71.560 s |
| Two 429s with `CLAUDE_CODE_MAX_RETRIES=1` | Stopped after two attempts without the watchdog. Succeeded on the third attempt with it. |
| 8 s hint, 4 s budget | Retried after 4.006 s, then stopped. The server must enforce the block itself. |
| 18,000 s, watchdog off | Stopped after the first 429 |
| 18,000 s, budgets of 4 s and 8.5 s | Retried after 4.005 s and 8.505 s respectively. Another 429 ended the call. When the fixture allowed the second attempt through, the call succeeded. |
| 65 s, 6 h budget | Success after 71.934, 75.825 and 78.942 s across three runs |
| 301 s, 6 h budget | Success after 346.718 s, beyond five minutes. The test provider cannot measure real cache hits. |

The tests with an 18,000-second header establish that the watchdog budget takes precedence. We did not wait five hours in real time. With enough budget left, jitter and earlier failures can delay the retry well beyond the router's hint.

**Eleven consecutive 429s.** With `CLAUDE_CODE_MAX_RETRIES=10`, the watchdog enabled and a budget of 1,600,000 ms, the **twelfth attempt succeeded after 14 minutes and 57.851 seconds**. Each rejection included `Retry-After: 1`. Claude waited 136.449 seconds before attempt 10, 263.392 before attempt 11 and 363.853 before attempt 12. The last interval alone exceeded six minutes. The watchdog can exceed the normal retry count but may take a long time to notice a newly available account. Give the best available estimate on the first attempt. The test recorded 12 HTTP requests and exactly one successful synthetic model response.

Two shorter runs hit the caller's explicit timeouts of 115 and 400 seconds after eight and ten **total attempts** respectively. Check the outer timeout against the watchdog budget. The caller can end the session while Claude is still waiting.

The [Claude Code gateway protocol](https://code.claude.com/docs/en/llm-gateway-protocol#response-headers) specifies whole seconds. Without the watchdog, a value above 60 stops retries immediately. When the budget allows, the header sets a minimum delay. [Anthropic documents exceptions](https://code.claude.com/docs/en/errors#tune-retry-behavior) including certain spending limits, insufficient credits and `x-should-retry: false`. These results apply to the tested client version, error format and normal streaming mode.

## Implementation in six steps

### 1. Identify model-specific blocks

The block observed at 22:36 must be detectable even when the dashboard is closed.

- Collect only the required per-account and per-model signals in `usage.go` and `passive_quota.go`. A confirmed `rejected` status with a consistent reset time and `team_daily_limit_reached` establishes a daily limit. A disabled overage flag alone is insufficient. Track five-hour, weekly, reserve and model restrictions separately.
- For each eligible account take the latest applicable deadline. Across accounts take the earliest of those deadlines. In the evening replay Max could retry at 22:50 and Team at 00:09. Two other accounts were at reserve and three had exhausted their weekly quota. The pool's earliest retry was 22:50.
- Let the host choose when the candidate list is incomplete, permissions are unclear, aliases or exceptions apply, or another provider might serve the request. Honor the exact scope of explicit reserve access. Exclude requests with an override from the pilot.
- Reconcile rejections by observation time, model and reset. A delayed successful stream reporting 99% for the same window cannot clear a newer confirmed block just because it arrived later. Account for successes that started later, explicit releases and genuine window changes. Mark conflicting evidence as unknown.

**Host limitations.** The dashboard gets model blocks from the management view. In CLIProxyAPI v8.1.31, `host.auth.list` gives the plugin an aggregate status with `next_retry_after`, and `host.auth.models` lists registered models. Together these fields cannot prove which accounts are currently eligible. Verify which responses and callbacks the plugin receives in integration tests. Skip new block decisions if a reload leaves evidence incomplete. Keep management credentials out of the plugin. Leave HTTP hints in observation mode until the evidence is sufficient. Worker start controls can be tested independently.

**Acceptance checks.** Cover model A blocked while B remains free, a free second connection, a reserve exception, a daily limit with 51% of the five-hour quota left, different host deadlines, missing headers, delayed streams, restart and expiry across midnight.

### 2. Record recommendations before acting

Reuse the pool forecast in `five_hour_pace.go`, `five_hour_outlook.go` and `five_hour_options.go`. The short-term forecast uses the last 60 minutes with a 30-minute half-life and requires at least ten minutes of observation. Keep the multi-day forecast with daily cycles separate. Preserve weekly reserves and the calibrated Team weighting.

- Generate a compact, immutable snapshot in the background every 30 seconds, even with the dashboard closed. Avoid new database or quota queries in the request path.
- `gap_free_factor` is the share of the previous **consumption rate** that appears sustainable until `reduce_until`. A factor of 0.70 means reducing consumption by 30%. It says nothing about error rates or the number of seconds to wait. A missing factor leaves the forecast inconclusive. For a zero factor, check for a confirmed block separately.
- Check whether the forecast credits an account with capacity while that account is temporarily blocked for the model. A conflicting forecast cannot authorize an automatic intervention.
- Test against the historical load periods and the 22:36 block first. Treat missing starts and unserved demand in historical data as estimates. Record recommendations in `observe` mode for at least three complete five-hour windows under load, one reset and one real shortage.

**Acceptance checks.** Observation leaves decisions, bindings and HTTP responses unchanged. Opening the dashboard has no effect on measurements. Each outage can be traced to its cause, affected models and earliest retry.

### 3. Defer new workers before reserving a slot

For the first active pilot, give the coordinator read-only access to a limited local snapshot. Include observation and expiry times, data quality, reason for the block, earliest retry, first projected gap, `gap_free_factor` and `reduce_until`. Exclude account names and authentication files. Atomically replace the mode-`0600` file with the latest snapshot. History remains in SQLite. A snapshot expires after 90 seconds.

Read the snapshot before `WorkLoop::Spawn#plan_and_reserve`. Inside `Workers#with_spawn_lock`, recheck the snapshot and free capacity immediately before reserving a slot. Never sleep or make network requests under the lock. If the launcher defers a job, give the queue its next check time. Leave the slot unreserved and avoid creating a worktree, opening a terminal or changing the board. Manual suspension is independent and always takes priority.

#### Proposed pilot settings

1. Start limiting new work after two consecutive reliable forecasts show a gap within 90 minutes and a required consumption reduction of at least 10%. A confirmed block across all accounts for a model can halt new starts immediately.
2. Use the rate measured before intervention as the baseline. Subtract demand from interactive users, other applications and running sessions. For example, 100 units per hour at a factor of 0.70 allows 70. If existing work uses 60, ten remain for new work. If it uses 80, reducing starts alone cannot close the gap.
3. Estimate the new limit from the observed load of comparable workers. Without a reliable estimate, withhold at most one free slot per check. Let running jobs finish. If scarcity continues, gradually leave more slots vacant as they open. Within each priority, take the oldest job first.
4. A lower rate caused by the limit itself must not immediately reopen the queue. Track queued work, free slots, completed jobs and actual served demand together. Lift the restriction after three reliable forecasts without a shortage, or after confirmed recovery and reassessment. Allow one start first, then one more every 30 seconds up to the original limit.
5. Discard the extra restriction when its data becomes stale or invalid. An expired recommendation must never leave the queue paused indefinitely. Ordinary queue limits and confirmed quota blocks remain in effect.

**Acceptance checks.** Two competing coordinators can assign a slot only once. Manual suspension remains effective. Waiting never loses jobs. Limit the first pilot to one worker group and leave the global environment unchanged.

### 4. Bridge confirmed outages with HTTP 429

Enable this step only when there is enough evidence to evaluate eligibility for the model and all alternatives. It can be turned off independently of step 3.

- Require an allowed caller scope and a per-worker marker such as `X-Quota-Pacing: worker`. A user and a worker can share an API key. The marker grants no access. Ignore duplicate or invalid values and strip the marker via `ClearHeaders`, preserving other headers. Test all relevant host paths for accidental forwarding before rollout.
- Handle only ordinary Claude messages at `/v1/messages`, before account selection or the first response byte. Explicitly exclude `/v1/messages/count_tokens` because the later counting flag alone is insufficient in the early hook. Leave interactive sessions, other providers, unknown paths, internal calls and active streams alone.
- In `request.intercept_before`, take the latest confirmed deadline per eligible account. Include an exact-model rejection, a longer `Retry-After` on that rejection, any matching additional host cooldown and an enforced weekly reserve. Use the earliest of these per-account deadlines. A saved balance, generic cooldown or forecast alone cannot justify a delay.
- Round the remaining time up to whole seconds. Send a 429 with that value only if it falls within the permitted range. Never shorten a longer block to the cap or simulate it with a series of short hints.
- Finish each local rejection before account selection. Keep the per-account check in `request.intercept_after`. Requests can still fall back to a free candidate and retain the existing 503 handling for missing weekly readings.
- Preserve provider errors, including `x-should-retry: false`, insufficient credits, authentication failures and spending limits. Never add waits to synchronous plugin callbacks. The existing wait for missing readings stays capped at ten seconds across all candidates.

For a confirmed 15-second delay the response looks like this.

```http
HTTP/1.1 429 Too Many Requests
Content-Type: application/json
Retry-After: 15

{"type":"error","error":{"type":"rate_limit_error","message":"No account can serve this model yet. Retry in 15 seconds."}}
```

The retry time remains an estimate. Reevaluate all rules on each request, even if the client returns early. Use a fixed deadline so retries cannot extend the block. Avoid extra 429s solely to smooth traffic. Multiple concurrent requests can share a session ID. Guaranteeing a single retry per job would require a reliable identifier for that job.

**Acceptance checks.** A free alternative rules out a synthetic 429. A confirmed three-second block yields a short hint. Only explicitly opted-in `worker-long` processes can receive hints above 30 seconds. A local rejection creates no provider attempt or binding and changes no account cooldown. Never replay a stream that has already started.

### 5. Measure worker and cache outcomes

The first uniform-delay experiment with 15 workers produced 15 local 429s, 30 incoming HTTP requests, 15 successful responses from the test provider and 15 successful client calls. That test had no coordinator reporting actual job completions.

| Layer | What to count | Source |
|---|---|---|
| Worker | Deferred starts, time waiting to start, completed jobs, quota aborts, other aborts, open jobs | Jobs and status transitions in the coordinator |
| Proxy | One outcome per incoming HTTP request, including responses before account selection | `request.complete`, after verifying host coverage |
| Provider | Execution attempts, failures, successful retries within the same request | Usage and recovery measurements |
| Cache | Time to next served request, account changes, tokens written and read | Successful requests with usable token counts |

1. The usual tracking in `request_outcome.go` assumes a known account. Track early responses in a separate bounded record without an account. Verify that the host emits a completion callback for those responses. Count duplicate callbacks only once. If a callback is missing, count the generated hint separately from its unknown confirmation status. Never attribute it to the last account used.
2. `recovery.go` counts retries within a request sharing the same trace ID. A client retry starts a new HTTP request. To report a job completed after a 429, require the worker's completion report and a reliable link to the job. Sharing a session, minute or account is insufficient. Success after a wait alone cannot establish that the delay caused the recovery.
3. `switch_history.go` compares starts **less than one hour apart**. `usage_store.go` prunes visits accordingly. For possible five-minute cache expiry, `cache_health.go` also considers time since completion. The existing switch rate therefore misses returns after a 150-minute pause. Leave those statistics and binding lifetimes unchanged.
4. Track resumptions separately. When the session, model and caller are known, compare the previous **request start** with the next successful request's start. Group intervals into under 5 minutes, 5 to under 60, 60 to under 150 and 150 to under 180 minutes, then 3 to under 5 and 5 to under 7 hours. Show requests without a comparison separately. Distinguish total elapsed time from confirmed time in the queue. Avoid assigning an artificial order to concurrent or late completions.
5. For each interval count comparable requests, account continuity or switches, known cache lifetimes, large writes and tokens written or read. Keep mixed and missing lifetimes separate. A parent link can also indicate a fork. A time gap or large write alone cannot prove cache loss.
6. Keep the temporary mapping in memory and use a keyed hash specific to the process. Limit it to 4,096 entries and seven hours. This covers the six-hour wait budget plus time since the preceding request started. Eviction, missing identifiers and restarts leave the comparison unknown. Store only five-minute aggregates in SQLite for 90 days. Exclude raw identifiers, messages, responses, keys, headers and transcripts. When history is disabled, stop recording and clear the in-memory mapping.

**Acceptance checks.** Test intervals of 4:59, 5:00, 59:59, 60:00, 149:59, 150:00, 180:00, 300:00 and 420:00 (minutes and seconds). Cover long streams, concurrent turns, aborted jobs, duplicate or missing completion reports and plugin restarts. All outcome categories together, including unknowns, must equal the observed request count. Never display missing observations as zero errors.

### 6. Rollout and rollback

Compare completed jobs and how long users wait. The following thresholds are proposals for the pilot.

| Stage | Scope | Criteria for advancing |
|---|---|---|
| A · Observe | Replay historical events, then monitor real load | At least three complete five-hour windows under load, one reset and one shortage. No reviewed case would have produced a 429 despite a confirmed free candidate. |
| B · Defer starts | One worker group, no new HTTP responses | At least three comparable load periods with and without controls. No duplicate starts, lost jobs or indefinitely waiting entries. |
| C · Short hints | One test worker first, then up to 15 at once | All host and client tests pass. During a controlled 15-second block, 15/15 clients return with at most two requests each and no provider call before release. |
| D · Long hints | One new worker with a six-hour budget | Assess wait time, completion and cache use during real blocks. No premature aborts or incorrect 429s. |
| E · Expand | Only after reviewing results | No increase in quota aborts per 100 jobs. At comparable load, completions per hour fall by at most 5% and estimated cache cost per completion rises by at most 5%. Otherwise continue observing or disable the feature. |

- Match comparison periods by model mix, available capacity, time to reset and queued jobs. Report sample size, coverage, median and 95th percentile of wait time by group. Mark insufficient evidence as inconclusive. Omit the 95th percentile for fewer than 20 samples. Follow open jobs beyond the observation window. Compare costs only when enough data can be attributed to the pilot.
- Keep interactive sessions, manual suspension and existing routing unchanged. Disable the affected feature immediately after a single incorrect 429 with a free alternative, a leaked internal marker, a duplicate start or interference with a running stream.
- Start controls and HTTP hints have separate switches, both off by default. When disabling controls, reassess deferred jobs and release them within ordinary concurrency limits. Respect manual pauses. A hint already sent to a client cannot be withdrawn.
- Back up existing files before local installation. Test on an isolated host with anonymized real timelines, then hot-reload in observation mode. Verify the loaded version, running sessions, fresh measurements and rollback procedure. Keep the previous plugin available. New statistics tables must remain backward compatible. Publication is a separate step.

**Dashboard.** Show a line beside current requests on the homepage only during an intervention. For example, “2 worker starts waiting · Next check 22:50” uses an illustrative worker count and the retry time observed at 22:36. In **Statistics → Routing**, show deferred starts, additional wait time and completed jobs for the test group. Count proxy hints and worker aborts separately. Keep accounts and forecasts visible.

## Reproducing the tests

Run these commands from a development checkout that includes the worker pacing implementation and its test scripts.

The optional `tests/claude_retry_after.py` script requires Python 3.10 or later and `mcp-agents`, `node` and `claude` installed through mise. Each test starts the Claude Code MCP server with a temporary home directory and a local test key. All model responses come from a local fixture. The tests leave the running proxy alone and use no real model quota. Expect timing differences from client jitter.

```sh
python3 tests/claude_retry_after.py
python3 tests/claude_retry_after.py --burst 15 --outage 3
python3 tests/claude_retry_after.py --burst 15
python3 tests/claude_retry_after.py --burst 15 --pilot
python3 tests/claude_retry_after.py --extended
python3 tests/claude_retry_after.py --watchdog-budget
```

- The default test checks normal retries, 3- and 7-second hints, a retry limit of one with and without the watchdog, and the cutoff above 60 seconds.
- The burst test compares all three strategies over a 3- or 15-second outage. `--pilot` selects the pilot error message. With hints, each client must retry exactly once and wait at least the specified interval, allowing a 50-millisecond timing tolerance.
- `--extended` takes several minutes and includes the eleventh consecutive rejection.
- `--watchdog-budget` tests a five-hour header with and without the watchdog and a 65-second hint with a six-hour budget.

Repeat the boundary tests after Claude Code or CLIProxyAPI updates.

### Isolated host tests

The live Opus call was a one-time integration check. These repeatable tests use only local test providers. Set `CLIPROXYAPI_SOURCE` to a checkout of CLIProxyAPI v8.1.31.

```sh
python3 tests/integration.py "$CLIPROXYAPI_SOURCE" --pacing
python3 -B tests/integration.py "$CLIPROXYAPI_SOURCE" --pacing-claude
```

The isolated build fixes the host's randomized extra cooldown at five seconds so the provider's original rejection is still valid when the 15-second test starts. The running proxy retains its normal jitter. An aggregate deadline alone cannot revive an expired model block.

The `--pacing-claude` option requires Git and starts a real Claude Code process through MCP in a temporary linked worktree. Only the main checkout's `.claude/settings.local.json` supplies the four [retry settings](../README.md#resume-work-automatically-after-a-quota-error). This checks that the worker picks them up without a project-wide `.env` file.

In the first run, 89.8 seconds remained until release and the call finished successfully after 109.7 seconds. In the second, the test provider reported a reset after 30 seconds together with `Retry-After: 85`. Including the host's additional cooldown, 89.4 seconds remained at client startup. The call succeeded after 96.8 seconds. In both runs the provider saw exactly one successful call after the initial block. End-to-end times include process startup and the client's response.

The tests cover 15 clients making one successful provider call each after waiting, a nearly five-hour header without the corresponding sleep, removal of the internal marker and the absence of synthetic 429s when an alternative is available. For both streaming and non-streaming policy refusals, they verify one provider call per refusal despite a free alternative, no new block and two refusals recorded separately from quota failures.
