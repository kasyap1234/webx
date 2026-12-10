# webx

**The web + versioned docs layer for AI coding agents.** One static binary, MIT licensed, zero required services.

Your agent asks about `react@19` or `fastapi@0.115` and gets passages from the docs *for that version*, offline, in milliseconds. When it needs the live web, it searches 15 providers fused into one ranking and reads pages as clean markdown — returning only the passages that answer the question, not the whole page.

![webx demo — scrape, search, doctor](docs/assets/demo.gif)

- **`webx docs`** — resolves your `go.mod` / `package.json` / `pyproject.toml` / `Cargo.toml` to exact versions and installs searchable doc packs.
- **Token-efficient reads** — `scrape --query` returns verbatim highlights with heading paths and a `tokens_saved` count; `--question` adds a cited answer.
- **MCP server** — 7 focused tools by default, spec revisions 2025-03-26 through 2026-07-28.
- **Self-hostable** — HTTP API with Firecrawl-compatible `/v1` and `/v2` routes, tenancy, jobs, SSRF policy that fails closed.

Docs: **https://webx-docs.pages.dev**

## Install

```bash
brew install kasyap1234/tap/webx                       # macOS / Linux (source formula)
```

Or download a binary from the [releases page](../../releases) (linux / darwin / windows, amd64 + arm64):

```bash
docker pull ghcr.io/kasyap1234/webx:latest             # webx + webxd image
go install github.com/kasyap1234/webx/cmd/webx@latest  # from source
```

macOS note: a binary downloaded through a browser is quarantined — `xattr -d com.apple.quarantine ./webx`. The Homebrew formula builds from source and does not need this.

## 60-second quickstart

```bash
webx init                                    # write ~/.webx/config.toml, then probe search providers
cd your-project && webx docs sync            # install doc packs for every dependency, version-exact
webx docs search "useEffect cleanup" --lib react

webx scrape https://go.dev/doc/effective_go --query "how are errors handled"   # highlights only
webx search "concurrent map writes golang panic"                                # fused metasearch
webx ask "how does htmx hx-swap work"                                           # search + read + cite
```

`webx docs sync` downloads prebuilt packs when one is published and otherwise crawls the library's official docs locally (robots.txt honored). `webx scrape --query` prints the verbatim passages relevant to the query, under a token budget; add `--full` for the whole page, or `--question "..."` for an answer with `[n]` citations (needs an LLM, see `WEBX_LLM_*`).

## MCP setup

```bash
claude mcp add webx -- webx mcp                                    # Claude Code (stdio)
claude mcp add --transport http webx http://localhost:8080/mcp     # against a running `webx serve`
```

Cursor (`~/.cursor/mcp.json` or `.cursor/mcp.json`) and any client that reads `mcpServers`:

```json
{ "mcpServers": { "webx": { "command": "webx", "args": ["mcp"] } } }
```

Codex (`~/.codex/config.toml`):

```toml
[mcp_servers.webx]
command = "webx"
args = ["mcp"]
```

