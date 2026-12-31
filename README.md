# CPA Mini Usage

A lightweight native CPA v8 plugin (Linux amd64) with **three tabs**:

1. **Quotas:** separate Claude / Codex / Antigravity sections showing five-hour / seven-day remaining percentages and resets. Each window displays **Used (observed)** and **Estimated total** side by side, with API-equivalent USD amounts on one row and tokens on the next. Used values include only requests observed by this CPA instance within that window, not official bills or activity from other clients.
2. **Requests:** retained request history by local date, provider and model mismatch, with server-side pagination, explicit model names, host-reported reasoning effort, total input/output, cache read/write, per-request estimated USD cost and timing, plus seven-day per-credential/model usage. Tokens use `k / m / b`; hover for full counts and full USD precision. No uncached-input column is shown.
3. **Scheduled wakeup:** dedicated tab for server-side 5-field Cron scheduling (default `0 6,11,16,21 * * *`) to lock 5-hour quota windows across enabled profiles, persisted in `wakeup.json` so schedules survive CPA upgrades and restarts without needing an open browser tab.

No React, no Node runtime, no separate web service, no automatic inference probes unless scheduled wakeup is explicitly enabled, no database process.

## Install

Download the latest Linux amd64 ZIP from [GitHub Releases](https://github.com/chilin11/cpa-mini-usage/releases), extract `cpa-mini-usage.so`, or build from source. The legacy binaries under `dist/` are v0.1.0 and should not be used:

```sh
CGO_ENABLED=1 go build -buildmode=c-shared -o cpa-mini-usage.so .
```

Only `abi_cgo.go` uses cgo, so `make test-nocgo` runs the Go tests without a C compiler and `make bench` measures snapshot cost.

Copy the `.so` into the CPA plugins directory (`plugins/linux/amd64/` or `plugins/`) and merge:

```yaml
plugins:
  enabled: true
  dir: plugins
  configs:
    cpa-mini-usage:
      enabled: true
      priority: 10
```

Restart CPA, then open **Mini Usage** in the plugin menu or:

`http://YOUR_CPA_HOST:8317/v0/resource/plugins/cpa-mini-usage/dashboard`

The dashboard automatically reuses the saved login from the **same-origin CPA management UI** (including its `enc::v1::` and `enc::v2::` encoded `cli-proxy-auth` storage). Log in there with “Remember password” selected. The plugin has no address/key inputs, never persists a key, and sends credentials only to the same-origin CPA Management API. Cross-origin management pages and memory-only logins cannot be reused without a host credential bridge.

### Data and persistence

**Save data** is enabled by default. Requests (including measured first-token time and total latency), quota snapshots, account identities, price cache, and the server-side setting are stored separately from the plugin under `data/cpa-mini-usage/`. Set `CPA_MINI_USAGE_DATA_DIR` to use another persistent directory; hover over the dashboard storage control to see its path. Replacing/upgrading the `.so` does not replace these files. Disabling persistence stops further usage/quota/price writes but never deletes existing saved history; enabling flushes current in-memory data. Recent request storage retains up to 35 days / 200,000 records. If the directory is not writable, the UI reports a storage error. Collection starts at installation time; prior request history is **not backfilled**.

For Docker, set the CPA working directory and mount one shared data directory. This plugin then needs no plugin-specific environment variable or mount:

```yaml
services:
  cliproxyapi:
    working_dir: /CLIProxyAPI
    volumes:
      - ./data:/CLIProxyAPI/data
```

With `CPA_MINI_USAGE_DATA_DIR` unset, this plugin writes to `/CLIProxyAPI/data/cpa-mini-usage` (`./data/cpa-mini-usage` on the host). The default is relative to the CPA process working directory, so verify it when using a custom image or `working_dir`. A custom `CPA_MINI_USAGE_DATA_DIR` still overrides the default and must itself be backed by persistent storage. Other plugins must use this shared directory or have their own persistent mounts; the shared mount cannot redirect arbitrary plugin paths automatically.

**Migrating an existing installation:** do not just remove the old environment variable or mount, as that would point the plugin at a different, potentially empty directory. Stop CPA to prevent writes, back up existing data, copy the old plugin data into `./data/cpa-mini-usage`, verify the copy, and only then switch the mount and restart. Before mounting `/CLIProxyAPI/data`, preserve any existing data already in that container directory; a bind mount hides its prior contents. Keep the old copy until the new installation and backups have been verified. A browser toggle cannot preserve files from a container that is deleted without a persistent mount.

If any existing history/settings/quota/price file cannot be fully read, the plugin enters **read-only protection** instead of replacing it with partial or empty memory. Valid records already read remain viewable and new requests can be tracked in memory, but no persistence writes or save-setting changes are allowed until the original files/permissions are backed up, repaired and CPA is restarted. Do not delete the files just to clear the warning. This protection cannot recover data removed with an unmounted Docker container; keep a fixed `CPA_MINI_USAGE_DATA_DIR` and its bind mount/volume. Atomic replacements use private temporary files and sync file contents before rename.

Full quota refresh covers every supported account (still limited to four concurrent provider reads). Equal-usage accounts and models use stable tie-breakers so unchanged snapshots do not reorder the dashboard.

### Added and removed OAuth accounts

Every dashboard `/data` sync reconciles the current `host.auth.list`, rather than only updating the enabled state of cached accounts. Newly listed Claude, Codex and Antigravity accounts appear immediately with a **refresh pending** message and unknown quota, and request an early all-account refresh without waiting for the normal 15-minute interval. If a full or individual refresh is busy, the pending discovery is retried on a subsequent dashboard sync; concurrent syncs cannot start overlapping full scans. After that attempt, normal periodic/manual refresh applies, including after failures; repeated polling does not repeatedly query a failed account. Single-account refresh remains restricted to the chosen known account. Credential or quota-read failures appear on that account and retain any previously fetched quota.

Dashboard sync and full refresh remove quota cards absent from a complete native CPA list, including the last card when CPA explicitly returns `{"files":[]}`. This removes only the active card and its single-account refresh state; request history, names, historical index mappings and saved forecasts retain their normal retention rules. With persistence disabled this changes memory only. Failed callbacks, null or alternate response formats, extra envelope fields (including pagination), disk-only records without runtime identities, and mixed or duplicate identities cannot authorize removal. Recognizable entries still participate in discovery. While provider reads are in flight, dashboard sync still discovers new accounts but postpones removal until a fresh idle sync or full refresh.

Host contract reference: CPA v8.0.22 [`auth_callbacks.go`](https://github.com/router-for-me/CLIProxyAPI/blob/67465884ca179a8f9098328d03a361b50003fdd7/internal/pluginhost/auth_callbacks.go) and [`HostAuthFileEntry`](https://github.com/router-for-me/CLIProxyAPI/blob/67465884ca179a8f9098328d03a361b50003fdd7/sdk/pluginapi/types.go). The native `{ "ok": true, "result": ... }` RPC success envelope is unwrapped to the unpaginated `{ "files": [...] }`; runtime records supply `id`, string `auth_index`, `provider`/`type`, name/email and disabled state. The host reads its live auth manager, not a plugin-maintained credential cache. Records without `auth_index` cannot be read by `host.auth.get` and are not guessed from filenames; the host's disk-only fallback can return such records when no runtime auth manager is available. This is source verification, **not a test against a deployed CPA or real OAuth credentials**.

If an account is still absent after upgrading, preserve the data directory and collect only: installed CPA/plugin versions; counts by provider of host-listed records and records with a nonempty string `auth_index`; whether the newly added record is present (a boolean, no ID/email/path); and `/data` account counts, `quota_refreshing`, completion time and fixed account/global error messages before/after one toolbar refresh. A 409 means another refresh is active: wait for it to finish and sync again. If the host itself omits the account, investigate CPA import/runtime registration; do not clear plugin history. Never share `host.auth.get` output, raw credential/list dumps, tokens, authorization headers or management keys.

### Response model observations

Request history defaults to today in the browser's local timezone. Select an inclusive start/end date to query retained history beyond the old 60-row snapshot and seven-day statistics; changing the provider, mismatch filter or page size resets pagination. The mismatch filter selects only `different`, never `variant` or `unknown`, and cannot prove model substitution. Retention is at most 35 days / 200,000 events and the UI shows the actual available range; collection is not backfilled. Pages exclude new arrivals until refreshed, expire after 15 minutes, and explicitly require requerying if retained records are removed. Request refresh remains GET-only and resets history to its first page; automatic sync keeps deeper pages stable. Credential/model statistics remain last seven days and do not follow the history date/mismatch filters.

The **Received reasoning effort** column persists only CPA's explicit `UsageRecord.ReasoningEffort` (`reasoning_effort` also accepted), with `host_usage` provenance. This is host-reported request-side configuration, not proof of upstream execution or a value inferred by this plugin from model suffixes or reasoning tokens. Missing/invalid values and old records show **Not provided**. See [history API and pinned host contract](docs/request-history.md) for pagination, timezone semantics and collection limits. Upgrading the plugin cannot recover fields absent from existing records.

The recent request model column shows the client-requested alias (CPA `Alias`, when supplied), the execution/usage model (`Model`, when different), and the upstream-declared response model (`ResponseModel`). CPA 8.0.22 already forwards these fields through `usage.handle`; newer builds may improve provider coverage. This plugin now retains the two observation names alongside the existing usage model in `events.jsonl`. Existing records and hosts/providers without a response declaration remain **unknown** and are not backfilled.

Name status is calculated from the execution/usage model and response declaration at snapshot time: **same name** (ignoring case), **name variant** (recognized thinking suffixes, provider paths, `-latest`, date snapshots or three-digit version suffixes), **different name**, or **comparison unavailable**. Variant classification is a naming heuristic, not a guarantee that two snapshots behave identically. CPA can apply additional executor-specific mappings without exposing the final outbound model in the usage callback, so a difference is diagnostic only, not proof of substitution. An upstream can also rewrite its declaration; a matching name does not prove authenticity. No inference probes or request/response bodies are stored for this feature. Pricing and credential/model aggregation continue using the original `Model`, never the alias or response declaration. Rebuild/reinstall the plugin and restart CPA while preserving the existing data directory; upgrading CPA alone does not update this plugin.

Matching execution/response names keep the response arrow line and same-name badge hidden to avoid duplicates; the full diagnostic names remain available in the model-cell tooltip. Variant, mismatch and unknown states stay visible, and a distinct requested alias still shows the execution/usage model separately.

### Request timing

The recent request table has a **Time** column with separate **First token** and **Total** lines in seconds, alongside **TPS = output tokens / total latency seconds**, following [CPA Manager Plus request TPS](https://github.com/seakee/CPA-Manager-Plus/blob/dbf61ddf438f399558722df3467355c42af9005d/apps/web/src/features/monitoring/model/eventRows.ts). This is request-average output throughput, including waiting, not pure decode speed; input/cache tokens never enter the numerator. TTFT is displayed independently and is not subtracted. Missing TTFT/non-streaming requests can still show TPS when total latency and output are available; failed requests, missing/nonpositive latency or output show unknown. CPA durations are nanoseconds internally, converted to milliseconds and displayed in seconds.

Audited benchmark definitions differ: [vLLM](https://github.com/vllm-project/vllm/blob/193922d6ff5f7e213eacadd3cb7dd96612b30ed3/vllm/benchmarks/serve.py) and [SGLang](https://github.com/sgl-project/sglang/blob/78218194adf0c6bef69aa6f71919751fee9f3834/python/sglang/benchmark/serving.py) calculate TPOT as `(latency − TTFT) / (output tokens − 1)` with a shared client timing basis; its inverse is post-first-token speed. [llama.cpp](https://github.com/ggml-org/llama.cpp/blob/10a60cf303566e10d6a7a2774c17d2085503d87b/tools/ui/src/lib/components/app/chat/ChatMessages/ChatMessageStatistics/ChatMessageStatistics.svelte) uses server-reported generation count/time. CPA 8.0.22 starts latency at reporter creation but may start TTFT at upstream transport and may fall back to the first packet. The plugin cannot derive an exact pure-decode interval from these two fields, so it does not pretend the subtraction is one.

### Quota reserve (Codex and Claude)

On an account card, open **Quota reserve** and save to opt in. New rules start with 30% remaining for seven days and no five-hour floor. Each field accepts 0 (off) or 1–99 (remaining percent). Either floor pauses normal CPA selection. Manual and scheduled plugin wakeups may spend reserved quota when existing wakeup checks allow it. The reserve does not disable the credential, spend a reset credit, or block direct chat. Only affected windows must recover. A successful provider sample showing 100% remaining or a confirmed new cycle above the floor releases that window. After restart, a missing configured window, or an expired snapshot (normal interval plus two minutes), routing and wakeups wait for a successful quota check. A transient failure does not invalidate a fresh reading. Disable both limits to remove the rule. Rules and holds persist in `reserves.json` independently of usage history.

This is a snapshot-based guard, not an exact cap. When CPA forwards [upstream response headers](https://github.com/router-for-me/CLIProxyAPI/blob/v8.1.32/sdk/pluginapi/types.go#L2278-L2279) in a usage callback, matching Codex window percentages or Claude unified utilization can pause routing sooner. Headers never release a hold and are not saved. Codex normally refreshes every 15 minutes and Claude every 30. If a usage callback lacks a usable reading for a protected window, a background recheck is due after 5 minutes (Codex) or 10 minutes (Claude). Within 15 percentage points of a floor, activity shortens this to 3 minutes for Codex or 5 minutes for Claude, even with headers. Within 5 points, Codex shortens further to 1 minute. The shortest applicable deadline wins across configured windows. These deadlines run from the last official read. Early checks do not pause routing; a local background check runs every 5 seconds to queue due accounts, respecting provider backoff. Delayed reporting, concurrent requests and ongoing streams can still cause overshoot. Refresh the account manually to check sooner. If every eligible credential is held, no candidate is available.

Use CPA 8.1.x and ensure Mini Usage runs before any scheduler that makes a final selection. It returns `Handled: false` with `ExcludeCandidates` across priority tiers; older hosts lacking exclusions (before 8.0.71), requests bypassing plugin selection and earlier final picks are not protected. See [CPA v8.1.32 scheduler chain](https://github.com/router-for-me/CLIProxyAPI/blob/v8.1.32/internal/pluginhost/scheduler.go#L18-L63) and [candidate filtering](https://github.com/router-for-me/CLIProxyAPI/blob/v8.1.32/sdk/cliproxy/auth/conductor_selection.go#L2835-L2865).

Management: `POST /v0/management/plugins/cpa-mini-usage/reserve` with `{"auth_id":"example.json","provider":"codex","five_hour":0,"seven_day":30}`. The response and `/data` account expose `reserve` with both limits and optional `five_hold` / `week_hold` (reset timestamp, `unknown` for a hold without a known reset, or `pending` for missing data). Removal returns `{"reserve":null}`.

### Account actions

Each quota card can manage its credential without switching to CPA's own pages:

- **Scheduled wakeup (5-hour window lock)** (disabled by default): open the dedicated **Scheduled wakeup** tab to configure a standard 5-field Cron schedule (default preset `0 6,11,16,21 * * *` for 6:00 / 11:00 / 16:00 / 21:00 daytime 5-hour windows, plus quick presets, a 5-hour cadence builder, timezone offset, and live next-run preview), optional post-reset auto-wakeup (sent 30 seconds after the observed reset, ignoring errored or stale quota snapshots), message text, per-provider model selectors, and flat per-account inclusion/test controls. Antigravity wakeup targets only the Gemini text-model group; old Antigravity Claude/GPT wakeup settings are ignored. Standalone Claude wakeup and normal quota monitoring are unchanged. Requests run server-side through CPA's native `host.model.execute` callback pinned to each enabled, non-excluded `auth_id` and `forced_provider` (never exposing OAuth tokens or falling back to other credentials), without requiring an open browser. Settings, anti-duplicate slot tracking and recent results persist to `wakeup.json` (`0600` atomic writes inside the independent data directory, e.g. `./data/cpa-mini-usage/wakeup.json`) so schedules automatically resume after CPA upgrades or restarts (keep the data directory mounted in Docker); if CPA is still initializing auth records during a scheduled slot, the slot rolls back and retries within the grace window instead of being dropped. A fixed Cron slot skips an account when recent quota confirms its 5-hour window is active and more than five minutes from reset. The skip records the existing reset time without sending a model request, refreshing quota, or adding an off-schedule retry. This check makes no additional pre-send quota reads. If the existing window cannot be confirmed or is close to reset, the usual send, verification, and retry rules apply. Manual wakeup is unchanged. Each enabled card on the Quotas tab also provides an individual **Wake** button, inline latest-wakeup status, and an inclusion toggle. Requires a CPA v8 host that supports `host.model.execute`; unit tests use synthetic host callbacks rather than live OAuth accounts.
- **Enable switch** (on = enabled) calls CPA's official `PATCH /v0/management/auth-files/status` with the saved same-origin management key, exactly like CPA's credential switch. One click flips it in either direction; while the request runs the switch shows the requested state and is locked, and a failure snaps back to CPA's actual state. Disabled cards show a **Disabled** badge with dimmed windows. Every snapshot re-reads CPA's live state, so changes made in CPA's own UI appear on the next sync.
- **Use reset** for Codex (shown when the official remaining reset count is positive and the account is enabled) opens a confirmation dialog. It reads the account's available credits (read-only `GET /backend-api/wham/rate-limit-reset-credits`) and lists them **earliest expiry first, credits without expiry last**, with the earliest preselected — the same order and default as the official Codex `/usage` picker. You can pick another credit; nothing is spent until **Use this reset**. Confirming spends exactly that credit via the official `POST /backend-api/wham/rate-limit-reset-credits/consume` with its `credit_id` (if the provider returns no credit details, the request omits `credit_id` and OpenAI chooses). Cancel, backdrop click and Esc close the dialog without spending. The OAuth token stays inside the plugin. Each confirmation sends a fresh random `redeem_request_id`; after a network/5xx failure, reopening the dialog only offers retrying the same id and credit, so the provider can answer `already_redeemed` instead of spending twice. One request per account may run at a time, there is no direct-HTTP fallback, and the account's quota refreshes afterwards. Outcomes `reset`, `nothing_to_reset`, `no_credit` and `already_redeemed` are explained on the card. CPA's own management center does not choose a credit (it omits `credit_id`).

### Claude saved limit resets

Open **Use reset** to see each active grant’s type, remaining uses and expiry. Credits without expiry sort last. A grant can have several uses; a saved grant is not necessarily usable now. Unusable grants remain visible with a sanitized reason; opening or canceling never spends one. [Claude’s official help](https://support.claude.com/en/articles/17007452-what-is-a-limit-reset) describes saved limit resets but does not guarantee the private OAuth protocol.

An additional reference for inventory counts is third-party CodexBar, pinned to [`7447bc77c2497323d9c41e40164ce705533493c8`](https://github.com/steipete/CodexBar/tree/7447bc77c2497323d9c41e40164ce705533493c8): [`ClaudeOAuthUsageFetcher.swift`](https://github.com/steipete/CodexBar/blob/7447bc77c2497323d9c41e40164ce705533493c8/Sources/CodexBarCore/Providers/Claude/ClaudeOAuth/ClaudeOAuthUsageFetcher.swift), [`ClaudeRateLimitResetCredits.swift`](https://github.com/steipete/CodexBar/blob/7447bc77c2497323d9c41e40164ce705533493c8/Sources/CodexBarCore/Providers/Claude/ClaudeRateLimitResetCredits.swift), and its [`OAuth inventory tests`](https://github.com/steipete/CodexBar/blob/7447bc77c2497323d9c41e40164ce705533493c8/Tests/CodexBarTests/ClaudeOAuthResetCreditsTests.swift) / [`grant semantics tests`](https://github.com/steipete/CodexBar/blob/7447bc77c2497323d9c41e40164ce705533493c8/Tests/CodexBarTests/ClaudeRateLimitResetCreditsTests.swift). This plugin has **not been verified with a real Claude account**; tests use synthetic credentials and responses only. Account/plan eligibility, OAuth scope and future protocol changes can make inventory unavailable. A CLI-shaped User-Agent does not establish eligibility.

The reset actions follow the Claude Code 2.1.331 OAuth contract. The CLI identity is pinned, not a compatibility guarantee; account eligibility and server version gates can change.

- Refresh and explicit inventory lookup use `GET /api/oauth/usage?cedar_ember=1` via `host.http.do`, without retries or direct-HTTP fallback. Ordinary usage still uses the original `GET /api/oauth/usage`. All Claude reset requests send the same Bearer token, `Anthropic-Beta: oauth-2025-04-20`, `User-Agent: claude-cli/2.1.331 (external, cli)`, JSON headers and `Cache-Control: no-store`.
- For Claude, `reset-credits` returns an opaque `confirmation_token` only when at least one grant is usable. Each token binds that particular list to its account, organization and usable grant IDs. When inventory omits a valid organization header, the plugin obtains it from `/api/oauth/profile` using the same OAuth credential. Another tab opening a new list cannot change this binding.
- Pass the original `confirmation_token`, `credit_id`, and `redeem_request_id` to `consume-reset`. The plugin rechecks the live profile before posting to `/api/organizations/{uuid}/reset_rate_limits`. A changed organization or expired/unknown binding returns `409 reset_account_changed` without spending. Terminal outcomes retire the token; for an uncertain outcome, retry only the same token, credit and request ID. Authentication failure (422), rate limiting (429), and a busy account (409) do not consume the binding. Both Codex and Claude reject live-disabled accounts before fetching credentials; Codex does not need a confirmation token.
- Bindings live only in memory for up to 30 minutes, with a maximum of 256 outstanding lists; oldest entries may be evicted earlier. Removing an account or restarting the plugin clears its tokens. Periodic snapshots and disk save counts/diagnostics, not tokens, grant IDs, provider labels or organizations.
- Only `cedar_ember.eligible: true` with a valid `grants` array can produce a count. At inventory-read time, sum the nonnegative integer `resets_left` of grants that are not paused, have started (`starts_at <= now`, if supplied), and have not expired (`ends_at > now`, if supplied). `paused` must be a boolean; an optional `resets_total` must be an integer at least as large as `resets_left`. Missing/null time bounds are open; supplied bounds must be readable RFC 3339 timestamps and not form a reversed/empty interval. The count deliberately ignores `usable_now`: this is saved inventory, **not a promise that redemption is currently allowed** or that all resets restore the same quota window.
- Missing, ineligible, malformed or failed inventory reads omit the count rather than inventing zero, and never replace/fail the successful ordinary quota read. Unlike CodexBar's lossy sibling parsing, this plugin conservatively hides the entire count if **any** grant is malformed; it does not present a partial total as a balance. More than 200 records or more than 50 currently available resets also stays unknown. A fully valid eligible inventory can report **0**, including an explicitly empty array or grants that are exhausted, paused, expired or not yet started. Automatic quota reset timestamps, extra-usage money, generic credits and speculative field aliases are never treated as Claude reset inventory.
- The derived count enters the existing `manual_reset_remaining` JSON field unchanged: unknown is omitted, while a known **0** remains explicit. When Claude inventory is unknown, `manual_reset_diagnostic` contains only one of the fixed states below. The diagnostic is omitted for known Claude counts and for every other provider; it never contains raw reasons, HTTP status/body text, grant IDs/labels or authentication information. JSON output also normalizes unrecognized cached diagnostic values to `unavailable`.
  - `request_failed`: the optional host request failed, including transport/callback errors or non-success HTTP status; no status text/body is exposed.
  - `cli_version` / `surface`: an ineligible response supplied that exact recognized gate. These are diagnostics, not instructions to retry or proof that a different identity will succeed.
  - `not_eligible`: `eligible: false` without one of those recognized reasons; missing, unknown or malformed reasons are collapsed here.
  - `unavailable`: a valid response omitted the inventory block or returned it as null, or a legacy cache has no diagnostic.
  - `invalid_response`: invalid JSON/root shape, missing/invalid eligibility, missing/invalid grants, malformed grants or a plausibility-limit violation.
- Count and safe diagnostic follow the existing quota cache and **Save data** setting, and reach the quota snapshot together. They are refresh snapshots, **not live expiry counters**, and can become stale. A successful ordinary refresh replaces both: unknown inventory clears a previous count and sets the new diagnostic; known inventory clears any old diagnostic. A failed ordinary quota/credential read skips inventory and retains the previous count/diagnostic together with previous usage, while reporting the ordinary quota error separately. Older Claude caches without a known count display `unavailable` until a successful refresh. Redemption tests use synthetic responses, not real accounts.

### Limits of estimates

- Percentages and reset times are read from the provider's **OAuth quota endpoint** and are not calculated from token counts.
- Actual tokens are captured from requests handled by **this CPA instance**, not requests made on other machines/clients directly to the provider.
- Estimated total tokens / dollars follow [CPA Manager Plus `estimateWindowUsage`](https://github.com/seakee/CPA-Manager-Plus/blob/dbf61ddf438f399558722df3467355c42af9005d/apps/web/src/features/accounts/model/estimateWindowUsage.ts): **usage observed at quota-query time × 100 / provider reported used percent**, with tokens rounded to integers and USD to cents. These are totals, not remaining values; no remaining fraction is multiplied. The official percentage still shows remaining. Current actuals continue updating separately; new requests do not clear a valid estimate and are not divided by a stale percentage. Each quota refresh re-pairs usage and percentage, and the tooltip shows the paired counts and timestamp. Estimated totals are floored at current known usage if it exceeds the old estimate. Estimates stop at the cycle reset. When no proportional basis exists, recorded previous-cycle actuals can be used as a labeled fallback only when consistent with current actuals. No usable history means no fallback; zero utilization cannot be extrapolated. Missing price in a later request makes current actual USD unknown but does not clear an already priced quota basis. This is an extrapolation, not an official cap or guaranteed balance.
- A valid forecast is retained per account and quota cycle when later quota progress is zero/unusable or prices are temporarily unavailable. It is labeled as the last valid estimate, not a newly inferred official percentage. Reliable new quota samples replace it; reset/changed cycle boundaries invalidate it. Cache is server-backed in `quotas.json` when Save data is enabled; disabling saving preserves prior files. Actual usage keeps updating and supplies a lower floor, but money/token counts alone cannot determine the official utilized percentage without a known cap.
- An unused **five-hour** window (official used percentage 0 and no requests observed in the current cycle) displays **$0 / 0 tokens** for both observed usage and estimated totals. Previous-cycle usage and cached forecasts cannot fill that zero state; it is not an estimate of the official cap. Once requests are observed, ordinary forecast rules resume. Seven-day forecast rules are unchanged.
- Prices refresh from `https://models.dev/api.json` every 6 hours. The normalized ordinary-input/cache-read/cache-write/output buckets follow [CPA Manager Plus cost accounting](https://github.com/seakee/CPA-Manager-Plus/blob/dbf61ddf438f399558722df3467355c42af9005d/apps/manager-server/internal/service/pricing/cost.go) and the CPA/CodexBar provider contracts: OpenAI caches are subsets of total input; Anthropic ordinary input/cache read/cache creation are independent raw classes. Explicit cache-read zero takes precedence over legacy cached tokens. Reasoning already included in output is not charged twice. Context price tiers use declared thresholds. Per-request and aggregate costs share the same backend calculation; missing models are unknown, not $0. Price books, service-tier metadata and historical coverage may differ from Manager Plus, so matching formulas do not guarantee identical amounts.
- Accounting corrections after the [latest gateway comparison](docs/magpie-accounting-fix.md): nonzero total-only usage and inconsistent cache buckets have unknown cost instead of a fabricated zero or clamped valuation. Request tooltips distinguish incomplete usage from missing prices. API context tiers retain all thresholds and inherit omitted fields from base rates; missing cache prices remain unknown when used, while explicit zero prices remain valid. Old single-tier price caches remain readable.
- **All requests, including Codex OAuth, use the same Standard API-equivalent valuation**, with the model's applicable context tiers. This provides a common basis for comparison with API-priced dashboards; it does not predict subscription deductions. No subscription-only base-rate exemption is applied. Request history, credential/model totals and quota-dollar forecasts share this calculation. Codex forecast caches from other pricing policies are invalidated and recalculated; raw token history is unchanged. Official quota percentages remain authoritative and the extrapolated USD amount is not a guaranteed subscription dollar allowance.
- All-account quota checks run every 15 minutes, with at most four account reads in parallel. Each quota card can refresh just its own credential; the toolbar button refreshes all. Different accounts can refresh concurrently with independent polling, completion and error state. Duplicate refreshes for the same account return busy, and full scans remain mutually exclusive with individual reads to avoid querying an account twice. Single-account reads do not advance the automatic full-scan schedule. The visible dashboard syncs cached snapshots every minute and updates countdown text every 30 seconds; these reads do not query the providers. Manual refresh polls completion every 2 seconds. Only read-only requests to known quota endpoints are made (GET, plus Antigravity's read-only quota-summary POST).
- Supports Claude OAuth, Codex OAuth and Google Antigravity OAuth; API keys do not expose subscription quota windows.
- **Antigravity** quotas are read like CPA's management center: read-only `POST v1internal:retrieveUserQuotaSummary` with the credential's `project_id`, trying `daily-cloudcode-pa`, its sandbox, then `cloudcode-pa`. Each shared-quota group (for example *Gemini models*, *Claude / GPT models*) gets its own 5-hour and weekly windows (`used = 1 − remainingFraction`); buckets without a valid fraction and other windows stay unknown. Each group's observed usage and forecast count only requests whose model belongs to that family (`gemini-*`, or `claude-*`/`gpt-*`), with separate forecast caches.
- **Antigravity valuation follows [sub2api](https://github.com/Wei-Shaw/sub2api) (`pkg/antigravity`, `billing_service.go`):** Gemini `usageMetadata` for every model, so ordinary input = prompt − cached (floored at 0), output = candidates + thoughts (CPA reports thoughts separately as `ReasoningTokens`; events recorded before this version recover them from `totalTokenCount`), cache read = cached, no cache writes. Prices come from models.dev's `google`/`anthropic`/`openai` catalogs: exact model id first, then the base id without a thinking-tier suffix (`-thinking`, `-high`, `-medium`, `-low`, `-minimal`, `-tiered`), then `-preview` for Gemini ids only listed as previews. Context tiers use the prompt size. Models without a catalog price (e.g. `gpt-oss-120b`) stay unpriced, as in sub2api. sub2api's time-limited promotional fallbacks are not replicated; the catalog's current price is used.
- If `usage.handle` is not dispatched by your CPA build, the quota still works but per-request stats cannot be collected. Upgrade CPA to a build with the usage callback fix.

### Security

Resource HTML is public by design; actual usage/quota data comes only from **management-key-protected** plugin routes. Upstream credential tokens and CPA management keys are not written to disk, emitted in API responses, or included in logs. OAuth lookups are restricted to known HTTPS hosts; reset-credit writes are restricted to the exact Codex consume URL or the Claude reset URL with a verified lowercase organization UUID, only after confirmation.

### Limitations

Registration and dashboard/API access are tested against the real CPA 8.0.22 Linux amd64 release in CI, but OAuth reads are not tested with your live accounts. Provider schemas may change. Actual account emails are shown only in authenticated data responses. Manual-reset remaining counts appear only from supported provider-specific count/inventory fields; missing or unusable inventory is omitted, never inferred from automatic-reset timestamps, extra-usage balances or generic monetary credits. See the Claude inventory and redemption limitations above.

### v0.1.1 registration fix (CPA 8.0.22)

Version 0.1.0 used an incorrect `github_repository` registration field. CPA requires
`GitHubRepository` and rejects the plugin when that metadata field is missing.
Refresh the plugin store source, upgrade to v0.1.1, enable the plugin, then restart CPA.
CI now tests registration, dashboard access, and management API authentication using
the real CPA 8.0.22 Linux amd64 release before publishing a new version.

### v0.1.2

Compact token counts, remaining quota, provider sections, actual account names without `.json`, model columns on recent requests, faster refresh feedback, and saved CPA login reuse. Manual-reset counts are hidden when unavailable.

### v0.1.3

Quota cards show the official remaining percentage first, the estimated USD value second at a similar moderate size, and readable compact tokens beneath it. Reset time is a days/hours/minutes countdown, with the full timestamp in a tooltip. Codex manual resets now use the official `rate_limit_reset_credits.available_count` field, with a read-only fallback to `/backend-api/wham/rate-limit-reset-credits` (`available_count`). This only lists remaining reset credits; the `/consume` endpoint is not permitted or called. Unknown counts remain hidden.

### v0.1.4

Simplified, shorter cards remove duplicate totals, badges, and explanatory paragraphs. Remaining percentage and USD stay at 22px, tokens at 14px. Reset bank appears beside the account name with an 18px bold count; unavailable counts remain hidden and explicit zero remains visible. Less frequent background refresh is silent, preserves unchanged content and focus, and keeps the last snapshot on temporary network errors while still clearing private data on logout/authentication failure. Fixed numerical tests cover per-million-token prices, cache read/write handling, missing prices, and percentage-based remaining-value arithmetic.

### v0.1.5

Per-account quota refresh buttons and less frequent 15-minute all-account checks. Only the changed account card updates; other cards keep their nodes. Refresh completion and failures are tracked independently for the selected credential. A Chinese/English selector initially follows the same-origin CPA management language when available, otherwise the browser language; an explicit plugin choice takes precedence and is remembered. CPA languages other than Chinese and English use English in the plugin. Labels, tables, alerts, accessibility text, and countdowns switch together. Reset counts use “可重置” / “Resets remaining”, with no Reset bank or Manual reset UI labels.

Recent requests additionally show first-token time and generation-phase TPS. A server-side Save data switch persists request history/timings, quota snapshots, pricing, and its own preference in an independent directory that survives plugin replacement. Both languages use token/tokens rather than “词元”.

The requests tab has its own GET-only Refresh requests button, never queries OAuth quotas, and shows 20 rows per server-side history page by default with 40/60-row options in a wider, compact table. First-token time is displayed in seconds. Cache accounting and explicit long-context price tiers are regression-tested against the public CodexBar/CPA contracts. CodexBar's [quota-window summaries](https://github.com/steipete/CodexBar/blob/main/Sources/CodexBarCore/CostUsageModels%2BQuotaWindows.swift) aggregate observed usage separately from official percentages; the remaining-token extrapolation here is not claimed to be CodexBar's official balance.

### v0.1.6

Remove the artificial 5%-used threshold: any positive utilized fraction with observed requests can produce a total-value estimate. Recent and credential tables display total input, output and cache read/write; the uncached-input column has been removed. Claude total input includes its independent cache classes; Codex total input already includes cache and is not added twice. TPS now follows Manager Plus request-average output tokens divided by total latency; first-token time is separate. Provider-native stored fields are unchanged.

Quota windows display observed used USD/tokens alongside estimated totals on aligned rows, following CPA Manager Plus quota extrapolation, rounding and forecast consistency rules. Forecast basis tooltips distinguish proportional forecasts from previous-cycle actuals. Recent requests have individual API-equivalent USD cost, calculated from the same prices as credential totals; missing prices remain unknown and fractional-cent requests retain readable precision. Narrow screens stack the five-hour and seven-day windows without separating used/total pairs. The recent request Time column displays both first-token and total latency in seconds; missing measurements remain independently unknown. Chinese/English labels switch together, and the original timestamp column is labeled Requested at.

The v0.1.6 replacement build moves refresh, language, and connection controls to the left-side toolbar below the tabs so CPA's top-right floating control does not cover the refresh button. Request refresh remains GET-only. Since the version number is unchanged, existing v0.1.6 installations may need a manual reinstall or `.so` replacement followed by a CPA restart; keep the data directory.

### v0.1.7

Publish the verified v0.1.6 replacement fixes under a new version so the CPA plugin store can offer an upgrade from installed v0.1.6. Includes Manager Plus estimated totals, per-request USD cost, request-average output TPS, removal of the uncached-input column, and left-side refresh controls that avoid the CPA floating control. Plugin metadata, dashboard badge, registry and release assets all use 0.1.7. Upgrade the plugin and restart CPA; keep the existing data directory and Docker persistent mount. No new accounting or storage changes in this version.

### v0.1.8

Keep actual usage live without clearing a valid forecast whenever new requests arrive. Quota-based totals pair observed usage with the quota-query timestamp, rather than dividing new requests by an old percentage. Last valid forecasts are retained per account and cycle when later progress is zero/unusable or prices are temporarily missing, with explicit bilingual basis/time tooltips. Reliable fresh samples replace them; totals stay at least as high as known actuals. Fully used quotas retain totals until reset, while a changed/expired cycle never inherits its cached forecast. Save data persists these forecast-only values in the existing independent `quotas.json`; restart restores them and disabling persistence does not delete history. Official remaining percentages are never inferred from token/cost counts. Upgrade to 0.1.8 and restart CPA without deleting the data directory.

### v0.1.9

Refresh the dashboard into a compact tech console with graphite/navy surfaces, a subtle grid background and accessible light/dark palettes. Official quota percentages use cyan at 26px; observed and estimated money shrink from 22px to 17px, with slate observed values and cool-blue forecasts (no purple). Token counts remain 14px and reset credits 18px bold. Tabs, left-side toolbar, cards, request tables and status badges share a clearer visual hierarchy; mobile windows stack without page overflow. No animations, external fonts or new controls. Functionality, markup, accounting, forecasts, authentication, refresh cadence and persistence remain unchanged. Upgrade to 0.1.9 and restart CPA, keeping the existing data directory and Docker persistent mount.

### v0.1.10

Fix concurrent individual quota refresh: different accounts now run independently in separate goroutines, with per-account frontend jobs, polling, completion and error state. A completed account can refresh again while another remains active; one account's failure does not interrupt others. Duplicate refreshes of the same account still return busy, and full refresh remains mutually exclusive with individual jobs to avoid duplicate reads. Out-of-order account poll responses cannot overwrite newer accepted snapshots; logout or changed login discards all old jobs. Keep the v0.1.9 cool-blue tech UI, accounting, forecast persistence and refresh cadence unchanged. Upgrade to 0.1.10 and restart CPA, preserving the data directory and Docker persistent mount.

### v0.1.11

An unused five-hour quota window now shows zero estimated USD and tokens instead of carrying previous-cycle usage or a cached forecast into the current window. The zero state requires official used percentage 0 and no requests observed in the current cycle; it is not an inferred official cap. Empty observed usage also reports a known zero cost rather than an unavailable amount. A bilingual tooltip explains the zero estimate without dividing by 0%. Actual requests resume the existing forecast behavior, and seven-day forecast rules remain unchanged. Upgrade to 0.1.11 and restart CPA, preserving the data directory and Docker persistent mount.

### v0.1.12

Record CPA's client-requested alias and upstream-declared response model alongside the existing execution/usage model. Recent requests show the response on a compact arrow line with an orange **Model mismatch / 模型不一致** badge when names differ, a separate variant label for recognized snapshot/name variants, and unknown when comparison data is absent. Bilingual tooltips explain that upstream declarations are not model-authenticity proof and the usage model is not guaranteed to be the final outbound model. Pricing and aggregation remain unchanged. Old history remains compatible but response names are not backfilled. Upgrade the plugin and restart CPA, preserving the data directory and Docker persistent mount. This release does not include fixes for the separately reported Compose/reinstall data-loss incident or guarantee compatibility with future CPA versions.

### v0.1.13

Hide duplicate response-model lines and same-name badges when names match, while retaining variants, orange mismatches, unknown states and full tooltips. Refine the graphite/navy tech dashboard with accessible light/dark surfaces, cyan primary metrics, cool-blue forecasts and compact tables. Add read-only storage protection after incomplete or corrupt history/settings/quota/price loads so partial memory cannot overwrite the original files; recovery requires backing up and repairing the files/permissions, then restarting CPA. Atomic file replacements use private synced temporary files. Full quota refresh now covers all supported accounts instead of stopping at 40, with the existing four-worker concurrency limit. Stabilize equal-usage sorting, reject nonfinite/negative costs and return HTTP 500 on snapshot encoding failure. Add storage, refresh, pricing-example and real-browser regression tests. Standard API-equivalent valuation and quota extrapolation rules are unchanged; they are not subscription billing or official dollar caps. Upgrade to 0.1.13 and restart CPA, preserving the data directory and Docker persistent mount. This protection does not recover files lost from a deleted unmounted container or establish the cause of the separately reported Compose/reinstall incident.

### v0.1.14

Add a [pinned Magpie usage/accounting audit](docs/magpie-usage-audit.md) covering token bucket semantics, API-equivalent valuation, quota extrapolation and CPA 8.0.22 callback limits. The report documents reproduced issues and suggested follow-up fixes; this release does not implement those accounting or forecast fixes. Runtime behavior remains the same as v0.1.13 apart from version metadata. Existing installations do not need to upgrade for the report alone. If upgrading, restart CPA and preserve the data directory and Docker persistent mount.

### v0.1.15

Fix unknown-cost handling for nonzero total-only usage and inconsistent cache buckets, without rewriting raw token history. Preserve all declared context-price tiers, select the highest applicable threshold and inherit omitted rates from base prices; explicit zero remains free, while a missing price for a used cache bucket remains unknown. Keep one Standard API-equivalent valuation for all requests, including Codex OAuth, so values can be compared with API-priced dashboards; this includes applicable long-context tiers and does not represent subscription deductions. Version Codex forecast caches to prevent retaining estimates from another pricing policy. Add bilingual accounting tooltips, regression tests and a [pinned gateway comparison](docs/magpie-accounting-fix.md). Upgrade the plugin and restart CPA while preserving the data directory and Docker persistent mount.

### v0.1.16

Manage accounts from each quota card: an enable switch (one click, via CPA's official `PATCH /v0/management/auth-files/status`, live state on every snapshot) and, for Codex accounts with remaining reset credits, **Use reset** with a 5-second second-click confirmation that spends one credit through the official consume endpoint with an idempotent `redeem_request_id`. Tokens stay in the plugin; there is no direct-HTTP fallback for the write. Accounting, forecasts and persistence are unchanged. Upgrade to 0.1.16 and restart CPA, keeping the existing data directory.

### v0.1.17

**Use reset** now opens a confirmation dialog instead of the two-click button. It lists the account's available reset credits earliest expiry first (credits without expiry last) and preselects the earliest, matching the official Codex `/usage` picker; you can choose another credit before confirming. The plugin reads the list through the read-only `/backend-api/wham/rate-limit-reset-credits` endpoint and spends the chosen credit with its `credit_id`; without credit details OpenAI chooses. Cancel, backdrop click and Esc never spend. After an ambiguous failure, the dialog only offers retrying the same `redeem_request_id` and credit. Accounting, forecasts and persistence are unchanged. Upgrade to 0.1.17 and restart CPA, keeping the existing data directory.

### v0.1.18

Google **Antigravity** OAuth accounts get their own quota section: one 5-hour / weekly pair per shared-quota group (Gemini models, Claude / GPT models) from the read-only `retrieveUserQuotaSummary` endpoint, with group-scoped observed usage and forecasts. Antigravity requests are valued with sub2api's rules (ordinary input = prompt − cached, output = candidates + thoughts, thinking-tier suffixes priced as the base model) using models.dev's Google/Anthropic/OpenAI catalogs. Existing Claude/Codex accounting is unchanged.

### v0.1.19

Denser quota cards for multi-provider setups: the quota page widens to 1360px and cards flow in a responsive grid (minimum 400px, so three per row on wide screens, two on medium and one on phones). Percentages, amounts, tokens and spacing are smaller (22/15/12px). Antigravity cards span the row with their quota groups side by side instead of stacked. About 40% less height at 1480px and 37% at 1024px for the same accounts. Accounting and quota logic are unchanged.

### v0.1.20

Query retained request history by browser-local dates, provider and model mismatch, with signed server-side pagination beyond the old 60-row / seven-day snapshot. Retention remains at most 35 days / 200,000 events, and aggregate statistics remain last seven days. Mismatch filtering includes only `different` and is not proof of model substitution. Persist the host's explicit `ReasoningEffort` with its source; missing and older records show **Not provided**, never a level guessed from model suffixes or token counts. Includes stale-response protection, error/retry handling, bilingual accessible controls and focused regression tests. Existing history files remain compatible. Upgrade the plugin and restart CPA while preserving the data directory and Docker persistent mount; this release does not backfill missing history or verify upstream execution levels. See [API and host-contract details](docs/request-history.md).

### v0.1.21

Recognize the CPA management UI's `enc::v2::` saved login format as well as the legacy `v1` format, fixing a possible sign-in prompt when a same-origin login is already saved. Credentials are still sent only to the same-origin management API. Upgrade the plugin and restart CPA, preserving the existing data directory. Cross-origin or unsaved logins remain unsupported.

### v0.1.22

Register the history GET route with CPA so the request history page can query retained events. Upgrade the plugin and restart CPA, preserving the existing data directory and Docker persistent mount.

### v0.1.23

Browse large account collections with search, status filters, sorting and pagination while retaining per-account actions. Request history now defaults to a rolling last 24 hours with empty date fields; selecting both dates still queries local calendar days. Pagination keeps a stable time anchor, and refresh starts a new one. Upgrade the plugin and restart CPA, preserving the existing data directory and Docker persistent mount.

### v0.1.25

Make account cards and the filter bar more compact, showing more accounts at once without hiding quota windows or account actions. Multi-group accounts no longer occupy a full row, and mobile layouts retain accessible controls. Upgrade the plugin and restart CPA, preserving the existing data directory and Docker persistent mount.

### v0.1.26

Arrange accounts from all providers in a shared responsive grid to avoid empty rows. Hide internal credential JSON filenames in account and request displays while retaining the original IDs for account operations. Upgrade the plugin and restart CPA, preserving the existing data directory and Docker persistent mount.

### v0.1.27

Group accounts into compact provider-specific vertical stacks, displayed side by side when space permits. Keep account names on one line with accessible full names, and preserve account actions and quota details. Sorting applies within each provider before shared pagination. Upgrade the plugin and restart CPA, preserving the existing data directory and Docker persistent mount.

### v0.1.28

When no plugin language has been explicitly selected, follow the same-origin CPA management language and respond to its changes; fall back to the browser language when CPA settings are unavailable. The plugin supports Chinese and English; other CPA languages use English. A manually chosen plugin language remains in effect. Upgrade the plugin and restart CPA, preserving the existing data directory and Docker persistent mount.

### v0.1.29

Separate account refresh from the enable toggle and reset-card controls to reduce accidental taps. Disabling an account now requires confirmation; cancelling does not change its status. Reset-card consumption retains its separate confirmation. Upgrade the plugin and restart CPA, preserving the existing data directory and Docker persistent mount.

### v0.1.30

Document the existing shared Docker data directory setup and add a focused cross-midnight quota forecast test. Runtime behavior is unchanged apart from version metadata; this release does not fix or establish the cause of reported low estimates. Existing installations do not need to upgrade for these changes alone. If upgrading, preserve the existing data directory and Docker persistent mount and restart CPA.

### v0.1.39

Add optional scheduled wakeup (disabled by default) to send a minimal message to each enabled, non-excluded profile via CPA's native `host.model.execute` callback (`auth_id` + `forced_provider` pinned) so 5-hour quota windows can be started and locked on schedule. Supports daily fixed times with explicit timezone offset, automatic post-reset wakeup with cooldown/stale-snapshot guards, per-provider and Antigravity-group model configuration, modal account exclusion controls, per-card manual wake/status strip, and post-wakeup quota refresh before completion. Settings and tracking persist in `wakeup.json` with read-only protection. Upgrade the plugin and restart CPA while preserving the existing data directory and Docker persistent mount.

### v0.1.40

Upgrade scheduled wakeup to standard 5-field Cron scheduling (default `0 6,11,16,21 * * *` for 6:00/11:00/16:00/21:00 daytime 5-hour windows, with backward compatibility for legacy `times` configs) and streamline the modal UI: one-click 5-hour presets, interactive start/interval/end/day Cron cadence generator, live upcoming-run preview, quick message buttons, and unified provider switches with dropdown model selectors (auto-populated from CPA account models plus custom input). Upgrade the plugin and restart CPA while preserving the existing data directory and Docker persistent mount.

### v0.1.41

Move scheduled wakeup into its own dedicated third tab (**Scheduled wakeup**) with a two-column layout, flat per-account inclusion/test controls, and a live persistence banner showing the exact `data/cpa-mini-usage/wakeup.json` path. Harden schedule continuity across CPA upgrades and restarts with a 5-second startup schedule check, automatic slot rollback when `host.auth.list` is transiently unavailable during CPA boot, and persisted wakeup tracking synced alongside the shared CPA `data` directory. Upgrade the plugin and restart CPA while keeping the persistent data directory mounted.

### v0.1.42

Refine scheduled wakeup feedback and model selection: distinguish exhausted accounts (100% used 5-hour/7-day window, CPA runtime cooldown/unavailable state, or HTTP 429 rate limits) with a dedicated amber `exhausted` (`额度已用完`) status instead of misreporting `failed` or missing wakeup models; render inline color-coded status dot badges (`OK`, `Quota exhausted`, `Testing…`, `Skipped`, `Failed`) directly on every account row in the wakeup tab; add a **Test all accounts** (`测试全部账户`) button (`force: true`) alongside **Wake now**; and rank lightweight chat models (`mini`, `nano`, `haiku`, `flash-lite`, `spark`, `luna`) ahead of heavy flagship models (`astra`, `opus`, `thinking`, `xhigh`, `pro`) while filtering out non-chat models on both backend and frontend dropdowns. Upgrade the plugin and restart CPA while keeping the persistent data directory mounted.

### v0.1.43

Limit Antigravity wakeup and account tests to Gemini text models. Older Antigravity Claude/GPT wakeup settings are ignored without resetting the schedule; standalone Claude wakeup and Google quota reporting are unchanged. Automatic selection prefers lightweight Gemini models registered to the selected CPA credential where the host exposes that catalog. After sending, the dashboard distinguishes a confirmed Gemini 5-hour quota window from an unconfirmed one and shows the observed reset time. Wakeup errors no longer use reset-credit wording, and the quota card identifies a CPA-reported `TOS_VIOLATION` disable reason when available.

### v0.1.44

Scheduled wakeups always send: the **Skip active 5-hour windows** option is removed because it judged windows from cached quota and skipped slots whose previous window was seconds from resetting. Every wakeup is verified with a fresh quota read; when no new 5-hour window opened, the plugin retries after 1, 2 and 5 minutes (or 30 seconds after the old window resets) instead of entering the 4h50m cooldown, in Cron and reset modes alike, and the account row shows the queued retry time. Reset-triggered wakeups wait 30 seconds past the reset and re-read the account quota before sending. Gemini 4 wakeups use `low` reasoning effort and are not treated as lightweight because of the "mini" in "gemini"; the wakeup tab lists enabled Antigravity accounts and fills its Gemini model selector from the models those accounts report.

### v0.1.45

A wakeup sent inside a 5-hour window that is already running is now reported as such ("5-hour window already running; wakes again after it resets") with that window's reset time, instead of "No new window yet", and its single follow-up 30 seconds after the reset no longer uses the quick-retry budget. Claude/Codex results show the confirmed reset time of a newly opened window. To avoid Claude usage-API rate limits, reset-triggered wakeups no longer re-read quota before sending (each wakeup makes only its one post-send read), and quick retries after a missed window are spaced 2, 5 and 10 minutes apart.

### v0.1.46

Show confirmed window reset times, already-running window notes, and queued retry times directly in the **Recent wakeup records** list for Claude and Codex accounts instead of only in badge hover tooltips. Unpersisted wakeup setups now default to the browser's local timezone rather than inheriting the CPA server/container timezone, and the Cron preview highlights when the selected timezone differs from the browser timezone along with the next run converted to local time.

### v0.1.47

Keep all accounts aligned to the configured Cron schedule without overnight phase drift:
- **No off-schedule follow-ups for already-running windows**: a wakeup that joins an active 5-hour window now records its reset time as **5-hour window already running** (`window_existing`) instead of scheduling a post-reset retry, so out-of-phase accounts expire naturally and re-align at the next Cron slot.
- **Automatic Cron rest gap in combined mode**: when Cron and post-reset auto-wakeup (`both`) are both enabled, reset-triggered wakeups pause whenever the next Cron slot is less than 5 hours 5 minutes away (e.g. overnight 00:55–06:00 before a 06:00 slot), preventing new windows from overlapping and breaking the Cron schedule.
- **Provider-accurate window verification & bounded retries**: Codex and Antigravity require at least 4h55m remaining (with `Used > 0` enforced uniformly for Antigravity Gemini across account, group, UI and persistence), while Claude accounts for top-of-hour rounding (e.g. `09:03` → `13:59:59`). Quick retries carry their origin trigger, Cron slot and a fixed 30-minute deadline, persist their claim before calling the model RPC to avoid replay on crash/restart, and evaluate per-account actual send times.
- **Scheduled slot on imminent exhausted reset**: when a Cron slot hits a 100%-used 5-hour window within `[reset-5m, reset+30s)` while weekly quota remains available, it defers one follow-up to `reset+30s` without making a premature model or quota request or triggering the 15-minute failure backoff, and displays the queued retry time inline.
- **Safe upgrade migration**: legacy v0.1.44–v0.1.46 `wakeup.json` records are migrated atomically across `last_sent` and `results` so stale existing-window retries stop immediately while genuine scheduled short retries remain intact.

### v0.1.48

Reduce Claude `/api/oauth/usage` rate-limit (HTTP 429) pressure without affecting model usage:
- **Single combined Claude quota + reset-grant request**: each Claude refresh now makes one `GET /api/oauth/usage?cedar_ember=1` call and parses both the 5-hour/7-day windows and `cedar_ember` reset grants from that same response, instead of hitting `/api/oauth/usage` twice back-to-back. Only non-429 compatibility rejections (HTTP 400/404/422/426, reset-only payload without windows, or legacy hosts without `host.http.do`) fall back to plain `/api/oauth/usage` and cache that fallback for 6 hours.
- **30-minute Claude background cadence & disabled skip**: Claude background quota polling now runs every 30 minutes (Codex and Antigravity remain at 15 minutes) and skips disabled Claude accounts; manual refreshes still run immediately. Wakeup freshness scales with each provider's refresh interval (60 minutes for Claude).
- **HTTP 429 `Retry-After` backoff**: quota reads stop immediately on HTTP 429 without a second call, respect `Retry-After` (seconds or HTTP-date) with exponential per-account backoff (30m → 60m → 120m), preserve cached quota windows on the card with a clear rate-limit notice, and skip post-wakeup usage reads while an account is backed off.

### v0.1.49

Clear CPA routing cooldown automatically when reset cards are redeemed so reset accounts immediately re-enter routing:
- **Automatic CPA cooldown reset on `consume-reset`**: after Codex or Claude confirms `reset` or an idempotent retry `already_redeemed`, the plugin invokes CPA's native `host.routing.reset_cooldown` callback (clearing both credential-level and model-level cooldowns without rewriting token files on disk), clears local quota/wakeup backoffs, and reports `cooldown_cleared` / sanitized `cooldown_error` without failing the already-redeemed 200 response.
- **External reset reconciliation on quota refresh**: when a fresh official quota read confirms a reset occurred while CPA still holds a routing cooldown (remaining reset count decreased, or a previously 100%-exhausted window recovered before its old reset timestamp while neither window is exhausted), the plugin automatically clears the stale CPA cooldown without disturbing short-term RPM/529/403 backoffs.
- **Live cooldown visibility, manual clear & legacy CPA fallback**: `/data` exposes live non-persisted `routing_cooling` and `next_retry_after` states; cards in active routing cooldown show a **Routing cooldown** badge and a **Clear cooldown** action calling `POST /plugins/cpa-mini-usage/clear-cooldown`, with an automatic same-origin fallback to CPA's management API (`/v8/management/routing/cooldown/reset` → `/v0/management/reset-quota`) on older CPA hosts without `host.routing.reset_cooldown`.

### v0.1.50

- **More accurate 5-hour wakeup verification**: a reset timestamp already observed on an active window no longer counts as a newly opened window. If the first model is unavailable, verification uses the send time of the successful fallback model. Cron alignment, retry limits, and quota request volume are unchanged.
- **Honest wakeup status**: a successful Claude or Codex send without a confirmed window now shows **Sent, window unconfirmed**, even if no retry is queued.

### v0.1.51

- **Skip confirmed active windows at fixed Cron slots**: a recent quota snapshot showing an active 5-hour window with more than five minutes remaining now skips the request and records the reset time, without a quota refresh or off-schedule retry. Uncertain or near-reset windows keep the existing behavior.

### v0.1.52

- **Refresh quota forecasts after reset card redemption**: redeeming a reset card now queues a targeted account quota refresh, discards stale provider reads started before the redemption, invalidates stale same-cycle cached forecasts, and limits affected window estimates to post-reset usage so weekly quota totals are no longer inflated by pre-reset requests. Unreliable post-reset samples omit the projected total; unaffected windows and cooldown clearing keep their existing behavior.

### v0.1.53

- **Much faster dashboard snapshots**: quota-window estimates now use a per-account time index and price each request once per snapshot instead of rescanning the full history for every window (about 30x faster with 30 accounts / 200k requests). Results are unchanged.
- **No double counting of redelivered usage**: records carrying a CPA request ID are counted once, including after a plugin restart. The ID is stored internally only and is not exposed by the API.
- **Safe hot reload**: the plugin now supports CPA `plugin.quiesce`, pausing quota polling, Cron wakeups and compaction while CPA replaces it; a re-registration resumes them.
- **Maintenance**: the cgo ABI is isolated in `abi_cgo.go` (Go tests run with `CGO_ENABLED=0`), and management routes use a single route table with unchanged responses.

### v0.1.54

- **Save quota for chat**: opt in per Claude or Codex account. Set independent five-hour and seven-day remaining balances; the initial suggestion is 30% weekly only. CPA routing and wakeups pause at the floor without disabling the account.
- **Conservative recovery**: upstream quota headers can trigger an earlier hold. Missing, stale or failed quota checks pause protected accounts until verified. Rules survive restarts.
- **Requires CPA 8.0.71+ for routing exclusions** (tested on 8.1.32). Place Mini Usage before schedulers that make a final pick. In-flight requests and delayed quota reporting can overshoot the floor.

### v0.1.55

- **Earlier quota reserve checks** for active accounts: within 15 percentage points of a configured floor, Codex snapshots expire after 30 seconds and Claude after 5 minutes. Within 5 points, Codex shortens to 15 seconds. The closest protected window determines the deadline.
- **Pause while verifying**: a local 5-second timer queues due account checks, respecting provider backoff. Missing usage headers shorten active snapshot lifetimes to 3 minutes for Codex and 10 minutes for Claude. Concurrent requests and delayed reporting can still overshoot the reserve.
- Resolve usage by auth index when CPA sends an empty auth ID.

### v0.1.56

- Account cards now show when quota reserves pause routing and wakeups, with the reserve percentage and reset or verification status for each affected window.
- Count and filter paused accounts. A pending check no longer masks a confirmed hold in the other window.

### v0.1.57

- Early reserve checks and transient read failures no longer interrupt routing or wakeups while the last valid balance remains fresh and above the reserve. Confirmed holds and stale or missing balances still pause both.
- Active Codex accounts recheck after 3 minutes within 15 percentage points of the reserve, or 1 minute within 5 points. Claude keeps its 5-minute near-reserve interval. Background checks respect retry cooldowns and provider backoff.

### v0.1.58

- Manual and scheduled Codex and Claude wakeups can use reserved quota. Only the plugin's in-flight wakeup for the pinned account is exempt; normal traffic stays blocked.
- The dashboard distinguishes a confirmed reserve from pending quota verification. Wakeups still skip exhausted windows and wait for pending checks.

## Optional CPA Plugin Store source

Once this project is in your own GitHub account and a `v0.1.0` GitHub Release has completed,
append the registry URL to the existing plugin store sources (do not replace your other sources):

```yaml
plugins:
  store-sources:
    - "https://raw.githubusercontent.com/chilin11/cpa-mini-usage/main/registry.json"
```

The included `registry.json` and release workflow provide the exact platform ZIP asset
and SHA256 checksum format expected by CPA's plugin store. Alternatively, installing the
`.so` manually does not require a GitHub Release.

To publish from a locally authenticated GitHub CLI, `./publish-to-github.sh` creates a
public repository in your account and tags `v0.1.0`. The workflow then creates the release.
Do **not** run the script against an existing repository of the same name without reviewing it.
