---
title: CLI conventions
description: Global flags, exit codes, JSON errors, the config file, webx init and webx version, and which commands support --api.
---

## Global flags

| Flag | Effect |
|---|---|
| `-f, --format text\|json` | Output format. With `json`, errors are also machine-readable (see below). Defaults to `text` |
| `--api <url>` | Run on a remote `webx serve` / `webxd` (or set `WEBX_API_URL`). Sends `WEBX_API_KEY` as a bearer token |
| `-v, --version` | Print the version |

`-f` is a single global flag on every command, so `search`, `map`, `crawl`, `batch`, `ask` and the rest all take it.

## `--api` support

`--api` is honored by `scrape`, `search`, `crawl`, `batch`, `jobs`, `cancel` and `map`. Every other command rejects it with a usage error (exit 2), for example ``--api is not supported by `webx index` ``, rather than silently running locally.

## Exit codes

| Code | Meaning |
|---|---|
| `0` | Success |
| `1` | Generic failure (including unsupported content type) |
| `2` | Usage error: bad flag, missing argument, invalid URL, unsupported `--api` |
| `3` | Network or fetch failure: DNS, connect, timeout, HTTP error, render failure, 5xx from a remote server |
| `4` | Blocked or forbidden: SSRF or domain policy, HTTP 403 |
| `5` | Authentication, payment or quota: HTTP 401, 402, 429, rate limited |
| `130` | Interrupted (SIGINT / SIGTERM). Ctrl-C also shuts down any Chrome webx started |

Stdout is reserved for the command's payload; errors go to stderr. With `-f json`, stderr carries one envelope:

```json
{"error": "403 Forbidden: ...", "code": "forbidden", "exit_code": 4}
```

`code` is a stable machine name (`blocked_by_policy`, `rate_limited`, `payment_required`, `unauthorized`, `network`, `usage`, `interrupted`, and so on); a `payment` object is included when the server returned x402/AP2 metadata. Never retry a 4 or 5 without changing something.

## Config file and `webx init`

```bash
webx init            # write ~/.webx/config.toml, then probe search providers (doctor)
webx init --force    # overwrite an existing file
```

`init` is non-interactive and never overwrites without `--force`. The file holds flat `key = value` defaults for the `WEBX_*` variables (keys are case-insensitive, the `WEBX_` prefix is optional, `~/` expands). It is read once at startup; **a variable already set in the environment wins**. `WEBX_CONFIG` points at a different path. See [Configuration](/start/configuration/).

## `webx version`

```text
$ webx version
webx v0.1.1-... (commit 8f5d370fdbf7, built 2026-12-10T03:08:11Z, go1.27.3 darwin/arm64)
```

The same version string is reported by `GET /version` and in MCP `serverInfo`.
