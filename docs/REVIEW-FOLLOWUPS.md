# Review follow-ups (branch improve/100x)

**Status 2026-12-10 (second pass):** every item in groups A, B and C below is
fixed with a regression test, except the ones listed under "Still open".

## Still open

- **Render: tab slot held while waiting on a busy page session.** Needs the
  tab-slot and session-lock acquisition reordered in `web/render`.
- **Robots ignores per-request proxy/skip-TLS.** Needs a `RobotsChecker` API
  change that reaches callers in serve and index.
- **Workers, popups and out-of-process iframes aren't intercepted by the
  render URL policy.** Needs `Target.setAutoAttach` plumbing. Until then,
  rendering on a multi-tenant server is not fully SSRF-tight against hostile pages.
- **Browser launch has no explicit timeout.**
- **Browser DNS rebinding.** Chrome re-resolves after the policy check; closing
  it fully needs a guarded forward proxy for Chrome.
- **Postgres code paths have never run against a real database.** CI needs
  `WEBX_TEST_PG_DSN`.
- **Maintainer actions in `docs/LAUNCH.md` §0:**
  - D1 create;
  - tier maps;
  - BROWSERLESS_TOKEN;
  - run the docpacks and bench workflows;
  - publish SDK 0.2.0.

---

Original findings (kept for history):


Open findings from the independent review of `main...improve/100x`. None are
fixed yet. Grouped by file area so each group can go to one agent.

## A. internal/**, web/search, cmd/webxd, cmd/webxl, cmd/webx/config.go, workers/webxl

1. **Tenant leak via `/search` (serious).** `internal/serve/search.go` passes
   `providers`/`collection` through. The `index` provider (`web/search/search.go`
   ~119/154/169/208) reads the owner/CLI corpus, and `collection` opens any
   `~/.webx/index-<name>.db`. Fix: non-admins can't set `collection`; the index
   provider searches the caller's tenant index (new `search.Request.IndexPath`);
   the cache key includes tenant/index path.
2. **`/mcp` on the server fetches without the SSRF policy (serious).**
   `internal/mcp/deps.go` has no Policy. Fix: `mcp.Options.Policy`, stamped on
   every fetch/crawl/search/research request; use `research.VerifyWith`; serve
   passes `s.guard.Policy()`; namespace sessions per tenant.
3. **Shutdown phases share one deadline.** `Server.Run` uses a single grace
   ctx for HTTP shutdown and drain, so long SSE streams starve ledger/worker
   drain. Fix: separate timeouts, `http.Server.BaseContext` cancelled at
   shutdown, and cancel workers if `ListenAndServe` fails early.
4. **Crash-reclaimed jobs keep old pages.** `ClaimJob` (sqlite/pg) reclaiming
   an expired `running` job must reset `done=0` and delete `job_pages` in the same tx.
5. **Config regressions.**
   - `WEBX_RATE_RPM=0` now aborts startup. It should mean the default (min 0).
   - Negative `WEBX_JOB_TTL` should keep its prior meaning.
   - webxd/webxl ignore `config.toml`. They need the same Layer/ReadFile as webx.
6. **Webhook fires after a lost lease.** In `workers.go` `complete`, fire only
   if `Finish` returned ok or the job is Cancelled.
7. **Plausible (verify first).**
   - No `recover` in the `runBatch` and `runExtractJob` goroutines.
   - `schedulesCreate` doesn't validate the session name.
   - `schedulesPatch` writes a stale `NextRun` back.
   - `keysPatch` doesn't validate the role.
   - `UpdateSchedule` and `UpdateKey` are read-modify-write.
   - Worker `/mailbox` token compare isn't constant-time.
   - `repairCommand` treats flag values as the command.
   - MCP accepts a duplicate in-flight request id.
   - `fanout.gather` can report a timeout for a result that already arrived.

## B. web/fetch, web/netguard, web/render

1. **Page-session tabs are unguarded between renders (serious, SSRF read).**
   - Keep interception installed for the tab's whole life.
   - Re-check the current URL before actions/capture.
   - Blank the tab on unlock.
2. **`sessionRender` skips `prepare`.** It never runs `checkProxy`/`CheckURL`.
   Fix: a shared `preflight` for both paths.
3. **Deny-list bypass via Unicode hostnames.** Full-width letters/dot and
   zero-width space get past the deny list. Fix: `idna.Lookup.ToASCII` before
   matching, IP parsing and DNS.
4. **`pool.acquire` drops a healthy browser when the caller's ctx is dead.**
   Fix: check `ctx.Err()` first.
5. **robots.txt percent-encoding isn't canonicalised (RFC 9309 §2.2.2),** so
   `Disallow: /ü` fails open.
6. **llms.txt caches 403/429/5xx as "absent" for 6h.** Only 200/404/410 should be definitive.
7. **Highlights segmenter.**
   - `s.item != nil` should be `len(s.item) > 0`.
   - Fences need CommonMark matching (same char, length ≥ opener).
   - `rawCodeDocument` needs a fence longer than the longest backtick run in the body.
8. **refs.go.**
   - An unterminated `<!--` empties the document.
   - `isLinkSoup` drops pipe-table rows.
9. **Plausible (verify first).**
   - Session create/close race.
   - Tab slot is held while waiting on a busy session.
   - Unbounded browser launch.
   - Robots ignores per-request proxy/skip-TLS.
   - uTLS cache key uses a non-IDNA host.
   - Parked uTLS conns have no TTL.
   - `scorePassage` is nondeterministic.
   - Workers/popups/OOPIFs aren't intercepted.
   - Add `Policy.AllowNAT64` for NAT64-only hosts.

## C. web/index, web/docs, web/eval, web/research, sdk, cmd/webx (not config.go)

1. **`Index.Close()` flushes the embed queue on every open (serious).**
   - It can block up to 15s per search or docs query, so the index provider
     misses its deadline.
   - It mutates docs packs, which breaks their sha256 and forces a re-download
     on every pull.
   - Fix: Close never flushes; add read-only open; flush only from indexing/build paths.
   - The embed worker needs a cancellable ctx and backoff when commits fail.
2. **Stale chunks/embeddings.** They survive a content change, so semantic
   search returns old passages. Delete them on hash change.
3. **web/docs.**
   - `minVersion` with upper-bound-only specs picks the excluded bound.
   - `safeName` collisions (`a/b` vs `a__b`).
   - The sha256 compare is case-sensitive in the installed check.
   - The cross-pack merge ranks by within-pack rank only.
4. **web/eval.** `LoadWeights` with `"providers": null` leaves a nil map, which panics in `FitWeights`.
5. **Python SDK.** `parse_retry_after` raises on malformed values; naive dates
   should be UTC. Check the JS SDK too.

## Not started

- Maintainer actions in `docs/LAUNCH.md` §0:
  - D1 create;
  - tier maps;
  - BROWSERLESS_TOKEN;
  - run the docpacks and bench workflows;
  - publish SDK 0.2.0.
- The Postgres paths have never run against a real database.
