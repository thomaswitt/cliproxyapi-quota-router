# Account preferences for new CLIProxyAPI session bindings

CLIProxyAPI added the [session binding advisor](https://github.com/router-for-me/CLIProxyAPI/commit/21ecb7150e52d8977b4c0b490ce4539336c34fad)
in response to [#9109](https://github.com/router-for-me/CLIProxyAPI/issues/9109).
Standard hosts through v8.1.28 retain the preview.

On registration and reconfiguration, the plugin negotiates schema 14 through 16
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

[CLIProxyAPI v8.1.30](https://github.com/router-for-me/CLIProxyAPI/releases/tag/v8.1.30)
introduced the schema 16 [session binding restorer](https://github.com/router-for-me/CLIProxyAPI/issues/9130).
Plugin v0.6.0-pre6 and later use this interface on official builds. Enable
native session affinity, SQLite history and routing for the provider. A
restart still ends open streams. The provider controls its own prompt cache.

**First upgrade from an older host.** Switch while chats are idle. The old
binding hashes cannot be converted to the host's new keys. Returning chats
may get a new account on their first request. Keep the existing SQLite
database for historical statistics and future restores.

1. **Save.** The host reports committed assignments for explicit sessions via
   `session_binding.restore.event`. A temporary fallback leaves the saved
   account intact. The writer batches changes every two seconds and flushes
   on normal shutdown. A crash can lose pending changes.
2. **Look up.** Native cache hits and parent lookups take precedence. On a
   miss, `session_binding.restore.lookup` can match one of up to 4,096 recent
   assignments. Its last activity must predate the host's start and fall
   within both the host timeout and one hour. Reloading the plugin leaves
   the host's start time unchanged.
3. **Confirm.** The plugin checks current candidates, limits and reserves.
   A missing quota reading alone preserves the original expiry and grants
   no access. During the first 30 seconds with automatic checks enabled,
   the plugin may suggest an otherwise eligible saved account while its
   first reading is pending. The [request waits for verification](../TECHNICAL-BACKGROUND.md#missing-readings-and-recovery).
   The host makes the final choice and falls back to normal
   selection on a miss. **Restored** counts the host's `restored` event
   before inference. A lookup alone never increments the count.
4. **Release.** `session_binding.restore.release` invalidates saved assignments
   for a scoped key, session, verified alias or account, even after restart
   with an empty native cache. Account releases respect model exclusions.
   While history is paused, SQLite receives no new binding events.
   Resuming history discards earlier saved hints to avoid reviving a
   session released during the pause.

The host's [opaque keys](https://github.com/router-for-me/CLIProxyAPI/blob/v8.1.31/sdk/cliproxy/auth/session_binding_restore.go)
include a scoped digest (`sbr1`) over caller, provider, routing model and
explicit session identity, plus session and verified alias digests (`sbs1`)
for releases. SQLite also keeps account and model hashes, timestamps,
expiry and cross-account failover status. Raw session IDs, prompts and
responses stay out of SQLite.

### Older hosts

The official v8.1.29 build reports decisions but has no restart lookup.
The [legacy v8.1.29 patch](patches/cliproxyapi-v8.1.29-binding-restore.patch)
still works with the original keys. This path learns from successful requests
and counts a restore only after a successful completion. A manual release on
the patched host can leave a saved assignment until expiry or replacement.

## Local verification

The compatibility suite runs the complete loopback test against each source
tree and checks its ABI before starting. Use a separate checkout for each row.

| CLIProxyAPI source | Schema | New binding advice | Outcome reporting | Restart lookup |
|---|---|---|---|---|
| v8.1.28 | 13 | No | No | No |
| 88bc4f75 | 14 | Yes | No | No |
| v8.1.29 | 15 | Yes | Yes | No |
| v8.1.29 with local patch | 15 | Yes | Yes | Yes |
| [v8.1.31](https://github.com/router-for-me/CLIProxyAPI/releases/tag/v8.1.31) | 16 | Yes | Yes | Yes |

```sh
python3 tests/compatibility.py /path/to/stock /path/to/advisor /path/to/observer \
  --restore /path/to/patched --official /path/to/CLIProxyAPI-8.1.31
```

The advisor-to-observer upgrade reuses the same SQLite database. The report
must show partial outcome coverage across the upgrade and zero restorations.
The returning chat follows the new host's normal account order even though
the previous account was saved. Adding `--restore` also tests the patched
host and the stock-to-patched upgrade. When both builds are supplied, the
suite also removes restore support and verifies that the historical
coverage remains visible without claiming new restorations. With both
`--restore` and `--official`, the suite also switches from the patch to
schema 16 and verifies that the returning chat learns a fresh assignment.

Use the official v8.1.29 checkout as the observer.
When changing from a preview to the stable build, keep the previous library
as a backup outside the discovery directory. The host can sort a preview
suffix after the stable filename. Verify the loaded version after reloading.

Run `make integration CPA_SOURCE=/path/to/CLIProxyAPI` against upstream source.
Set `QR_TEST_AFFINITY=1` only for the local prototype.
The test uses temporary files and loopback providers.

To test the legacy patch, use a clean, separate CLIProxyAPI checkout at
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
When both processes use the same restore protocol, a fresh chat picks A
while the returning chat stays on B for two requests with one confirmed
restoration. On schema 16 the test also releases the saved binding and
checks that the next request follows normal selection.

The plugin abstains for mixed providers, unknown accounts, incomplete inventory,
disabled routing and equivalent top choices. It uses only in-memory measurements.
The management status field `affinity_preferences` tracks evaluations, suggestions
and suggestions for a lower priority per provider since plugin startup.
On schema 15 and later the same field includes the host's best-effort outcome counts.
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
