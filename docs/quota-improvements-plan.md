# Measuring cache reuse and planning weekly quota

Proposed work against v0.5.6. Deliver each section independently. Start collecting
cache and routing comparisons early. A change to the live routing policy or the
production forecast requires a separate decision based on the results.

## Shared constraints

- Keep one production forecast for the headline, cards and coverage chart.
  Keep the current advisor, host eligibility, weekly reserves and session bindings.
- Use the existing SQLite history switch, retention and background writer. Store
  aggregate statistics only. Keep prompts, responses and raw IDs out of storage.
- Read older databases even with history paused. Readers never migrate a database.
  Missing observations must be distinguishable from measured zeroes.
- Keep database reads and extra simulations outside request selection and router
  locks. Benchmark dashboard polling and concurrent requests with history enabled.

## 1. Measure large cache writes on Claude follow-ups

**Question.** How often does a large part of the context get written again on
requests with and without a serving-account change?

Use the committed visit comparison in `switch_history.go` after deduplication
and before grouping in `usage_store.go`. Use successful, comparable Claude
follow-ups with a known session, model and usable token breakdown. Split the
results by same account or changed account and by elapsed time under 5 minutes
or from 5 to under 60 minutes. Keep the existing one-hour visit expiry.

Count a large write when cache creation is positive and at least as large as
fresh input plus cache reads. Use the existing token normalization. Report
eligible follow-ups, large writes per 100, raw counts and written tokens in
Statistics. Show sample size. Keep the label descriptive. The interval alone
cannot identify a cache expiry, and an account change cannot prove a cache miss.

**Acceptance.** Test first turns, exact 5- and 60-minute boundaries, separate
agents when identified by the host, missing counters, retries, out-of-order
completions and replays after reload. Old five-minute sums cannot backfill this
comparison. Earlier periods show unavailable data.

## 2. Calculate the pace that avoids weekly quota gaps

**Question.** What fraction of the current demand pattern fits into the next
168 hours with the balances and resets we have today?

Keep the long-run daily allowance after reserves. In Statistics add one estimate
per provider for each of the existing five- and seven-day schedules. Scale the
same demand curve uniformly. Hold the initial state, spending order, local
weekend boundaries, reset times and temporary releases fixed across trials.
Reuse `capacity.go`. Search for the highest factor with no unmet demand,
including gaps shorter than 15 minutes. Bound the search by all usable quota
plus replenishments divided by projected demand. Report the first shortfall at
the current pace and the estimated reduction needed, rounded conservatively.
This models weekly limits only.

Binary search works here because the spending order at each time is independent
of demand. With a higher factor each account receives at least as much demand
and keeps at most as much quota. Resets restore equal balances. Revisit this
assumption if the simulated routing order ever changes with the load.

**Acceptance.** A factor of one reproduces the existing simulation exactly.
Increasing demand cannot eliminate a shortfall. In the Friday fixture in
`capacity_workweek_test.go`, five points must last 22 hours until the reset,
including 12 active weekday hours. The factors are 5/22 for seven days and
5/12 for weekdays. Test zero demand, an empty pool, simultaneous resets,
daylight saving transitions and temporary releases.

## 3. Compare earlier resets without changing account selection

**Question.** How often would the next reset change the recommendation, and
how much usable quota actually expires?

At `preferBinding`, evaluate a second ordering over the same eligible candidates.
Consider only new binding decisions with at least two sufficient candidates
and known weekly resets. Preserve the 60-minute rule across applicable windows.
Prefer the earliest reset, then priority, then a stable tie break. Leave the
response to the host unchanged. Keep native deferrals and ambiguous ties separate
from known disagreements. Record aggregate counts without session identifiers.

Show actual unused quota estimated from readings near each reset alongside
the comparison. Separately, a weekly simulation can compare unmet demand and
unused quota under priority-first and reset-first spending. Label it as a
scenario. It cannot replay warm bindings, five-hour limits or model eligibility.

