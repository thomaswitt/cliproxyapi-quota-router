# Weekly Quota Router for CLIProxyAPI

Choose how much weekly quota to keep in reserve for each Claude or Codex OAuth connection. The **Weekly quotas** dashboard shows which accounts are serving requests, which accounts are available next, and how much weekly quota remains.

![Weekly quota dashboard with synthetic Claude and Codex accounts, live requests, and quota windows](docs/dashboard.png)

## Install on macOS with Apple Silicon

The release targets CLIProxyAPI 8.1.18. Download the Apple Silicon ZIP and its checksum from [GitHub Releases](https://github.com/thomaswitt/cliproxyapi-quota-router/releases). To install v0.2.1 with the GitHub CLI, run these commands from an empty directory.

```sh
gh release download v0.2.1 --repo thomaswitt/cliproxyapi-quota-router \
  --pattern 'weekly-quota-router_0.2.1_darwin_arm64.zip' --pattern checksums.txt
shasum -a 256 -c checksums.txt
mkdir -p "$HOME/.local/share/cliproxyapi/plugins/darwin/arm64"
unzip weekly-quota-router_0.2.1_darwin_arm64.zip weekly-quota-router.dylib \
  -d "$HOME/.local/share/cliproxyapi/plugins/darwin/arm64"
```

Merge the plugin entry into your CLIProxyAPI configuration. A typical Apple Silicon Homebrew installation uses `/opt/homebrew/etc/cliproxyapi.conf`. If you already have plugins or weekly limits, use your existing plugin directory and preserve the existing `configs` and `accounts` entries. [Example configuration](config.example.yaml)

Restart the service after installation. For a Homebrew-managed service, run `brew services restart cliproxyapi`. Open **Weekly quotas** from the Management Center plugin menu. The dashboard can reuse a remembered management login from the same origin. If prompted, enter your **management key**. A key entered on this page is held in browser memory until you reload or close it. [Open the dashboard on localhost](http://localhost:8317/v0/resource/plugins/weekly-quota-router/overview)

### Load directly from a checkout

Run `make build` on the Mac that runs the proxy. Set `plugins.dir` to the checkout’s absolute build directory, such as `/absolute/path/to/cliproxyapi-quota-router/dist`. CLIProxyAPI searches both that directory and its `darwin/arm64` subdirectory. This setting applies to all installed plugins, so check that the other libraries you need can also be found there.

To update the running proxy from this checkout, place the new build in `dist` under a fresh filename such as `weekly-quota-router-v0.3.0.dylib`. Choose a higher version for each build. CLIProxyAPI 8.1.18 selects the highest version when no plugin-store version is pinned. Stage the copy with a temporary extension and rename it after the copy completes.

Save the build version in a comment in the active host configuration, for example `# weekly-quota-router build 0.3.0`. The local file watcher detects the changed file contents and rescans the plugin directory even when all settings are identical. The host can then load the versioned library in the same process, retaining its credential request counters. The new plugin instance starts its own activity history. Reload the browser after the new dashboard is served. If you reuse the currently loaded filename, restart the service to load its replacement.

## Set a weekly reserve

Click a connection’s **Weekly reserve** control and enter the percentage of its full weekly allowance to keep available. A **20% reserve** allows up to **80% usage**. When the provider reports 20% remaining or less, the proxy skips that connection. If the account currently has 35% remaining, another 15 percentage points are available before the reserve is reached. Usage from other clients on the account counts toward that threshold.

| Weekly reserve | Effect on new requests |
| --- | --- |
| Empty | Removes the local rule. The account can serve requests even if quota data is unavailable. |
| 0% | Allows the full weekly allowance until the provider reports exhaustion. A fresh quota reading is required. |
| Between 0% and 100%, including decimals | Skips the account once its remaining quota reaches or falls below the reserve. |
| 100% | Pauses the account. |

**Use reserve this week** allows the connection to use its reserved quota until the provider’s next weekly reset. A fresh reading identifies the window. You can revoke the override to restore the reserve immediately. The override survives a restart and expires at the reset. A reading for a different reset also restores the regular reserve. Provider throttling, model restrictions and billing settings still apply.

Rules are saved per credential ID in `plugins.configs.weekly-quota-router.accounts`. The stored `limit` field represents maximum usage, so an existing `limit: 20` still stops at 20% used and now appears as an **80% reserve**. Saving a **20% reserve** writes `limit: 80`. The dashboard uses `If-Match` when saving edits. If another tab changes the configuration, refresh the dashboard before retrying.

## Read the dashboard

Use the provider tabs to see the Claude or Codex connections. The selected view controls which connections, in-flight requests, 60-second history, request rate and weekly quota windows are shown.

**Routing.** Accounts with requests in flight appear first. Available accounts follow in routing-priority order. **Up next** and **Next fallback** identify the highest available idle tier for each provider. Tied accounts share a tier. CLIProxyAPI selects the account for an actual request using its model, session affinity, routing strategy and cooldowns. Blocked accounts show the reason for the block. The last successful model and timestamp help identify recent activity when the proxy is idle.

**Live activity.** The count shows requests currently in flight. A retry moves the request to its newly selected account. Each bar in the 60-second chart shows the peak number of simultaneous requests in that second, including requests that completed between dashboard refreshes.

**Account metrics.** The activity panel shows completed generation attempts per minute across the connections in the selected tab. Each connection shows its own successful and failed attempts over the last 15 minutes. During the first 15 minutes, the rate uses the elapsed observation time. The host can report more than one attempt for a client request, for example when it retries another provider credential. Expand the metrics for counts by model and the reported input, output, cached and reasoning tokens. Cached and reasoning tokens are breakdowns and can overlap the input and output totals.

**Time to first token (p95).** This estimates how long 95% of successful streaming attempts took to deliver their first token. It appears after at least 20 successful streams on that connection reported a positive time to first token within the observation window. CLIProxyAPI uses the first packet when it cannot identify a token event. The estimate uses the upper edge of a latency bucket. Activity and metrics cover traffic observed by this plugin instance and start fresh when it restarts.

**Weekly quota.** The remaining percentage and reset come from the provider. The marker on the quota bar shows the percentage you chose to reserve. The **Quota windows** timeline always shows the selected view’s 14-day schedule. Solid bars show observed windows inferred from reset times, dashed bars project the following week, and the vertical marker shows the current time. All dates use the browser’s local time zone.

## How enforcement works

The plugin discovers credentials at startup and typically samples enabled accounts every 90 seconds. **Refresh quotas** requests a fresh measurement. Claude supplies the account-wide `seven_day.utilization` value. For Codex, the plugin selects the `rate_limit` window with a duration of 604800 seconds. Quota requests use the account’s proxy setting or the process’s HTTP proxy environment and respect the provider’s HTTP 429 `Retry-After` delay.

Before an upstream attempt, the plugin checks the account CLIProxyAPI selected. Once the remaining quota reaches the reserve, the proxy skips the account and can try another eligible credential. An account with a reserve rule also waits for a new reading if its weekly window is unknown, the reset has passed or its reading is at least five minutes old. In-flight requests, measurement lag and usage from other clients can take the remaining quota below the reserve.

When every candidate is blocked locally, the proxy returns HTTP 429 for a reached reserve or HTTP 503 for missing fresh quota. If an attempted upstream also failed, its error can take precedence. The dashboard’s HTML, CSS and JavaScript are public plugin resources. Account data, quota refreshes and configuration changes require management authentication.

## Build and test

Use Go 1.26 or later, a C compiler and Node.js. The integration test also needs Python 3.11 or later and the CLIProxyAPI v8.1.18 source tree.

```sh
make test
make package
make store-package
make integration CPA_SOURCE=/path/to/CLIProxyAPI-8.1.18
```

The integration test runs an isolated host with three synthetic accounts and loopback provider fixtures. It exercises native loading, quota reads, fallback at the exact limit, streaming, cancellation, concurrent edits, override persistence and window rollover. The release library uses the Anthropic and OpenAI HTTPS quota endpoints. [CLIProxyAPI Management API](https://github.com/router-for-me/CLIProxyAPI/blob/v8.1.18/docs/management-api-v8.md) · [Request interceptors](https://help.router-for.me/plugin/request-interceptor.html) · [Plugin management pages](https://help.router-for.me/plugin/management-api.html)

## License

Released under the [MIT License](LICENSE). The release packages also include the [CLIProxyAPI notice](LICENSE-CLIProxyAPI) and [third-party license notices](third_party/).
