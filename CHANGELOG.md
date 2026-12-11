# Changelog

Notable user-facing changes. This project follows semver-ish: breaking API
changes bump minor, fixes bump patch. `webx version` prints the build.

## [Unreleased]

Everything on the `improve/100x` branch: a security and correctness hardening
pass, a faster fetch/index core, a current-spec MCP server, a CLI contract, and
the versioned docs layer. Read **Breaking** before upgrading a deployment.

### Breaking
- **Invalid configuration is now an error.** Every `WEBX_*` value is parsed
  once at startup by `internal/config`; malformed bools, durations, URLs,
  CIDRs, or counts below 1 exit with code 2 instead of silently falling back
  to defaults. Unknown `WEBX_*` keys warn. `webx config` lists effective
  values with secrets masked.
- **Go client no longer reads `WEBX_API_KEY` implicitly.** `client.New` takes
  the base URL only; set `c.APIKey` (the CLI does this for you).
- **Index v1 to v2 migration.** On first open, an existing index is migrated in
  place (external-content FTS5, `UNIQUE(url)`, int8 vectors). The original is
  copied to `<index>.v1.bak` first. **Binaries older than this release cannot
  read a migrated database**; keep the backup if you may roll back.
- **MCP default tool set reduced from 17 to 7** (`webx_docs`, `webx_search`,
  `webx_read`, `webx_crawl`, `webx_extract`, `webx_research`, `webx_query`).
  Tool names `webx_scrape` and others are no longer listed by default; set
  `WEBX_MCP_TOOLS=all` (19 tools) to restore them.
- `GET /mcp` now returns **405** (the server is stateless and offers no
  server-initiated stream); `POST /mcp` is the transport. Browser requests with
  a non-loopback `Origin` get 403 unless listed in `WEBX_MCP_ORIGINS` /
  `WEBX_CORS_ORIGINS`.
- **Job IDs are 128-bit random hex (32 chars)**, no longer time-derived. Jobs are
  owned by the creating key; other keys can no longer list, read, cancel or
  retry them.
- **`/metrics` and `/schedules` are admin-only** when auth is configured
  (`WEBX_METRICS_PUBLIC=1` re-opens `/metrics`). Metric series are labelled by
  route pattern, not raw path.
- **Webhook signature format changed:** `X-Webx-Signature` is now
  `sha256=` + hex `HMAC-SHA256(secret, timestamp + "." + body)`, with the Unix
  timestamp in the new `X-Webx-Timestamp` header. Receivers verifying the old
  body-only HMAC must be updated.
- **DNS failures are refused** (HTTP 403, CLI exit 4) when the SSRF policy is
  active; previously they failed open. Redirect hops, Chrome subresources and
  webhook targets are now checked too. Caller-supplied proxies need
  `WEBX_PROXY_ALLOW`.
- **Session names** are limited to 1-64 characters of `[A-Za-z0-9_-]`; names
  with path characters are rejected. Sessions are namespaced per tenant on the
  server.
- **robots.txt 5xx or network failure now means disallow-all** (RFC 9309);
  it was allow-all.
- **Cloudflare worker `webxl`:** the KV binding `SEEN` is renamed `MAILBOX`, and
  a **D1 database (binding `DB`) is now required** for idempotency
  (`wrangler d1 create webxl` + `schema.sql`). Only product IDs listed in
  `POLAR_TIERS` / `STRIPE_TIERS` receive licenses; unmapped products are
  rejected and Stripe sessions must be `paid`.
- CLI: unsupported `--api` use now fails with exit 2 instead of running locally.
  Errors use typed exit codes (see Added).

### Added
- **`webx docs`**: versioned offline docs packs. `sync` resolves `go.mod`,
  `package.json`, `pyproject.toml` and `Cargo.toml` to exact versions and
  installs a pack per dependency; also `resolve`, `pull`, `build`, `search`,
  `ls`, `rm`, `export`. Prebuilt packs from `WEBX_DOCPACKS_URL` (sha256
  verified), local crawl otherwise. Weekly `docpacks` workflow.
- **MCP `webx_docs`** tool, and `webx_read` returns ranked highlights for
  `query` and a grounded, cited answer for `question`, with token accounting.
- **Highlights and question read formats** everywhere: `webx scrape --query /
  --question / --full`, `/scrape` `formats:["highlights","question"]`,
  Firecrawl-compatible `/v2/scrape` format objects, `tokens_full /
  tokens_returned / tokens_saved`.