**Acceptance.** The same requests return the same advisor replies and restore
the same bindings with comparison enabled or disabled. Test unknown windows,
short budgets, ties, active reserves and concurrent selections. No forced moves.
Only consider a later controlled trial if unused quota recurs before gaps and
the simulation reduces unmet demand without increasing total gap duration.

## 4. Estimate the API equivalent of a Claude plan

**Question.** How much API-priced work has the proxy observed per full weekly
allowance for this model mix?

Build a separate diagnostic below Weekly plan lifetime. Match `quota_history`,
`quota_states`, `usage_runs` and `usage_5m` by account and time. Select at most
one continuous interval per account and weekly window with a stable plan, no
reset, reliable coverage and at least 20 percentage points of net usage.
Use complete five-minute buckets inside the interval. Discard samples with
missing prices, ambiguous model totals, uncovered time or missing token data.
Use all models and the same offline `web/pricing.js` rates as Statistics.

Divide estimated API cost by the observed fraction of a weekly allowance.
Use the last 90 days across all models. Show the sample count, weekly median
and model mix from the first qualifying account-week per tier. Show the range
from the second and mark estimates preliminary until the third. Usage outside the
proxy can bias the estimate down. Rounding and timing can bias it either way.
Keep this estimate out of billing, tier weights, routing and the forecast.

**Acceptance.** A synthetic $400 of observed work across 40 percentage points
estimates $1,000 per week. Test a reset mid-bucket, a plan change, an unknown
price, a logging pause and external use. Changing the model filter must never
divide one model's cost by the entire account's usage.

## 5. Score a weekday and weekend profile in the background

**Question.** Does separating weekdays from weekends improve the forecast enough
to justify changing it?

Keep the current rolling 24-hour profile as the only production forecast.
Compare it with 48 hourly rates learned from the previous 28 days, grouped by
weekday versus weekend. Use a single stable clock for training and prediction,
initially UTC like the current hourly profile. Display timestamps locally.
Use covered time as the denominator. Preserve observed quiet periods and
exclude exhausted pools, unknown intervals and policy changes that cannot be
reconstructed. Fall back to the baseline for poorly covered hours and report
the share of hours that used the new profile.

The in-memory history is only about a week long. Derive longer aggregates
from SQLite in the background, using historical reserves and only information
available at the forecast origin. Save each candidate projection alongside
the original in a separate table keyed by provider, origin hour and horizon.
The existing `capacity_forecasts` primary key cannot hold two methods at once.
Keep the same 90-day retention. Never reconstruct old predictions from later data.

**Acceptance.** Score both methods against the same observed pool balance at
6, 12 and 24 hours. Use the existing mix checks, five-minute timing tolerance
and reset exclusions. Show mean absolute error in pool percentage points,
signed error and paired sample counts, including a weekday/weekend breakdown.
Test missing days, sparse weekends, policy changes, a restart and an old
read-only database. Future observations must never change a stored forecast.

**Proposed decision rule.** Review after at least four weeks of paired results
covering both weekdays and weekends. Require at least 5% lower mean absolute
error on two of three horizons, and no increase above 0.5 percentage points on
the remaining horizon or in the weekend breakdown. Ties at zero do not count
as improvements. Keep the current forecast when coverage is inconclusive.
No automatic promotion.

## Delivery and verification

1. Ship the diagnostic counters in 1 and the read-only comparison in 3 early
   so observations accumulate while the other features are built.
2. Add the pace calculation in 2 and the paired measurements in 5. The latter
   can collect data while the cost diagnostic in 4 is evaluated.
3. Keep the statistics compact. Put assumptions and sample details behind a
   disclosure. Keep extra reserve refreshes, reopening delays and forced moves
   outside these five changes.
4. Run `make test` and isolated `make integration` against the standard and
   restore-patched hosts. Check the existing concurrent quota-wait scenario,
   binding restore, paused history and pre-upgrade data before any live rollout.
