# Weekly Quota Router for CLIProxyAPI

Keep a weekly reserve on each Claude or Codex OAuth account. For example, keeping 20% lets the proxy use up to 80% before trying another eligible account.

## 1. Install the plugin

Use CLIProxyAPI v8.1.31, v8.1.33 or v8.1.36 with at least one signed-in OAuth account. On upgrade, move older copies of the plugin outside the plugin directory before restarting. A restart ends active streams.

**macOS 13 or later** · This downloads [v0.12.0](https://github.com/thomaswitt/cliproxyapi-quota-router/releases/tag/v0.12.0) and verifies its checksum. Change `plugin_dir` if you already use a different directory.

```sh
(
  set -e
  plugin_dir="$HOME/.local/share/cliproxyapi/plugins"
  case "$(uname -m)" in
    arm64) arch=arm64 ;;
    x86_64) arch=amd64 ;;
    *) echo "Unsupported Mac architecture" >&2; exit 1 ;;
  esac
  release="https://github.com/thomaswitt/cliproxyapi-quota-router/releases/download/v0.12.0"
  archive="weekly-quota-router_0.12.0_darwin_${arch}.zip"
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

**Linux and Windows** · Download the [release ZIP and checksums.txt](https://github.com/thomaswitt/cliproxyapi-quota-router/releases) for your OS and CPU. Verify the ZIP's SHA-256 digest. Under your plugin directory, place `weekly-quota-router.so` in `linux/amd64/` or `linux/arm64/`, or `weekly-quota-router.dll` in `windows/amd64/` or `windows/arm64/`.

**From source** · See [Build from source](TECHNICAL-BACKGROUND.md#build-from-source) for the development version.

## 2. Enable the plugin

Edit the file passed to `-config`. With Homebrew the default is `$(brew --prefix)/etc/cliproxyapi.conf`. Merge the following into your existing `plugins` section, preserving other plugins, rules and the directory you used above.

```yaml
plugins:
  enabled: true
  dir: "~/.local/share/cliproxyapi/plugins"
  configs:
    weekly-quota-router:
      enabled: true
      accounts: {}
```

Automatic quota checks and 90 days of local SQLite history are on by default. To opt out, set `auto_refresh: false` or `history_enabled: false` under `weekly-quota-router`. For [session restore](docs/affinity-preference.md#restoring-bindings-after-a-proxy-restart), enable native session affinity and keep history and routing enabled for that provider. See [config.example.yaml](config.example.yaml).

## 3. Verify and set a reserve

Restart CLIProxyAPI (`brew services restart cliproxyapi` for Homebrew). Open [Weekly quotas](http://localhost:8317/v0/resource/plugins/weekly-quota-router/overview) and enter your management key if prompted.

Under **Connections**, refresh an account and confirm its weekly balance and reset time. Choose **Set reserve** and enter `20` to keep 20%. Leave it blank for unrestricted use or enter `100` to pause the account.

If Claude denies two quota checks in a row (HTTP 401 or 403), automatic checks pause for that account. A renewed login or a successful **Refresh quota** from the account details [resumes checks](TECHNICAL-BACKGROUND.md#claude-access-and-request-warnings). **Refresh all** skips paused accounts.

If readings fail, check outbound HTTPS access to `api.anthropic.com` and `platform.claude.com` for Claude or `chatgpt.com` for Codex. See [quota checks and recovery](TECHNICAL-BACKGROUND.md#connections-and-quota-checks).

## Optional project statistics

Keep SQLite history enabled, [install the bundled SessionStart hook](docs/projects.md#enable-a-private-registry) in your personal Claude Code settings and set `project_registry_dir` to the same private directory. Start Claude Code inside a Git repository and send a request through this proxy. Open **Projects** next to **Statistics** to see usage by repository. Worktrees share a project.

[Worker groups and issue numbers](docs/projects.md#other-launchers) require extra metadata from a compatible launcher. To show [GitHub titles, open or closed status and parent issues](docs/projects.md#github-titles-and-parent-issues), schedule the optional `quota-issues` helper for selected repositories. When upgrading, start the updated plugin once before replacing the helper. Leave the registry unset to keep the standard dashboard.

For **Projects → Progress**, add `--progress --board 1` to the helper command, replacing `1` with your GitHub project number. This opts into storing repository-wide issue titles and history, including work outside your local sessions. Check [setup and visibility](docs/projects.md#project-progress) before enabling it.

## Optional worker review

For registered workers, [install the review hooks and set `worker_review_dir`](docs/projects.md#pause-a-worker-after-a-claude-refusal) to stop follow-up requests after a confirmed Claude reasoning refusal. Run `quota-review list` to see current holds. **Statistics → Routing** and individual projects show past declines, including attempts before a hold took effect. Regular quota retries keep their existing settings.

## Optional Claude Code headers

**Use these only for a process pointed at your local CLIProxyAPI with the matching plugin loaded.** Leave shared settings and global `.env` files alone. The plugin removes these headers before forwarding. If you already set `ANTHROPIC_CUSTOM_HEADERS`, append one header on a new line. A reserve override excludes a pacing hint.

Both options use the caller scope of the proxy client key. If that key is already in Claude Code's user settings, this prints only its scope.

```sh
python3 - <<'PY'
import hashlib, json, pathlib
env = json.loads((pathlib.Path.home() / ".claude/settings.json").read_text())["env"]
key = env["ANTHROPIC_AUTH_TOKEN"].strip()
assert key
print(hashlib.sha256(b"cli-proxy-api:caller-scope:v1\0" + key.encode()).hexdigest())
PY
```

### Allow a client to use part of a reserve

Add `reserve_clients` under `weekly-quota-router` and reload the configuration.

```yaml
reserve_clients:
  Claude: "<caller scope>"
```

Under **Connections → Reserve access**, select **Claude**, the duration and the minimum percentage to keep. Set one header for that process.

| Value of `ANTHROPIC_CUSTOM_HEADERS` | Effect with a 5% minimum |
|---|---|
| `X-Override-Reserve: true` | Keep at least 5% |
| `X-Override-Reserve: 10%` | Keep at least 10% |

Any caller sharing the key can request the grant. Use separate keys for isolation. [Grant limits and revocation](TECHNICAL-BACKGROUND.md#reserve-access-for-individual-requests)

### Resume work automatically after a quota error

**Off by default in v0.12.0.** When all accounts for the requested model are blocked and the router can confirm the earliest retry time, it sends HTTP 429 with `Retry-After`. Claude Code waits and retries the same request. This works independently of limits on starting new workers.

**1. Enable the proxy.** Under `plugins.configs.weekly-quota-router`, add the following settings using the [caller scope](#optional-claude-code-headers) above. Save the config and let CLIProxyAPI reload it.

```yaml
pacing_clients: ["<caller scope>"]
pacing_retry_after: true
pacing_long_retry_after: true
```

**2. Enable Claude Code.** For your own sessions in one repository, merge these keys into `env` in the main checkout’s `.claude/settings.local.json`. Keep that file out of Git. This also covers linked worktrees and interactive chats in the project. No shared `.env` changes are needed.

```json
{
  "env": {
    "CLAUDE_CODE_RETRY_WATCHDOG": "1",
    "CLAUDE_CODE_RETRY_WATCHDOG_MAX_WAIT_MS": "21600000",
    "CLAUDE_CODE_MAX_RETRIES": "10",
    "ANTHROPIC_CUSTOM_HEADERS": "X-Quota-Pacing: worker-long"
  }
}
```

The proxy can suggest up to five hours plus one minute. Claude has six hours per request, including retry delays. It may retry slightly after the reset. Keep the process running. A finished job needs a manual restart. A long wait can outlast the prompt cache. For [selected workers only](docs/claude-pacing-plan.md#long-waits-for-one-worker-group), set the variables at launch instead.

**3. Verify.** With history enabled at the default path, check the proxy after about 30 seconds.

```sh
jq -e '.expires_at > now and .hints_enabled and .max_retry_after_seconds == 18060' \
  "$HOME/.local/share/cliproxyapi/weekly-quota-router/pacing.json"
```

`true` confirms the proxy setting. **Statistics → Routing → Claude worker starts** shows actual retry responses. To stop new hints, set `pacing_retry_after: false`. Restore your previous Claude settings to stop extended retries.

To see whether the same prompt succeeded after a 429, add `"CLAUDE_CODE_GATEWAY_HINT_HEADERS": "1"` to the same private `env` block and start a new Claude Code session. [Gateway hints](https://code.claude.com/docs/en/llm-gateway-protocol#gateway-hint-headers) are optional. **Statistics → Routing → After a Claude 429** separates prompt recovery from worker completion. The latter requires a coordinator that [reports worker outcomes](TECHNICAL-BACKGROUND.md#tracking-recovery-after-a-429).

[Worker setup and rollout](docs/claude-pacing-plan.md#long-waits-for-one-worker-group) · [Technical background](TECHNICAL-BACKGROUND.md) · [License](LICENSE)
