# Weekly Quota Router for CLIProxyAPI

Keep a weekly quota reserve on each Claude or Codex OAuth account. **Keep 20%** lets the proxy use up to 80% of that account’s weekly allowance. When the provider reports 20% remaining, new requests can fall back to another account.

## TL;DR install on macOS

The [v0.2.6 release](https://github.com/thomaswitt/cliproxyapi-quota-router/releases/tag/v0.2.6) includes binaries for macOS 13+, Linux, and Windows on both AMD64 and ARM64.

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
  release="https://github.com/thomaswitt/cliproxyapi-quota-router/releases/download/v0.2.6"
  archive="weekly-quota-router_0.2.6_darwin_${arch}.zip"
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

Click **Weekly reserve** on an account. Leave it blank for unrestricted routing, enter **20** to keep 20%, or **100** to pause new requests. **Use reserve this week** unlocks the rest of the allowance until the provider’s weekly reset. **Restore reserve** ends the override immediately.

Each connection shows the remaining five-hour and weekly allowances and when each window resets. The five-hour balance explains how an account can run out while it still has weekly quota. The reserve applies only to the weekly allowance.

The dashboard uses quota headers from ordinary Claude and Codex responses when available. Only a **Refresh quota** click contacts the provider’s quota endpoint. Refresh one account, the selected provider, or all accounts. A 429 pauses manual refreshes for that account until the displayed time. Trying again then takes another click.

After startup or a quiet period, a reserved account may show **Waiting for weekly quota**. Click **Refresh quota** on that account to resume routing if enough quota remains. Reserve decisions require a reading from the current weekly window that is less than five minutes old. Usage from other clients, in-flight requests and reporting delays can take the balance below the reserve.

Quota checks use the account’s `proxy_url` first, then CLIProxyAPI’s `requests.proxy-url`, then the service’s `HTTPS_PROXY` and `NO_PROXY` environment variables. Set an account to `direct` to bypass proxies. If a configured proxy fails, the quota check reports an error.

The dashboard lists connections serving requests first, then available connections in priority order. A connection with an exhausted five-hour or weekly window is listed by its earliest possible retry, after all applicable limits clear. Higher priority breaks ties. Connections that need a manual action and have no known retry time appear last.

The 60-second chart colors concurrent requests by model. Each column shows the model mix at that second’s peak, and the legend shows how many are running now. Provider tabs filter the chart, 15-minute usage statistics and quota windows.

![Weekly quota dashboard with synthetic Claude and Codex accounts](docs/dashboard.png)

## Build from source

With Go 1.26+, a C compiler and Node.js installed:

```sh
make test
make build
```

Set `plugins.dir` to the absolute path of this checkout’s `dist` directory to load the local build. The setting applies to all plugins. Restart the proxy after rebuilding at the same path.

`make store-package` builds a store ZIP for the current platform. To run the isolated integration test, use `make integration CPA_SOURCE=/path/to/CLIProxyAPI-8.1.18` with Python 3.11+.

GitHub Actions builds and load-tests all six packages on pushes to `main`. To publish a release, update `pluginVersion` in `router.go` and push the matching `v<version>` tag. The workflow publishes the six ZIPs and a single `checksums.txt` once every platform passes.

[MIT license](LICENSE) · [CLIProxyAPI notice](LICENSE-CLIProxyAPI) · [Third-party notices](third_party/)
