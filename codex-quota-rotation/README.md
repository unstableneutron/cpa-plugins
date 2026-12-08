# Sol Ultrafast credential selection

In active mode, set `sol_ultrafast_ids` to a nonempty list of exact CPA
credential IDs eligible for Codex `gpt-6.2-sol` with `service_tier: ultrafast`.
Omit the setting to retain normal routing. Quota and host eligibility still
apply within the list. An incompatible pin requires a new session with full
context; an unavailable pool does not fall back to another credential.
Use per-turn scheduling, not experimental Codex duplex response steering,
which can retain a credential across turns without calling the scheduler.
# Codex and Claude quota rotation

This native CPA plugin is **report-only by default**. When explicitly enabled
in active mode, it prefers a sticky eligible credential for a supported Codex
or Claude request. It never administratively disables or enables a credential,
changes priority, resets cooldowns, or changes provider limits.

The compatibility target is `unstableneutron/CLIProxyAPI` revision `c17030730`
with the native C ABI and `GET /v8/management/credentials` passive quota contract.
On that host, advertising a scheduler changes the live selection path and can
shadow an existing scheduler even if `scheduler.pick` always returns unhandled.
In report-only mode this plugin does **not** advertise a scheduler; direct
`scheduler.pick` calls return `{"handled":false}` without inspecting input. The host
requires a capability to activate any plugin, so this one advertises a
management registrar with **no routes or resources**.

## Local configuration

For a local test host, build the plugin against this repository's Go toolchain:

```bash
mise exec -- go build -buildmode=c-shared -o /tmp/codex-quota-rotation.so ./codex-quota-rotation
```

Use `.dylib` on macOS. For a local CPA plugin test, the library ID is
`codex-quota-rotation`. Avoid putting management credentials in plugin YAML or
command-line arguments. Supply the already configured CPA management key to the
CPA process via `CPA_QUOTA_ROTATION_MANAGEMENT_KEY` using your local secret
injection mechanism. This is a management key, **not** a scoped read-only token;
only the plugin's use of it is read-only. The key is read on registration and
reconfiguration. The plugin does not set a CPA key, open remote management, or
request new upstream credentials.

```yaml
plugins:
  enabled: true
  configs:
    codex-quota-rotation:
      enabled: true
      observe: true                         # explicit opt-in; default false
      management_url: http://127.0.0.1:8317  # explicitly trusted CPA listener
      poll_interval: 1m                      # default 1m, minimum 10s
      max_age: 15m                           # default 15m, must be positive
      default_reserve_pct: 5
      account_reserve_pct:
        "codex/example.json": 7
      window_reserve_pct:
        "codex/example.json":
          weekly: 10
          300m: 3
```

`management_url` must be the local CPA listener, specified as an HTTP loopback
IP origin with an explicit port (IPv4 or bracketed IPv6). No hostname, proxy,
redirect, credentials in the URL, or alternate route is accepted. The observer
polls only that listener's unfiltered credential list, with a five-second
timeout and an 8 MiB response limit. It doesn't download credentials, call
any provider quota endpoint or inference API, or write CPA state. Invalid
configuration or a missing key stops any existing observer and prevents a new
one from starting. A dedicated Linux deployment package is separate from the
published plugin release set.

To stop polling on a running test host, first set `observe: false` while leaving
both plugin `enabled` flags true so CPA delivers the reconfiguration. If active,
also set `active: false` and remove `hard_floor_pct` before stopping. The
observer stops but the plugin remains registered. If desired, disable the
plugin or plugins globally **after** that reconfiguration. On the target host,
disabling a plugin directly can skip its callbacks while leaving its native
library loaded; it does not reliably stop an already running observer. Stopping
the test host also stops polling.

## Reading the report-only forecast

- A reserve is a **remaining** percentage, with the account-and-window override
  taking precedence over the account override, then the default. Allowed
  reserves are 0–100 inclusive. A fresh applicable window at **or below** its
  reserve is reported as `reserve_reached` and excludes its account from the
  forecast. Within the highest eligible priority tier, the forecast favors
  earlier resets in windows shared across the tier (weekly first), with
  credential ID breaking ties.
- Override keys are exact `id` values from CPA's credential list (the same
  identity as scheduler `Candidates[].ID`). Do not use `auth_index`, display
  name, email, or upstream account ID as substitutes. Treat these YAML keys as
  private. Missing or duplicate IDs cannot be matched.
- Credential-level quota only: `weekly` means exactly 10080 minutes, in either
  slot. Other windows use decimal minutes plus `m`, such as `300m`. A weekly
  window can be the primary. An absent or explicitly zero-length, all-zero
  secondary is not applicable. Incomplete or malformed present windows are
  unknown, not silently dropped. Model, additional, and code-review windows
  are outside this report's scope.
- Freshness uses each credential's own observation time, not the time the
  list was read. Elapsed resets do not imply replenishment; stale, missing,
  or expired readings stay unknown until CPA observes new data through normal
  traffic. The pool forecast uses CPA's listed priority and disabled state,
  not request-specific eligibility, model cooldown, weights, or affinity.
- Look for `codex-quota-rotation: pool-wide report-only forecast` in CPA logs.
  The report has a reason (`selected` or `no_eligible_account`), an opaque
  `selected_account` when applicable, counts for pool/disabled/unknown accounts
  and unmatched rows, and any fresh reserve hits by account alias and window.
  Aliases correlate reports only within the same plugin instance. The log
  excludes raw account IDs, email addresses, credentials, headers, quota signal
  values and raw response bodies. `pool observation unavailable` means no
  forecast was made for that poll; the reason is a sanitized error category or
  HTTP status. A management `401` or `403` stops polling to avoid repeatedly
  submitting a rejected key. An unchanged observer configuration does not
  restart polling. After correcting management access, toggle `observe` off
  and back on, or restart the test host, before expecting a new forecast.