- **MCP spec upgrade:** protocol 2025-03-26, 2025-06-18, 2025-11-25 and the
  stateless 2026-07-28 (`server/discover`), tool annotations, `outputSchema` +
  `structuredContent`, progress notifications, concurrent stdio, `Origin`
  validation, `WEBX_MCP_TOOLS`. Registry manifest on schema 2025-12-11.
- **CLI contract:** global `-f/--format` on every command, documented exit codes
  (0, 1, 2 usage, 3 network, 4 blocked, 5 auth/payment/quota, 130 interrupted),
  JSON error envelope on stderr, Ctrl-C reaps Chrome.
- **`webx init`** (writes `~/.webx/config.toml`, then runs `doctor`), config file
  loader (`WEBX_CONFIG`; environment wins), **`webx version`** (also in
  `/version` and MCP `serverInfo`).
- **netguard:** one outbound policy enforced at dial time for every transport,
  with `WEBX_ALLOW_DOMAINS`, `WEBX_DENY_DOMAINS`, `WEBX_BLOCK_PRIVATE`,
  `WEBX_PROXY_ALLOW`.
- Server: `WEBX_TRUSTED_PROXIES`, `WEBX_METRICS_PUBLIC`, `WEBX_TENANT_INDEX_MAX`,
  tenant-scoped jobs and indexes, leased workers with graceful shutdown, a
  single route table with an OpenAPI drift test.
- Index v2 with an in-process HNSW ANN index, group-commit writer and async
  embedding queue; `webx index --status / --flush`; `doctor` index row.
- Render pool: LRU browsers, tab and session limits (`WEBX_RENDER_BROWSERS`,
  `_TABS`, `_SESSIONS`, `_SESSION_TTL`), deadline-bound renders.
- Search: learned fusion weights (`webx eval --fit`, `WEBX_SEARCH_WEIGHTS`),
  per-provider deadlines (`WEBX_SEARCH_PROVIDER_TIMEOUT`, `WEBX_SEARCH_TIMEOUT`),
  `search --category developer`.
- `webx eval --bench` with SimpleQA Verified, FreshQA and FRAMES samples;
  `go run ./bench throughput` (pages/s, pages per CPU-second, p50/p95/p99, peak
  RSS); nightly bench workflow and `bench/HISTORY.md`.
- SDKs 0.2.0 (Python, JavaScript): retries with backoff, timeouts, env config,
  reader and crawl-events helpers.
- CI: actions pinned by SHA, race, `govulncheck`, lint, SDK jobs, provenance,
  tag/version gates, multi-arch image with SBOM.

### Changed
- Fetch engine rewritten as a staged pipeline: pooled transports, one HTML parse
  per page, async `llms.txt` probe (respects the proxy), RFC 9309 robots with
  crawl-delay, shared URL normalizer for all crawlers.
- Search fusion rescaled so a local-index hit no longer outranks several
  providers agreeing on rank 1; deterministic fusion; structural DDG snippets.
- Store: versioned migrations, targeted updates, keyset pagination, lease
  fencing; cron uses Vixie day-of-month/day-of-week semantics.
- Deploy: non-root images, loopback-bound compose, browserless token, Caddy
  security headers. Homepage and docs site deploy on Cloudflare Pages.
- README and docs-site restructured around the docs + web wedge.

### Fixed
- Every scraped page's markdown had a blank line after each line (broke GFM
  tables and doubled code-block spacing); GFM tables now render.
- Rod `Must*` panics in job and MCP goroutines no longer crash the process;
  stuck `running` jobs are reclaimed; SIGTERM drains workers.
- Charset double-decode on rendered pages, retry-body leaks, doubled
  newlines in cleanup passes, UTF-8-safe truncation and chunking.
- `--version` always printed `0.1.0`; the build is now stamped.
- Data race in research source cap; sub-queries now run in parallel.
- `license` fulfilment: unpaid Stripe sessions and unmapped products no longer
  mint licenses; idempotency is atomic.

### Security
- SSRF bypasses through job workers, schedules, batch, async extract, `/agent`,
  `/similar` and webhooks closed by a single dial-time policy (including DNS
  rebinding and redirects).
- Tenant isolation for jobs, browser sessions and page sessions; cookie-jar
  session-name path traversal fixed; per-tenant indexes.
- Authentication fails closed and compares keys in constant time.
- `/metrics` no longer leaks request URLs; `X-Forwarded-For` is trusted only from
  `WEBX_TRUSTED_PROXIES`; MCP HTTP validates `Origin`.
