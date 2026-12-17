# Account preferences for new CLIProxyAPI session bindings

CLIProxyAPI added the [session binding advisor](https://github.com/router-for-me/CLIProxyAPI/commit/21ecb7150e52d8977b4c0b490ce4539336c34fad)
in response to [#9109](https://github.com/router-for-me/CLIProxyAPI/issues/9109).
Standard hosts through v8.1.28 retain the preview.

On registration and reconfiguration, the plugin negotiates schema 14 or 15
with `session_binding_advisor` enabled when the host supports it. The native selector
invokes `scheduler.pick` when it needs a new binding or a lasting replacement.
It sends only the eligible candidates' IDs, providers and priorities.
The host resolves concurrent bindings and retains control over the final choice.
Existing session hits skip the callback. A full scheduler takes precedence.

Schema 15 in [CLIProxyAPI v8.1.29](https://github.com/router-for-me/CLIProxyAPI/releases/tag/v8.1.29)
adds the optional outcome observer proposed in [#9120](https://github.com/router-for-me/CLIProxyAPI/issues/9120).
The dashboard reports how often the host applied a recommendation, a concurrent
binding won, or no binding was made. The live counters restart with the plugin. Statistics keeps five-minute totals in SQLite and correlates delivered outcomes with usage by selection ID when available.
Reports can arrive late or be lost. An applied recommendation describes the
host's choice, even if the request later fails.

## Reproduce the problem

1. Enable fill-first, session affinity and rebinding on quota failures.
   Give eligible accounts A and B priorities 5 and 1 for the same model.
2. Start a session. Have a credential-scoped `request.intercept_after`
   veto A for the first request. B serves the request.
3. Remove the veto and repeat with the same session and model. The host
   can return to A because it bound A before the first veto.

A forecast should guide the first binding without failing an attempt.
Implementing a full scheduler would also make the plugin responsible for
decisions the host already makes about session affinity.

## Compatibility with the local v8.1.27 prototype

For hosts offering schema 12 or 13, the plugin replies with schema 12.
Only the local prototype sends `affinity_preference_supported`, which opts
into the earlier `affinity_preference` capability. The plugin never advertises
both capabilities at once.

## Restoring bindings after a proxy restart

The [local host patch](patches/cliproxyapi-v8.1.29-binding-restore.patch)
adds a separate lookup before a new account is selected. The official v8.1.29 build has no restart lookup. Reapply and test the patch when upgrading the host.
Switching back to an unpatched binary leaves the SQLite data intact.

1. Enable native session affinity, SQLite history and routing for the provider.
   The plugin learns assignments from successful requests. During a first
   upgrade, hot-load the plugin on the old host and let active chats send
   traffic before restarting. A silent chat may still have no recorded account.
2. The writer batches updates every two seconds and flushes on normal shutdown.
   A crash can lose pending updates. The key hashes caller scope, provider,
   routing model and explicit session ID. Token counts, pinned requests and
   inferred prefix matches are excluded. Older hosts cannot confirm every
   native binding, so the plugin skips ambiguous failovers.
3. On startup the plugin loads at most 4,096 recent assignments that predate
   the host process. The lookup expires at the shorter of the native timeout
   and one hour from selection. A plugin reload does not advance this cutoff.
4. Native cache hits and parent lookups take precedence. Only a currently
   eligible candidate can be restored. The plugin checks the current quota
   windows and reserve. The host resolves concurrent choices. A miss falls
   through to ordinary selection. A manual release is enforced in that host
   process but may leave a saved assignment until it expires or is replaced.

A missing quota reading alone leaves the saved assignment
and its original expiry intact. A temporary fallback can serve a request
without replacing that assignment. The host still owns the live binding.
A committed switch followed by a successful request can replace the saved account.

The dashboard's **restored** count requires both a confirmed native binding
and a successful completion. A later successful request on the same account
keeps the original `restored_ns` in SQLite. An out-of-order completion can
leave that timestamp missing. The assignment preserves account affinity.
Open streams end at shutdown and the provider controls its own prompt cache.

## Local verification

The compatibility suite runs the complete loopback test against each source
tree and checks its ABI before starting. Use a separate checkout for each row.

| CLIProxyAPI source | Schema | New binding advice | Outcome reporting | Restart lookup |
|---|---|---|---|---|
| v8.1.28 | 13 | No | No | No |
| 88bc4f75 | 14 | Yes | No | No |
| v8.1.29 | 15 | Yes | Yes | No |
| v8.1.29 with local patch | 15 | Yes | Yes | Yes |

```sh
python3 tests/compatibility.py /path/to/stock /path/to/advisor /path/to/observer --restore /path/to/patched
```

The advisor-to-observer upgrade reuses the same SQLite database. The report
must show partial outcome coverage across the upgrade and zero restorations.
The returning chat follows the new host's normal account order even though
the previous account was saved. Adding `--restore` also tests the patched
host and the stock-to-patched upgrade. When both builds are supplied, the
suite also removes restore support and verifies that the historical
coverage remains visible without claiming new restorations.

Use the official v8.1.29 checkout as the observer.
When changing from a preview to the stable build, keep the previous library
as a backup outside the discovery directory. The host can sort a preview
suffix after the stable filename. Verify the loaded version after reloading.

Run `make integration CPA_SOURCE=/path/to/CLIProxyAPI` against upstream source.
Set `QR_TEST_AFFINITY=1` only for the local prototype.
The test uses temporary files and loopback providers.

For the local restart test, use a clean, separate CLIProxyAPI checkout at
`v8.1.29`. From the plugin repository run

```sh
host=/path/to/CLIProxyAPI
patch="$PWD/docs/patches/cliproxyapi-v8.1.29-binding-restore.patch"
git -C "$host" apply --check "$patch" && git -C "$host" apply "$patch"
go -C "$host" test -race -run 'LocalBindingRestore|SessionBinding|SessionAffinityAdvisor' ./internal/pluginhost ./sdk/pluginhost ./sdk/cliproxy/auth
make integration CPA_SOURCE="$host"
```

Set `QR_MIGRATE_FROM` to an older compatible checkout for the first process
in a single integration test. The suite checks both hosts' capabilities.
With the local patch, a fresh chat picks A while the returning chat stays
on B for two requests with one confirmed restoration.

The plugin abstains for mixed providers, unknown accounts, incomplete inventory,
disabled routing and equivalent top choices. It uses only in-memory measurements.
The management status field `affinity_preferences` tracks evaluations, suggestions
and suggestions for a lower priority per provider since plugin startup.
On schema 15 the same field includes the host's best-effort outcome counts.
`binding_restores` tracks successful restores independently by provider.

## Acceptance cases

- With A projected to last 20 minutes and B 90 minutes, a new identifiable
  session prefers B. A warm session on A stays there while A remains eligible.
  If A is the last eligible account, A can still serve.
- When a quota failure forces a switch to C, the next request stays on C
  after A recovers. With quota-only rebinding, transient failure on A can
  use C for one request while preserving A's binding.
- Token counts, requests without session identity and existing binding hits
  skip the callback. Disabling the preference restores normal host order.
- Under the requested Claude policy, cap idle affinity at one hour even if
  the host timeout is longer. Codex follows the configured host timeout.
  Each session has its own clock. A child request never renews its parent.
- A new independent subagent chooses separately. A fork or ambiguous child
  inherits an eligible parent account. A child with an existing valid
  binding keeps it.

The last two cases need host support for expiry and child classification
before the preference callback runs. A candidate ranking alone cannot
change how the host resolves a cache hit.
