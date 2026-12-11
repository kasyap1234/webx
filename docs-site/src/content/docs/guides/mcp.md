---
title: MCP server
description: Protocol versions, the 7 default tools, tool annotations, discovery, transports and origin policy.
---

`webx mcp` runs an MCP server over stdio; `webx serve` / `webxd` expose the same server over Streamable HTTP at `POST /mcp`.

## Connect a client

```bash
claude mcp add webx -- webx mcp                                  # Claude Code, stdio
claude mcp add --transport http webx http://localhost:8080/mcp   # a running server
```

Cursor and other `mcpServers` clients:

```json
{ "mcpServers": { "webx": { "command": "webx", "args": ["mcp"] } } }
```

Codex (`~/.codex/config.toml`):

```toml
[mcp_servers.webx]
command = "webx"
args = ["mcp"]
```

Against a server that has `WEBX_API_KEY` set, send `Authorization: Bearer <key>`.

## Tools

The default set is deliberately small so agents pick the right tool:

| Tool | Use it for |
|---|---|
| `webx_docs` | First stop for any library or API the project depends on. Version-matched doc packs, offline. Args: `query`, `lib`, `version`, `max_tokens`. See [Versioned docs](/guides/docs-packs/) |
| `webx_search` | Find pages when the URL is unknown. `scrape: true` returns highlights inline |
| `webx_read` | Read one URL. `query` returns only relevant passages, `question` a grounded answer. See [read formats](/guides/read-formats/) |
| `webx_crawl` | Goal-directed crawl of a site |
| `webx_extract` | Structured extraction (CSS, schema.org or LLM) |
| `webx_research` | Multi-source research with citations |
| `webx_query` | Search your local index |

`WEBX_MCP_TOOLS=all` exposes all 19 by adding `ask`, `map`, `doctor`, `diff`, `verify`, `watch`, `similar`, `wayback`, `llms`, `answer` and `batch`. A comma list selects exactly what you name (the `webx_` prefix is optional, and `default` / `all` expand in place), for example `WEBX_MCP_TOOLS=default,verify`. Unknown names are reported on stderr and ignored.

**Annotations.** Every tool sends all four hints: `readOnlyHint`, `destructiveHint`, `idempotentHint`, `openWorldHint`. Web reads are read-only and open-world; `webx_docs`, `webx_query` and `webx_llms` are read-only and closed-world; `webx_watch` and `webx_similar` write to the local index. Tools publish an `outputSchema` and return `structuredContent` on protocol 2025-06-18 and later.

## Protocol versions

webx negotiates 2025-03-26, 2025-06-18, 2025-11-25 and the stateless 2026-07-28 revision, and answers each request according to the version it declares.

- **Handshake revisions** (2025-03-26 to 2025-11-25): `initialize` negotiates; an unknown requested version gets 2025-11-25. Over HTTP, a request without an `MCP-Protocol-Version` header is treated as 2025-03-26.
- **2026-07-28**: no handshake; the version travels in each request's `_meta`. `server/discover` returns `supportedVersions`, `capabilities`, `serverInfo`, `instructions`, and `ttlMs` / `cacheScope` caching hints. Results carry a `resultType` and the server identity under `_meta`.

Stdio requests run concurrently.

## HTTP transport

- `POST /mcp` carries one JSON-RPC message and answers `application/json`, or `text/event-stream` with progress notifications when the client sent a `progressToken` and accepts it.
- `GET /mcp` returns **405**: the server is stateless and offers no server-initiated stream. `DELETE` returns 200 (nothing to tear down).
- **Origin policy** (DNS-rebinding defence): requests with no `Origin` header (CLI and agent clients) are allowed, as are loopback origins. Any other browser origin gets 403 unless listed in `WEBX_MCP_ORIGINS` or `WEBX_CORS_ORIGINS`.
- Request bodies are capped at 4 MiB.

## Not implemented

The MCP tasks extension and server-initiated streams are not implemented.
