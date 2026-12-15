# Proposed account preferences for new CLIProxyAPI session bindings

This is a draft against CLIProxyAPI v8.1.25. The quota router currently
previews a preference. The official host still selects and binds the account.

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

## Minimal host change

1. Add an optional `SchedulerPreference Scheduler` in `sdk/pluginapi/types.go`.
   In `internal/pluginhost`, advertise `scheduler_preference` in `rpc_schema.go`,
   attach the existing `scheduler.pick` adapter in `rpc_client.go` and recognize
   the capability in `host.go`. A preference-only plugin leaves `Scheduler` nil.
   Keep `HasScheduler()` unchanged and give a full scheduler precedence.
2. In `scheduler.go`, add `PickAffinityPreference` using the active records
   and the same reload, cancellation and panic checks as `callScheduler`.
   Send only candidate ID, provider and priority. Omit session IDs, headers,
   request bodies, credential attributes and account metadata.
3. In both single-provider and mixed-provider paths in
   `sdk/cliproxy/auth/conductor_selection.go`, pass the optional callback
   through the selector context. Defer invocation until the native selector
   needs a new binding or an actual fallback.
4. In `sdk/cliproxy/auth/selector.go`, keep the full eligible set for
   binding, alias, parent and prefix lookups. Move the priority reduction
   into a lazy helper at the fallback sites in `SessionAffinitySelector.Pick`
   and its prefix matcher. Offer candidates across priority tiers after
   all native eligibility checks, before `highestPriorityAuths(available)`.
5. Accept a preferred `AuthID` only if it is still eligible. An empty,
   invalid or failed preference retains the original candidate set.
   Ignore rejection, exclusion and delegation directives. Respect request
   cancellation. Keep native reservation, selection and binding writes.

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