## Active opt-in

**Preflight:** check the exact host revision and `/v8/management/plugins` for
effective enabled/registered plugins. Verify the actual installed builds'
registration manifests (or source corresponding to verified build hashes) out
of process. No other active build may advertise `scheduler`. A name/ID check
is not sufficient. `c17030730` silently calls the first registered scheduler,
does not try another after an unhandled response, and the inventory does not
expose scheduler capabilities. This plugin cannot automatically verify
exclusivity. If preflight is inconclusive, stay report-only. Recheck when the
plugin set or any build changes; do not disable unrelated plugins to make it fit.

After preflight, set `active: true` and `scheduler_exclusive: true` in the same
plugin config as `observe: true`. `scheduler_exclusive` is an operator
attestation, not a mechanism to take over another scheduler. Reserves are a
**soft** preference in active mode, not a block. `window_reserve_pct` for the
account and bucket takes precedence over `account_reserve_pct`, then
`default_reserve_pct`. Only shared windows and windows known to cover the exact
requested model participate. `300m` and `5h` both mean the five-hour bucket;
conflicting values for the two spellings are rejected. Effective weekly and
five-hour reserves taper toward 1% near reset. An optional
`hard_floor_pct` excludes a fresh applicable bucket at or below that percent
for this request only. Leave it out unless a hard floor is wanted. To return to
report-only, leave `observe: true`, set `active: false`, and remove the floor.

- Only Codex or Claude singleton routes with matching CPA candidates are handled.
  Normal HTTP paths may use CPA's mixed entry point even for a single provider;
  the plugin checks the full provider list. True mixed routes are unhandled even
  if only one provider remains eligible. Command Code, other/unknown providers,
  malformed requests and explicit host pins are also unhandled. If no applicable
  quota evidence is actionable, the host selects normally. If only some
  candidates are quota-blocked, they are excluded and an unblocked candidate
  with unknown/low quota may be used as a fallback. If evidence excludes every
  candidate, the plugin returns a request-scoped 429, with no upstream attempt.
- CPA first filters disabled, pinned, tried, ineligible and cooled-down auths
  for the requested model. The plugin selects only among CPA's offered IDs,
  across priority tiers. It retains an above-reserve selection instead of
  switching back merely because a higher-priority credential recovers. It does
  not pin the selection or replace CPA retry/cooldown logic. A bounded in-memory
  LRU (2048 entries) separates provider, exact route model and host-supplied
  caller/session identity where available. Requests without session identity
  share the caller/model scope except for allowlisted Sol Ultrafast. As of
  `0.1.0-quota.4`, a new Sol Ultrafast session prefers the earliest shared
  weekly reset among equally ranked, above-reserve accounts with fresh weekly
  data. Without a session ID, each request makes a new selection. Eviction,
  reconfiguration and restart can lose
  stickiness. Built-in session affinity does not run on handled picks.
- Evidence comes from the latest provider observations stored by CPA. Codex
  primary/secondary windows and Claude unified `5h`/`7d` are shared. The
  adapter also recognizes exactly named Codex Spark websocket additional
  evidence and Claude Fable `7d_oi` in a matching `model_quotas` entry, never in
  an unrelated model or inferred from a generic `429` or `Retry-After`. Aliased
  or unknown model buckets are left to CPA. Custom upstreams supplying these
  headers on Codex/Claude routes must be trusted. Path-less config API-key
  credentials are omitted by this host's inventory and have unknown quota.
- The bounded local inventory poll performs **only** a GET. It is not a
  provider quota probe or recovery check and does not renew observation times.
  A named, explicit provider denial with a valid deadline can remain blocked
  through that deadline even if an unrelated observation replaces it. The
  elapsed deadline is not proof of recovery; the old evidence becomes unknown
  until another eligible real request yields a fresh reading. An idle or
  host-cooled account may remain unobserved. There are no paid inference probes,
  credential downloads, management `api-call` proxy requests, quota resets, or
  automatic clearing of authorization, model support, billing or other blocks.
  The host's reset endpoints clear unrelated model/cooldown state and are not
  safe recovery mechanisms. This plugin does not alter model-level cooling or
  any host-configured quota behavior. Local GET failures keep existing evidence
  subject to its original time bounds; 401/403 stop polling and clear the active
  inventory, leaving picks unhandled until the observer is restarted.
- Advertising any scheduler moves local requests to CPA's legacy selector
  path, including unhandled or pinned requests. Unhandled preserves the
  configured selector but does not restore the fast path; performance and
  ordering/weighting can differ from report-only. Home-managed routing does not
  expose local scheduler picks. Use report-only if these host effects matter.

## Validation

`mise run test` runs deterministic collector, native manifest, scheduler and
policy tests. For an isolated native integration test, build this library and
the host binary from `c17030730` using their respective `mise` tasks. For example,
on macOS (use `.so` on Linux):

```bash
mise exec -- go build -buildmode=c-shared -o /tmp/codex-quota-rotation.dylib ./codex-quota-rotation
python3 -B tests/quota_rotation_active_e2e.py --host /path/to/cpa --library /tmp/codex-quota-rotation.dylib
```

The fixture uses stock CPA native callbacks and verifies real upstream picks
against loopback Codex, Claude and OpenAI-compatible stubs, including a scoped
429 and a mixed route. It mirrors inventory responses from fixture upstream
headers because the pinned host omits the configured fixture API keys from its
management list. It uses macOS `sandbox-exec` for loopback-only egress. On
Linux run the whole fixture in an isolated network namespace with only
loopback enabled and add `--isolated-network`. `--local-model` on its own does
not stop every CPA background network call. No real credentials are needed.
