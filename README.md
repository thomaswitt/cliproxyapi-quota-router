# Weekly Quota Router for CLIProxyAPI

Keep a weekly quota reserve on each Claude or Codex OAuth account. **Keep 20%** lets the proxy use up to 80% of that account’s weekly allowance. When the provider reports 20% remaining, new requests can fall back to another account.

## TL;DR install on macOS

The [v0.3.0 release](https://github.com/thomaswitt/cliproxyapi-quota-router/releases/tag/v0.3.0) includes binaries for macOS 13+, Linux, and Windows on both AMD64 and ARM64.

**Upgrading from v0.2.6?** Automatic quota checks and 90 days of local SQLite quota history are enabled by default. You can turn either off in the dashboard or set `auto_refresh: false` and `history_enabled: false` before upgrading. The [forecast](#quota-forecast) previews account preferences. CLIProxyAPI still chooses the account.

**1. Install the plugin.** Run this in Terminal. If you already use a different `plugins.dir`, set `plugin_dir` to that directory.

```sh
(
  set -e
  plugin_dir="$HOME/.local/share/cliproxyapi/plugins"
  case "$(uname -m)" in
    arm64) arch=arm64 ;;
    x86_64) arch=amd64 ;;
    *) echo "Unsupported Mac architecture" >&2; exit 1 ;;
  esac
  release="https://github.com/thomaswitt/cliproxyapi-quota-router/releases/download/v0.3.0"
  archive="weekly-quota-router_0.3.0_darwin_${arch}.zip"
  workdir=$(mktemp -d)
  trap 'rm -rf "$workdir"' EXIT
  cd "$workdir"
  curl -fsSLO "$release/$archive"
  curl -fsSLO "$release/checksums.txt"
  awk -v file="$archive" '$2 == file' checksums.txt | shasum -a 256 -c -
  mkdir -p "$plugin_dir/darwin/$arch"
  unzip -o "$archive" weekly-quota-router.dylib -d "$plugin_dir/darwin/$arch"
)
```

**2. Edit `cliproxyapi.conf`.** On Apple Silicon with Homebrew, open **`/opt/homebrew/etc/cliproxyapi.conf`**. For a custom Homebrew prefix, run `echo "$(brew --prefix)/etc/cliproxyapi.conf"`. If you start the proxy with `-config`, edit the file passed to that flag.

Add this top-level YAML block. If `plugins:` already exists, merge the settings into it and keep your existing directory, plugins, and account rules.

```yaml
plugins:
  enabled: true
  dir: "~/.local/share/cliproxyapi/plugins"
  configs:
    weekly-quota-router:
      enabled: true
      accounts: {}
```

**3. Restart and open the dashboard.** For Homebrew, run `brew services restart cliproxyapi`. Open **Weekly quotas** in the Management Center and enter your management key if prompted. [Open Weekly quotas on localhost](http://localhost:8317/v0/resource/plugins/weekly-quota-router/overview)

## Using a reserve

Click **Set reserve** or the existing reserve on an account. Leave it blank for unrestricted routing, enter **20** to keep 20%, or **100** to pause new requests. **Use reserve this week** unlocks the rest of the allowance until the provider’s weekly reset. **Restore reserve** ends the override immediately.

Each connection shows the remaining five-hour and weekly allowances and when each window resets. The five-hour balance explains how an account can run out while it still has weekly quota. The reserve applies only to the weekly allowance.

The dashboard uses quota headers from ordinary Claude and Codex responses when available. Click the refresh icon to check one account or use the button at the top to check the selected provider or all accounts.

**Automatic quota checks** are on by default, including after an upgrade. Each enabled Claude and Codex account with no reading gets a check after startup. The next check is scheduled independently for each account 45–75 minutes after a check or an updated weekly reading from traffic. Checks continue with the dashboard closed. A provider's longer `Retry-After` takes precedence. Set `auto_refresh: false` for manual checks and normal traffic only.

A quiet account keeps its last measured balance until the weekly reset. For example, an account last seen with 98% left and a 20% reserve can still serve requests. A measurement at the reserve keeps it blocked. Without a reading for the current week, a configured reserve blocks new requests until the next successful check. The dashboard labels older readings **Last known**. Individual account forecasts and granting a new exception require a reading less than five minutes old. Usage from other clients, in-flight requests and reporting delays can take the balance below the reserve between checks.

Quota checks use the account’s `proxy_url` first, then CLIProxyAPI’s `requests.proxy-url`, then the service’s `HTTPS_PROXY` and `NO_PROXY` environment variables. Set an account to `direct` to bypass proxies. If a configured proxy fails, the quota check reports an error.

The dashboard keeps active accounts at the top. Each keeps its place for 60 seconds after its last request finishes unless it becomes blocked or disabled. New activity joins the group without moving existing members. Other available accounts follow by priority, then blocked accounts by their earliest retry after all applicable limits clear. Higher priority breaks ties. Connections without a known retry time appear last. The display order has no effect on routing.

The lights, cards and timeline share this order. A light shows the domain unless multiple visible accounts share it. Green means serving, blue means up next and lavender means fallback. Yellow indicates a five-hour limit and red indicates exhausted weekly quota. Red takes precedence if both limits apply. Amber marks other blocks, including the weekly reserve. Gray means disabled.

Expand a limit on the account card to see when it was measured and how long it may last. Hover over the refresh icon or focus it to see the next automatic check. Dates use YYYY-MM-DD in your local time zone.

The 60-second chart colors concurrent requests by model. Each column shows the model mix at that second’s peak, and the legend shows how many are running now. Provider tabs filter the chart, 15-minute usage statistics and quota windows.

![Weekly quota dashboard with synthetic Claude and Codex accounts](docs/dashboard.png)

## Quota forecast

The dashboard estimates time to the five-hour limit and weekly reserve for each account. It highlights cutoffs less than an hour away. When the reset comes first, the estimate shows how many percentage points of usable quota may expire. **Forecasts are advisory on CLIProxyAPI 8.1.25.** The host binds a session before the plugin can veto a credential. The preview leaves host routing and session affinity intact. Existing weekly reserves still apply.

The **Preferred** badge marks the forecast's recommendation for new sessions. **Up next** shows the host's priority order. Hover over either badge or focus it with the keyboard for details. **Serving now** shows actual traffic. The card summarizes account availability in a single status line, taking model cooldowns into account.

The estimate needs at least three five-minute buckets covering ten minutes or more, an increase in usage, and a reading less than five minutes old. It uses changes in the provider's reported utilization over the last 24 hours, with a one-hour half-life. A reset, a decrease in utilization, or a gap of at least an hour starts a new trend. Forecasts use the same readings as the reserve.

The weekly pool estimate combines usage across accounts of one provider. It includes idle balances up to 75 minutes old, subtracts reserves and excludes disabled or paused accounts. The dashboard uses the relative Claude rate limit tiers from CLIProxyAPI as approximate weights for both consumption and capacity. These multipliers are estimates of weekly size. If comparable tiers are missing, the dashboard falls back to individual forecasts.

The pool averages consumption over a rolling seven days. The dashboard shows how much time was observed, starting with the history available. The estimate needs three five-minute buckets covering at least ten minutes. Unchanged readings overnight count as quiet time. Gaps over 90 minutes and intervals crossing a reset are excluded. Simultaneous use adds consumption while overlapping time counts once. A one-point correction within a week contributes its net change.

The projection uses this average until the first weekly reset. It does not predict specific hours of sleep or work. Five-hour limits and model restrictions can interrupt service sooner. A projected gap across all current account windows takes precedence when known.

### Forecast settings

The four switches in the dashboard update the plugin configuration. The defaults below apply to new installations and upgrades. Both providers retain their forecasts even if you disable their routing previews. Set the database path in the configuration file only.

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

**New sessions.** The preview considers available accounts for each provider in this order. The host still determines which models a request can use.

1. All applicable windows have at least 60 minutes left or reset first. Higher priority wins.
2. At least one window is unknown and none is short. Higher priority wins.
3. Any window has less than 60 minutes left. Prefer the longest time until the first cutoff, then the higher priority.

An explicitly absent window is ignored while the observation is fresh. A missing measurement for a configured reserve still blocks that account. The preview never excludes an account simply because it is running low. **Up next** continues to show the host order. For Claude the dashboard can suggest session affinity, a one-hour timeout and rebinding on quota failures. It reads only the routing section for these suggestions and leaves the host settings unchanged. The [upstream proposal](docs/affinity-preference.md) describes the host changes needed to apply preferences.

**SQLite history.** Use an absolute path or a path starting with `~/`. Turning history off stops database writes and keeps the current forecast running in memory. The database stays on disk. Re-enabling history resumes with new readings. It never writes readings collected during the pause.

While enabled, a background worker saves observations every 15 seconds and keeps 90 days of data. Each row contains a hash of the provider and account ID, window, reset time, utilization and observation time. The newest reading per five-minute bucket and reset wins. A storage error falls back to memory and is retried after a minute. Restored data can inform a trend but cannot unlock a reserved account.

The 15-minute usage details include cache reads, cache creation, tracked requests and observed account switches. A switch counts on the destination account when successive successful generations for the same provider, model and session use different accounts less than an hour apart. Requests missing session identity and late arrivals can leave gaps. Session identifiers are hashed in memory and never written to SQLite. A switch alone does not establish a cache miss.

## Testing with Claude Code

For an interactive check on macOS or Linux, run the following from the source checkout with Go, Python 3.11+ and the official Claude Code CLI installed.

```sh
python3 tests/claude_session.py
```

The launcher starts `claude` with a temporary [status line](https://code.claude.com/docs/en/statusline) for this invocation. It leaves authentication and network settings alone and sends no prompts. Use your normal interactive session. When Claude Code supplies `rate_limits` after a response, the helper reads only percentages and reset times. Repeated redraws of the same values do not create new readings. The test removes its temporary database on exit. This exercises the estimator for a single session. It cannot verify how a proxy chooses between accounts.

## Build from source

With Go 1.26+, a C compiler and Node.js installed:

```sh
make test
make build
```

Set `plugins.dir` to the absolute path of this checkout’s `dist` directory to load the local build. The setting applies to all plugins. Restart the proxy after rebuilding at the same path.

`make store-package` builds a store ZIP for the current platform. To run the isolated integration test, use `make integration CPA_SOURCE=/path/to/CLIProxyAPI-8.1.25` with Python 3.11+. The test uses fictitious accounts and a local HTTP server. A build overlay restricts the Go network dialer in the disposable host and plugin to loopback addresses.

GitHub Actions builds and load-tests all six packages on pushes to `main`. To publish a release, update `pluginVersion` in `router.go` and push the matching `v<version>` tag. The workflow publishes the six ZIPs and a single `checksums.txt` once every platform passes.

[MIT license](LICENSE) · [CLIProxyAPI notice](LICENSE-CLIProxyAPI) · [Third-party notices](third_party/)
