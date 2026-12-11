---
title: Versioned docs (webx docs)
description: Install version-exact, offline documentation packs for your project's dependencies and search them from the CLI or MCP.
---

Coding agents most often need *the right docs for the version in this repo*. `webx docs` reads your lockfile-level manifests, maps each dependency to its documentation source, and installs a searchable pack per library and version. Searches run offline against a local SQLite store.

## Quickstart

```bash
cd your-project
webx docs sync                                  # resolve + install packs for every dependency
webx docs search "useEffect cleanup" --lib react
webx docs ls
```

`sync` downloads a prebuilt pack when one has been published for that exact `lib@version`, and otherwise crawls the library's official documentation locally (robots.txt honored unless `--ignore-robots`). Packs are stored under `~/.webx/docs` (`WEBX_DOCS_DIR`).

## Specs and ecosystems

Specs are `[eco:]lib[@version]` where `eco` is `go`, `npm`, `pypi` or `crates`. The ecosystem is inferred from your project when omitted. Manifests read: `go.mod`, `package.json`, `pyproject.toml`, `Cargo.toml`.

| Command | What it does |
|---|---|
| `webx docs resolve [dir]` | List dependencies with exact versions (`--dev`, `--indirect`) |
| `webx docs sync [dir]` | Install packs for every dependency (`--concurrency`, `--limit`, `--rate`, `--dev`, `--indirect`, `--ignore-robots`) |
| `webx docs pull <lib>[@version]` | Download one prebuilt pack; builds locally if none exists (`--no-build` to fail instead) |
| `webx docs build <lib>[@version]` | Crawl a library's docs into a local pack |
| `webx docs search "<query>"` | Search installed packs (`--lib`, `-k` results, `--max-tokens` budget, default 2000) |
| `webx docs ls` / `webx docs rm <lib>[@version]` | List / remove packs (all versions without `@version`) |
| `webx docs export <dir>` | Write packs plus an `index.json` as release assets (for publishers) |

Where documentation comes from: a curated override table for popular libraries (for example react.dev, nextjs.org, vuejs.org), otherwise registry metadata (npm, PyPI, crates.io, the Go proxy and pkg.go.dev, docs.rs) and ReadTheDocs version slugs. If a ReadTheDocs project has no slug for your exact version, the crawl falls back to its `stable` or `latest` docs, so the pack may not match the pinned version exactly; `webx docs ls` shows what was installed.

## Prebuilt packs

Prebuilt packs are fetched from `WEBX_DOCPACKS_URL` (default: the `docpacks` release of the webx GitHub repository), which serves an `index.json` carrying each pack's sha256; a checksum mismatch is refused. A weekly workflow (`.github/workflows/docpacks.yml`) builds the libraries listed in `scripts/docpacks/libs.txt` and publishes them. Until packs are published, `webx docs sync` builds locally. You can host your own: `webx docs export ./out` then serve that directory and point `WEBX_DOCPACKS_URL` at it.

## From an agent

The MCP tool **`webx_docs`** searches the same packs: arguments `query`, `lib`, `version` (a version or prefix) and `max_tokens`. It returns passages with heading path, source URL and version, and is part of the default tool set. When nothing is installed it says so and the agent falls back to `webx_search` / `webx_read`. See the [MCP guide](/guides/mcp/).

With `WEBX_EMBED_MODEL` configured when packs are built, packs also carry int8 vectors for semantic matching.