**Default tools (7):** `webx_docs` (version-matched library docs, offline), `webx_search`, `webx_read` (pass `query` for highlights, `question` for a grounded answer), `webx_crawl`, `webx_extract`, `webx_research`, `webx_query` (your local index). Set `WEBX_MCP_TOOLS=all` for all 19 (adds ask, map, doctor, diff, verify, watch, similar, wayback, llms, answer, batch), or a comma list such as `WEBX_MCP_TOOLS=default,verify`. Every tool carries `readOnlyHint`/`idempotentHint`/`openWorldHint` annotations. More in the [MCP guide](https://webx-docs.pages.dev/guides/mcp/).

## Commands

`webx --help` lists all of them; `webx <command> --help` is the flag reference. Global flags: `-f json` (machine-readable output and errors), `--api <url>` (run on a remote server).

| Command | What it does |
|---|---|
| `docs sync\|resolve\|pull\|build\|search\|ls\|rm\|export` | Versioned offline docs packs for your dependencies |
| `scrape <url>` | URL → clean markdown. `--query` highlights, `--question` cited answer, `--fit`, `--render`/`--auto-render`, `--actions`, `--include/--exclude`, `--chunks`, `--max-tokens` |
| `search <q>` | 15-provider metasearch (weighted RRF). `--site`, `--after/--before`, `--category developer`, `--scrape --highlights`, `--rerank` |
| `ask <q>` / `research <q>` / `verify <claim>` | Cited excerpts / cited report / fact-check |
| `extract <url>` | Page → JSON: `--css`, `--type` (schema.org, no LLM) or LLM schema |
| `crawl <url> <goal>` | Adaptive crawl toward a goal; `--limit`, `--depth`, `--target`, `--respect-robots` |
| `map` / `cdx` / `wayback` / `archive` | Sitemap URLs / Common Crawl index / Wayback captures / WARC output |
| `index <domain>` / `query <q>` / `seed` / `llms` / `similar` | Local SQLite FTS5 index (+ embeddings), query it offline, emit `llms.txt` |
| `diff` / `watch` | Page change detection (conditional GET) |
| `batch <file>` / `jobs` / `cancel` | Many URLs; async jobs (local or `--api`) |
| `serve` / `mcp` | HTTP API / MCP server over stdio |
| `eval` | Search-quality harness: dev set, `--bench` public QA sets, `--fit` weights, `--vs` competitors |
| `init` / `config` / `doctor` / `version` / `skill` / `install` / `botkey` / `license` | Setup, effective config (validated, secrets masked), health, build info, SKILL.md, render engines, Web Bot Auth key, license tooling |

`--api` is honored by `scrape`, `search`, `crawl`, `batch`, `jobs`, `cancel` and `map`; every other command rejects it with exit code 2.

**Exit codes:** `0` ok · `1` generic · `2` usage · `3` network/fetch · `4` blocked (policy, 403) · `5` auth/payment/quota (401/402/429) · `130` interrupted. With `-f json`, errors are a JSON envelope on stderr: `{"error","code","exit_code"}`.

## Configuration

Settings are `WEBX_*` environment variables. `~/.webx/config.toml` (or `$WEBX_CONFIG`) supplies defaults — keys are the variable names, lower-case, `WEBX_` optional; an exported variable always wins. `webx init` writes a commented template.

| Variable | Effect |
|---|---|
| `WEBX_SEARXNG_URL` | SearXNG instance(s), comma-separated; must enable `formats: [html, json]`. The single biggest recall upgrade for general-web search |
| `WEBX_BRAVE_API_KEY`, `WEBX_MOJEEK_API_KEY`, `WEBX_KAGI_API_TOKEN`, `WEBX_GITHUB_TOKEN` | Enable / authenticate those providers |
| `WEBX_LLM_BASE` / `_MODEL` / `_KEY` | OpenAI-compatible LLM for `extract`, `research`, `verify`, `--question` (default Ollama `localhost:11434/v1`). `_MAX_TOKENS`, `_TIMEOUT` tune it |
| `WEBX_EMBED_MODEL` / `_BASE` / `_KEY` | Embeddings for `query --semantic`, `--rerank`, index vectors (OpenAI-compatible; Ollama works) |
| `WEBX_INDEX_DB`, `WEBX_INDEX_EMBED` | Index path (default `~/.webx/index.db`); `chunk` (default) or `page` vectors |
| `WEBX_DOCS_DIR`, `WEBX_DOCPACKS_URL` | Where doc packs live (default `~/.webx/docs`); where prebuilt packs are fetched from |
| `WEBX_MCP_TOOLS`, `WEBX_MCP_ORIGINS` | MCP tool set (`default`, `all`, list); extra browser origins allowed on `/mcp` |
| `WEBX_PROXY`, `WEBX_PROXY_ALLOW` | Fetch proxy; allow-list for proxies when the SSRF policy is active |
| `WEBX_RENDER_ENGINE`, `WEBX_RENDER_URL`, `WEBX_CDP_URL`, `WEBX_LIGHTPANDA_URL`, `WEBX_CHROME_BIN` | Render backend: `light` default engine, remote render service, attach to Chrome over CDP, Lightpanda endpoint, Chrome path |
| `WEBX_RENDER_BROWSERS` / `_TABS` / `_SESSIONS` / `_SESSION_TTL` | Render pool limits (defaults 2 browsers, 8 tabs, 8 sessions, 10m idle) |
| `WEBX_BOT_KEY`, `WEBX_BOT_DIRECTORY` | Web Bot Auth (RFC 9421) request signing |
| `WEBX_SEARCH_WEIGHTS` | Fusion weights JSON from `webx eval --fit` |
| `WEBX_SEARCH_PROVIDER_TIMEOUT`, `WEBX_SEARCH_TIMEOUT` | Per-provider and overall search deadlines (defaults 4s / 10s) |
| `WEBX_API_URL`, `WEBX_API_KEY` | Client: default `--api` target. Server: bootstrap admin key |
| *Server:* `WEBX_BLOCK_PRIVATE`, `WEBX_ALLOW_NAT64`, `WEBX_ALLOW_DOMAINS`, `WEBX_DENY_DOMAINS` | Outbound target policy (default: block private ranges) |
| *Server:* `WEBX_RATE_RPM`, `WEBX_MAX_CONCURRENCY`, `WEBX_TRUSTED_PROXIES` | Per-IP rate (240/min), global in-flight cap, peers allowed to set `X-Forwarded-For` |
| *Server:* `WEBX_CORS_ORIGINS`, `WEBX_METRICS_PUBLIC`, `WEBX_WEBHOOK_SECRET`, `WEBX_JOB_TTL`, `WEBX_TENANT_INDEX_MAX` | CORS allow-list; unauthenticated `/metrics`; default webhook HMAC key; finished-job retention (168h); per-tenant index handle cache |
| `WEBX_LICENSE`, `WEBX_UPGRADE_URL` | Signed license file; where 402s point |

## Server and self-hosting

```bash
docker compose up -d     # webx serve + SearXNG on 127.0.0.1:8080
curl -X POST localhost:8080/search -d '{"query":"golang http client"}'
```

`webx serve` uses SQLite jobs (`--jobs-db`, `--workers`). `webxd --store pg --dsn postgres://… --workers 4` is the durable edition (multi-worker `SKIP LOCKED` claims; `--store sqlite` for single node). Compose profiles: `durable`, `render`, `browserless`, `cloud` (TLS via Caddy). Routes: `POST /scrape /search /map /extract /research /verify /similar /agent`, async `POST /crawl` and `/batch/scrape` (`GET /crawl/{id}`, `/events` SSE, `/errors`, `/cancel`, `/retry`), `POST /mcp`, `GET /openapi.json`, and Firecrawl-compatible `/v1/*` and `/v2/*`.

**Security defaults**

- **SSRF policy fails closed.** Private, loopback, link-local, metadata and reserved ranges are refused at dial time (defeats DNS rebinding), every redirect hop and Chrome subresource is re-checked, and a DNS failure is a refusal (403), not a pass. `WEBX_BLOCK_PRIVATE=0` opts out for intranet deployments; `WEBX_ALLOW_DOMAINS` / `WEBX_DENY_DOMAINS` narrow it.
- **Set `WEBX_API_KEY`.** With no key configured the server is open (the honest self-host default). With one, every route except `/health`, `/ready`, `/version` needs `Authorization: Bearer`; auth errors fail closed.
- **Tenancy.** `POST /keys` issues per-user keys (sha256 at rest, per-key `rpm` / `concurrency` / `monthly_units`). Jobs, sessions, page sessions and indexes are scoped to the owning key; job IDs are 128-bit random hex.
- **Admin-only:** `/metrics` (unless `WEBX_METRICS_PUBLIC=1`), `/schedules`, key management, `/audit`.
- **Behind a reverse proxy,** set `WEBX_TRUSTED_PROXIES` to the proxy's CIDR; otherwise `X-Forwarded-For` is ignored and rate limiting keys on the socket peer.
- **Webhooks** are signed when a `webhook_secret` (or `WEBX_WEBHOOK_SECRET`) is set: `X-Webx-Signature: sha256=` + hex `HMAC-SHA256(secret, ts + "." + body)`, with the Unix time in `X-Webx-Timestamp`. Recompute and reject stale timestamps. Delivery retries 3 times; targets are re-vetted at send time.
- Containers run non-root, compose binds loopback, MCP HTTP checks `Origin`, `GET /mcp` returns 405.

Details: [security and self-hosting](https://webx-docs.pages.dev/guides/security/).

## Quality and benchmarks

Numbers are as measured on the date given; re-run before quoting. Full tables, methodology and caveats are in [`bench/RESULTS.md`](bench/RESULTS.md).

**Throughput** — `go run ./bench throughput -pages 1000`, hermetic loopback corpus of ~24 KiB pages, cold server per level, Apple M1 laptop sharing cores with the load generator, 0 errors, 2026-12-10:

| concurrency | pages/s | p50 | p95 | p99 | peak RSS |
|---|---|---|---|---|---|
| 1 | 102 | 9.6 ms | 10.5 ms | 11.7 ms | 104 MB |
| 4 | 323 | 11.9 ms | 15.8 ms | 18.3 ms | 116 MB |
| 16 | 369 | 40 ms | 77 ms | 98 ms | 135 MB |
| 64 | 361 | 125 ms | 485 ms | 691 ms | 190 MB |

Saturation is around c=16. RSS includes a ~100 MB floor, so it is not steady state. Synthetic pages say nothing about extraction ratio, and this is not comparable to other vendors' published figures (their corpora and hardware are undisclosed); it exists to track webx against itself.

**Real-URL scrape comparison** (2026-10-03, 15-URL static and 15-URL JS corpora): webx 15/15 on both, with markdown 2.8x tighter than Jina Reader on the static set; Jina is faster (shared edge cache), webx pays Chrome cost on bot-walled pages.

**SimpleQA Verified, 50-item sample** (2026-12-10, free providers only, no SearXNG): answer-in-top-10 was 8% and 14% over two runs, with 34-39 of 50 questions returning no results at all because DuckDuckGo answered 403 and Wikipedia 429. That is a rate-limit measurement, not a ranking measurement; on the 16 questions that did return results, 7 contained the answer, a self-selected subset too small to quote. A meaningful number needs a general-web backend — the nightly workflow (`.github/workflows/bench.yml`) runs against SearXNG; it has not run in CI yet.

Search ranking uses weighted RRF with provider-native bm25 blending; `webx eval --fit weights.json` learns the weights on a train split and reports held-out MRR. Also: `eval --extract` (extraction quality), `eval --cite` (citation verifier), `eval --gen` (1300-query corpus from ORCAS, Stack Exchange, GitHub), `eval --vs exa,tavily,firecrawl`.

## SDKs

Python (`sdk/python`, `webx_sdk`), JavaScript/TypeScript (`sdk/javascript`, zero-dependency ESM, Node 18+) and Go (`github.com/kasyap1234/webx/client`) share one error contract (`.code`, `.payment`). Version 0.2.0 adds retries, timeouts and env config. Registry publication (`pip install webx-sdk`, `npm install webx-sdk`) happens on the next tagged release; until then install from the `sdk/` directories. Firecrawl SDKs also work against `/v2/*`. `scripts/gen-sdks.sh` generates other languages from `internal/serve/openapi.json`.

## Pricing

webx is MIT open source — the code is free. You pay for the hosted version, support and enterprise features.

| | **Community** | **Pro** | **Enterprise** |
|---|---|---|---|
| | free | **$49/mo** per deployment | **contact** |
| Search / scrape / crawl / extract / agent / answer | yes | yes | yes |
| MCP server, SDKs, eval harness | yes | yes | yes |
| API keys | 3 | unlimited | unlimited |
| Key roles (RBAC), request audit log | — | yes | yes |
| Zero-data-retention mode (`zdr`), priority queue | — | — | yes |
| Support | community | email, 2 business days | dedicated, SLA |

Gates are enforced in code; a 402 body includes an `upgrade` link, and `GET /license` reports the live tier. Buy through self-serve checkout (Polar/Stripe; the `webxl` worker signs and emails your license) or open a [license request](../../issues/new?template=license-request.yml). Then:

```bash
webx license install webx-license.json   # verify + park at ~/.webx/license.json
webx license status
```

Metering, schedules and webhooks all work without a license; the gates only matter when running it for a team. A hosted-style deployment is `docker compose --profile cloud up -d` (`DOMAIN`, `WEBX_API_KEY`, `PG_PASSWORD`).

## More

- [Docs site](https://webx-docs.pages.dev) · [CHANGELOG](CHANGELOG.md) · [CONTRIBUTING](CONTRIBUTING.md) · [SECURITY](SECURITY.md)
- Comparisons: [vs Firecrawl](docs/vs-firecrawl.md) · [vs Crawl4AI](docs/vs-crawl4ai.md) · [vs search APIs](docs/vs-search-apis.md)
- Maintainer checklist: [docs/LAUNCH.md](docs/LAUNCH.md) · Audit and roadmap: [docs/AUDIT-2026-12-10.md](docs/AUDIT-2026-12-10.md)

## License

MIT.