- Removed a committed Cloudflare account metadata cache (`.wrangler/`).

### Known gaps
- The Postgres job store has not been exercised against a real database in CI.
- No prebuilt doc packs are published yet (the workflow has not run), so
  `webx docs sync` builds locally.
- SDKs are 0.2.0 in-tree but not yet on npm or PyPI.
- The nightly bench workflow has not run in CI; the SimpleQA sample is
  rate-limit-bound on free providers (see `bench/RESULTS.md`).
- No `docs_get(symbol)` tool, hedged search requests or MCP tasks extension.

## [v0.1.0] — 2026-10-06

First tagged release — installable binaries, docker image, Homebrew formula,
and a working self-serve license path.

### Added
- `webx license install <file|->` — verify + park a purchased license at
  `~/.webx/license.json`; `webx license status` shows the active tier.
  `serve`/`webxd` pick up the file with zero env config.
- `webxl` — license-fulfillment service: verifies Polar (Standard Webhooks)
  and Stripe payment webhooks, signs licenses with the maintainer key, and
  emails them via Resend (mailbox-file spool when unconfigured). Subscription
  renewals re-issue automatically. Retry-safe event dedup.
- Maintainer signing key embedded — `webx license check` verifies real
  customer licenses, not just dev-mode ones.
- Releases: per-binary archives (linux/darwin/windows + amd64/arm64),
  `ghcr.io/kasyap1234/webx` multi-arch image, `brew install
  kasyap1234/tap/webx` (source formula, not a cask), SDK publish on tag (env-gated until registry
  accounts exist), GitHub Pages deploy for the site + docs.
- `webx eval` quality harness: search hit-rate/MRR with Wilson CI, extraction
  marker coverage, `--cite` citation-verifier accuracy, `--vs` competitor
  comparison (exa/tavily/firecrawl, key-gated), `--gen` corpus builder from
  ORCAS click logs + Stack Exchange + GitHub (~1300 real queries), `--json`,
  `--workers`.
- `POST /crawl/{id}/retry` — requeue failed crawl pages as a batch job.
- `GET /license` — deployment's active tier/features/expiry; `upgrade` field
  in all 402 license errors (`WEBX_UPGRADE_URL` overridable).
- Firecrawl `/v2/agent` + `GET /v2/agent/{id}`; object `formats`
  (screenshot/json) on `/v2/scrape`.
- Bounded search enrichment: top-K scrape with per-page deadline; simhash
  near-duplicate drop (`deduped` field); normalized 0–1 `score`.
- Semantic rerank on `--rerank`/`depth=advanced` when `WEBX_EMBED_MODEL` set.
- `citation_check` on `/answer --llm`: verified/unverified markers — digits,
  number-words, entities, and acronym expansions are hard requirements.
- Bounded `/agent` retry round; quality-scored extraction cascade; incremental
  chunk re-embedding; provider panic isolation; h2-uTLS transport fix.
- `cloud` docker-compose profile — webxd + Postgres + searxng + browserless +
  Caddy auto-TLS: a self-hosted production deploy in one command.
- `cmd/webx` test suite; jobs GC (`WEBX_JOB_TTL`, `webx jobs --gc`); embedding
  model stamping + scan bounds; per-command CLI split.
- `docs/` honest comparisons — vs Firecrawl, vs Crawl4AI, vs search APIs —
  dated and reproducible (`go run ./bench`, `webx eval --vs`).
- `.github` license-request issue template (structured purchase path) and
  FUNDING.yml → SPONSORS.md.

### Changed
- **Python SDK is `webx-sdk` on PyPI** (`pip install webx-sdk`,
  `import webx_sdk`) — the bare `webx` name belongs to an unrelated ASGI
  framework and would have installed the wrong package.
- CI `release` job now actually triggers: workflow listens for `v*` tags.

### Fixed
- CI `release` job was unreachable — the workflow only fired on `main`
  pushes/PRs, so tag pushes never started goreleaser.
- Removed tracked `webx.egg-info`/build artifacts; gitignored Python
  packaging outputs.
- `llms.txt` MCP tool count corrected (12 → 17).
- `statusWriter` now forwards `Flush()` — SSE job events work behind
  middleware.
- Search cache key includes depth/sources/subpages.
- Batch job worker-pool drain on cancel; nil-context deadlock in job ops.
