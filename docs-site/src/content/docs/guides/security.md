---
title: Security and self-hosting
description: The SSRF policy, authentication, tenancy, admin routes, trusted proxies, webhook signatures and a production checklist.
---

A public webx server fetches arbitrary URLs on behalf of callers, so it must not become a proxy into your network. These are the defaults and how to tune them.

## Outbound target policy (SSRF)

One policy guards every outbound fetch on the server: scrape, search providers, research, jobs, schedules, webhooks and render.

- **Private ranges are blocked by default** — private, loopback, link-local, cloud-metadata and reserved addresses.
- **Enforced at dial time**, on the address actually connected to after DNS resolution, so DNS rebinding cannot swap in an internal IP. Every redirect hop is re-checked, and Chrome subresource requests go through the same policy.
- **Fails closed.** If DNS cannot be resolved the target is refused (HTTP 403 from the server, exit code 4 in the CLI), not allowed.
- **Proxies:** a caller-supplied `proxy` is refused unless the host is in `WEBX_PROXY_ALLOW`.

| Variable | Effect |
|---|---|
| `WEBX_BLOCK_PRIVATE` | `0` / `false` / `off` disables private-range blocking (intranet deployments only) |
| `WEBX_ALLOW_DOMAINS` | When set, only these domains (and subdomains) may be fetched |
| `WEBX_DENY_DOMAINS` | These domains (and subdomains) are always refused |
| `WEBX_PROXY_ALLOW` | Proxies callers may route through (`host` or `host:port`, comma-separated) |

The CLI runs with no guard by default: you are the operator. The policy applies to `serve` and `webxd`.

## Authentication and tenancy

- With **no** key configured the server is open — the honest self-host default for localhost. Set `WEBX_API_KEY` for anything reachable from a network. Then every route except `/health`, `/ready` and `/version` needs `Authorization: Bearer <key>`. Credential lookup errors are treated as "auth required", never as "open".
- `POST /keys` (admin) issues per-user keys, stored as sha256, with per-key `rpm`, `concurrency` and `monthly_units`. More than 3 keys needs a license.
- **Isolation:** jobs belong to the key that created them (list, read, cancel and retry are scoped to the owner), and job IDs are 128-bit random hex. Cookie-jar sessions and live page sessions are namespaced per key, and each tenant has its own index (a bounded LRU of open handles, `WEBX_TENANT_INDEX_MAX`). Session names are limited to 1–64 characters of `[A-Za-z0-9_-]`.
- **Admin-only:** `/metrics` (route-pattern labels, never raw paths; set `WEBX_METRICS_PUBLIC=1` to expose it to your scraper without a key), `/schedules`, key management and `/audit`.

## Rate limiting behind a proxy

Per-IP limits (`WEBX_RATE_RPM`, default 240/min) key on the socket peer. `X-Forwarded-For` is honored only from peers listed in `WEBX_TRUSTED_PROXIES` (CIDRs or IPs); otherwise a spoofed header cannot pick its own bucket. Set it to your reverse proxy's address when you run behind Caddy or a load balancer. `WEBX_MAX_CONCURRENCY` caps global in-flight requests (over the cap: 429 with `Retry-After`).

## Webhooks

Jobs accept `webhook_url` (and `webhook_secret`, or Firecrawl's `webhook.secret`). When a secret is set — or `WEBX_WEBHOOK_SECRET` as the fallback — each delivery carries:

```text
X-Webx-Timestamp: 1765324800
X-Webx-Signature: sha256=<hex HMAC-SHA256(secret, timestamp + "." + body)>
```

Verify by recomputing the HMAC over the timestamp, a literal dot, and the raw request body; compare in constant time and reject timestamps older than a few minutes. Deliveries retry up to 3 times (2s then 8s backoff) on network errors and 5xx; a 4xx is final and redirects are not followed. The target is re-vetted against the SSRF policy at delivery time.

```python
import hmac, hashlib
def valid(secret, ts, body, sig):
    mac = hmac.new(secret.encode(), ts.encode() + b"." + body, hashlib.sha256).hexdigest()
    return hmac.compare_digest("sha256=" + mac, sig)
```

## MCP over HTTP

`POST /mcp` checks the `Origin` header: no origin (CLI clients) and loopback origins pass; others need `WEBX_MCP_ORIGINS` or `WEBX_CORS_ORIGINS`. `GET /mcp` returns 405. See [MCP](/guides/mcp/).

## Other behavior worth knowing

- **robots.txt** follows RFC 9309: a 4xx means no rules, but a 5xx or network failure is treated as *disallow all*.
- **Content is untrusted.** Scrape output carries `warnings[]` for hidden text and instruction-hijack phrasing; agents should surface them.
- **Containers** run as a non-root user; compose binds to `127.0.0.1` (`WEBX_BIND` to change) and the browserless sidecar needs a token.

## Production checklist

- [ ] `WEBX_API_KEY` set
- [ ] `WEBX_BLOCK_PRIVATE` left on
- [ ] `WEBX_TRUSTED_PROXIES` set if behind a proxy
- [ ] `WEBX_RATE_RPM` and `WEBX_MAX_CONCURRENCY` sized for your tenants
- [ ] `WEBX_WEBHOOK_SECRET` if tenants use webhooks
- [ ] `--store pg` before running more than one replica
- [ ] `WEBX_JOB_TTL` for retention (default 168h)
- [ ] TLS terminated in front (the `cloud` compose profile uses Caddy)

Compose profiles and topologies are in [Self-hosting webxd](/guides/self-hosting/). The Postgres store has unit coverage but has not been exercised against a real database in CI yet; test your deployment before relying on it.
