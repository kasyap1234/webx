---
title: Highlights and question formats
description: Token-efficient reads — return only the passages that answer a query, or a cited answer, from the CLI, REST, Firecrawl-compatible routes and MCP.
---

Reading a whole page to answer one question wastes most of the tokens. webx has two query-driven read formats that replace the full markdown:

- **highlights** — the verbatim passages (sentences, code, table rows) most relevant to a query, each with its heading path and a relative score, under a token budget (default 2000).
- **question** — the same passages plus an answer grounded in them with `[n]` citations. The answer needs an LLM (`WEBX_LLM_*`); without one, `answer` is `null` and you still get the passages.

Both report token accounting: `tokens_full`, `tokens_returned`, `tokens_saved` (estimated at about 4 characters per token). When `WEBX_EMBED_MODEL` is set, passage ranking blends in embeddings; otherwise it is lexical (BM25).

## CLI

```bash
webx scrape <url> --query "how are errors wrapped"            # highlights only
webx scrape <url> --query "install" --max-tokens 800          # tighter budget
webx scrape <url> --question "what does hx-swap default to?"  # cited answer (needs WEBX_LLM_*)
webx scrape <url> --query "install" --full                    # also return the full markdown
webx search "htmx swap" --scrape --highlights                 # highlights for each result
```

With `-f json` you get the `highlights[]`, `answer` and token fields. `--fit <query>` is the older block filter: it returns BM25-selected markdown blocks in document order rather than ranked passages.

## REST `/scrape`

```bash
curl -s localhost:8080/scrape -d '{
  "url": "https://example.com/docs",
  "formats": ["highlights"],
  "query": "install"
}'
```

`highlights` needs `highlights_query` (or the shorthand `query`); `question` needs `question`. `max_tokens` sets the budget. Query and question are limited to 10,000 characters. Either format replaces `markdown` in the response unless `"markdown"` is also listed.

Response fields: `highlights: [{text, heading_path, score}]`, `tokens_full`, `tokens_returned`, `tokens_saved`. For `question` also `answer` (string or `null`), `model`, `citations` and `unverified_citations` (markers the citation checker could or could not support), and `answer_error` when the LLM call failed. If both formats are requested, the highlights stay as `highlights` and the question's passages are returned as `evidence`.

## Firecrawl-compatible `/v2/scrape`

Format objects follow Firecrawl's shapes and the response uses the `{success, data}` envelope:

```json
{ "url": "https://example.com/docs",
  "formats": [{"type": "highlights", "query": "install"},
              {"type": "question", "question": "How do I install it?"}] }
```

`data.highlights` is a `string[]` of verbatim passages and `data.answer` is `string | null`. A bare `question` format returns just the answer.

## MCP `webx_read`

```json
{ "name": "webx_read",
  "arguments": { "url": "https://example.com/docs", "query": "install", "max_tokens": 1500 } }
```

`query` returns ranked passages with heading paths; `question` adds the grounded answer; with neither, the full page comes back as markdown capped at `max_tokens` (default 4000). Other arguments: `raw`, `render`, `auto_render`, `browser`, `wait_for`, `actions`. `webx_search` with `scrape: true` returns highlights for each result inline.
