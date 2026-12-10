package config

// schema declares every setting once. Defaults are the values webx has
// always used; "" means unset (the library picks its own dynamic default,
// e.g. ~/.webx/index.db).
func (c *Config) schema() []field {
	httpURL := urlWith("http", "https")
	cdpURL := urlWith("http", "https", "ws", "wss")
	proxyURL := urlWith("http", "https", "socks5", "socks5h")

	return []field{
		// ── Config ──
		strField(&c.File, "WEBX_CONFIG", "Config", "Path of the config file (default ~/.webx/config.toml); environment variables override it.", "", nil),

		// ── Fetch ──
		strField(&c.Fetch.Proxy, "WEBX_PROXY", "Fetch", "Default outbound proxy (http, https, socks5, socks5h URL); always trusted.", "", proxyURL),
		listField(&c.Fetch.ProxyAllow, "WEBX_PROXY_ALLOW", "Fetch", "Comma list of host or host:port proxies callers may request while the SSRF policy is active.", true, hostOrHostPort),
		strField(&c.Fetch.BotKey, "WEBX_BOT_KEY", "Fetch", "Web Bot Auth: Ed25519 JWK key file used to sign requests.", "", nil).secret(),
		strField(&c.Fetch.BotDirectory, "WEBX_BOT_DIRECTORY", "Fetch", "Web Bot Auth: URL of the signature-agent key directory.", "", httpURL),
		intField(&c.Fetch.CrawlConcurrency, "WEBX_CRAWL_CONCURRENCY", "Fetch", "Default parallel fetches for a crawl.", 4, 1),

		// ── Render ──
		strField(&c.Render.Engine, "WEBX_RENDER_ENGINE", "Render", "Default render engine: chrome | light (lightpanda). Empty = chrome.", "", oneOf("chrome", "light", "lightpanda")),
		strField(&c.Render.URL, "WEBX_RENDER_URL", "Render", "Remote render service URL (keeps the binary Chrome-free).", "", httpURL),
		strField(&c.Render.CDPURL, "WEBX_CDP_URL", "Render", "Attach to an existing Chrome DevTools endpoint instead of launching one.", "", cdpURL),
		strField(&c.Render.LightpandaURL, "WEBX_LIGHTPANDA_URL", "Render", "Lightpanda CDP server to attach to (default: :9222, else spawn locally).", "", cdpURL),
		strField(&c.Render.ChromeBin, "WEBX_CHROME_BIN", "Render", "Chrome/Chromium executable to launch.", "", nil),
		intField(&c.Render.Browsers, "WEBX_RENDER_BROWSERS", "Render", "Max live browsers (LRU).", 2, 1),
		intField(&c.Render.Tabs, "WEBX_RENDER_TABS", "Render", "Max concurrent pages.", 8, 1),
		intField(&c.Render.Sessions, "WEBX_RENDER_SESSIONS", "Render", "Max named page sessions.", 8, 1),
		durField(&c.Render.SessionTTL, "WEBX_RENDER_SESSION_TTL", "Render", "Idle page-session lifetime.", "10m", false),
		boolField(&c.Render.Headful, "WEBX_RENDER_HEADFUL", "Render", "Launch a visible Chrome window.", false),

		// ── Search ──
		listField(&c.Search.SearxngURLs, "WEBX_SEARXNG_URL", "Search", "SearXNG instance URL(s), comma-separated (rotated on failure).", false, httpURL),
		strField(&c.Search.BraveKey, "WEBX_BRAVE_API_KEY", "Search", "Brave Search API key (also BRAVE_API_KEY).", "", nil).withAlias("BRAVE_API_KEY").secret(),
		strField(&c.Search.MojeekKey, "WEBX_MOJEEK_API_KEY", "Search", "Mojeek API key (also MOJEEK_API_KEY).", "", nil).withAlias("MOJEEK_API_KEY").secret(),
		strField(&c.Search.KagiToken, "WEBX_KAGI_API_TOKEN", "Search", "Kagi API token (also KAGI_API_TOKEN).", "", nil).withAlias("KAGI_API_TOKEN").secret(),
		strField(&c.Search.GithubToken, "WEBX_GITHUB_TOKEN", "Search", "GitHub token — raises code-search rate limits (also GITHUB_TOKEN).", "", nil).withAlias("GITHUB_TOKEN").secret(),
		durField(&c.Search.ProviderTimeout, "WEBX_SEARCH_PROVIDER_TIMEOUT", "Search", "Per-provider deadline in the search fan-out.", "4s", false),
		durField(&c.Search.Timeout, "WEBX_SEARCH_TIMEOUT", "Search", "Overall search fan-out deadline.", "10s", false),
		strField(&c.Search.WeightsFile, "WEBX_SEARCH_WEIGHTS", "Search", "JSON file of learned fusion weights (from `webx eval --fit`); must be readable when set.", "", nil),

		// ── Index / Embed ──
		strField(&c.Index.DB, "WEBX_INDEX_DB", "Index", "Index database path (default ~/.webx/index.db).", "", nil),
		strField(&c.Index.EmbedModel, "WEBX_EMBED_MODEL", "Index", "Embedding model name; setting it turns on semantic search.", "", nil),
		strField(&c.Index.EmbedBase, "WEBX_EMBED_BASE", "Index", "OpenAI-compatible embeddings base URL (default http://localhost:11434/v1).", "", httpURL),
		strField(&c.Index.EmbedKey, "WEBX_EMBED_KEY", "Index", "Bearer key for the embeddings endpoint.", "", nil).secret(),
		strField(&c.Index.EmbedMode, "WEBX_INDEX_EMBED", "Index", "Embedding granularity: chunk | page.", "chunk", oneOf("chunk", "page")),
		intField(&c.Index.ANNMin, "WEBX_ANN_MIN", "Index", "Vector count from which the ANN graph is built.", 250_000, 1),

		// ── LLM ──
		strField(&c.LLM.Base, "WEBX_LLM_BASE", "LLM", "OpenAI-compatible chat base URL (default http://localhost:11434/v1).", "", httpURL),
		strField(&c.LLM.Model, "WEBX_LLM_MODEL", "LLM", "Chat model name (default llama3.1).", "", nil),
		strField(&c.LLM.Key, "WEBX_LLM_KEY", "LLM", "Bearer key for the chat endpoint.", "", nil).secret(),
		intField(&c.LLM.MaxTokens, "WEBX_LLM_MAX_TOKENS", "LLM", "Max tokens per completion.", 4096, 1),
		durField(&c.LLM.Timeout, "WEBX_LLM_TIMEOUT", "LLM", "Per-request timeout; a bare integer means seconds.", "120s", true),

		// ── Server ──
		strField(&c.Server.APIKey, "WEBX_API_KEY", "Server", "Master API key: required by the server, sent by the CLI/SDK client.", "", nil).secret(),
		strField(&c.Server.APIURL, "WEBX_API_URL", "Server", "Run supported commands on this webx server instead of locally.", "", httpURL),
		listField(&c.Server.TrustedProxies, "WEBX_TRUSTED_PROXIES", "Server", "Comma list of IPs/CIDRs whose X-Forwarded-For is trusted.", false, addrOrCIDR),
		boolField(&c.Server.MetricsPublic, "WEBX_METRICS_PUBLIC", "Server", "Serve /metrics without authentication.", false),
		strField(&c.Server.UpgradeURL, "WEBX_UPGRADE_URL", "Server", "Where 402 responses send users to buy a license.", "", httpURL),
		strField(&c.Server.WebhookSecret, "WEBX_WEBHOOK_SECRET", "Server", "Default HMAC secret for job webhooks.", "", nil).secret(),
		listField(&c.Server.CORSOrigins, "WEBX_CORS_ORIGINS", "Server", "Allowed browser origins, comma-separated or *; empty = CORS off.", false, nil),
		intField(&c.Server.RateRPM, "WEBX_RATE_RPM", "Server", "Per-client requests per minute (0 = default).", 240, 0),
		intField(&c.Server.MaxConcurrency, "WEBX_MAX_CONCURRENCY", "Server", "Global in-flight request cap (0 = unlimited).", 0, 0),
		intField(&c.Server.TenantIndexMax, "WEBX_TENANT_INDEX_MAX", "Server", "Max per-tenant indexes kept open.", 64, 1),

		// ── Security ──
		boolField(&c.Security.BlockPrivate, "WEBX_BLOCK_PRIVATE", "Security", "Refuse private/loopback/link-local targets (SSRF guard). Set 0 for intranet use.", true),
		boolField(&c.Security.AllowNAT64, "WEBX_ALLOW_NAT64", "Security", "Allow NAT64 64:ff9b::/96 targets whose embedded IPv4 is public.", false),
		listField(&c.Security.AllowDomains, "WEBX_ALLOW_DOMAINS", "Security", "When set, only these domains (and subdomains) may be fetched.", true, domain),
		listField(&c.Security.DenyDomains, "WEBX_DENY_DOMAINS", "Security", "Domains (and subdomains) that are never fetched.", true, domain),
		strField(&c.Security.License, "WEBX_LICENSE", "Security", "License file path or inline license JSON (default ~/.webx/license.json).", "", nil).secret(),
		strField(&c.Security.LicensePubKey, "WEBX_LICENSE_PUBKEY", "Security", "Override the license verification key (base64 Ed25519; dev/testing).", "", ed25519PubKey),

		// ── Jobs / daemon ──
		retentionField(&c.Jobs.TTL, "WEBX_JOB_TTL", "Jobs", "Finished-job retention; 0 (or negative) disables the sweep.", "168h"),
		strField(&c.Jobs.Addr, "WEBXD_ADDR", "Jobs", "webxd listen address.", ":8080", nil),
		strField(&c.Jobs.Store, "WEBXD_STORE", "Jobs", "webxd job store: pg | sqlite.", "pg", oneOf("pg", "postgres", "sqlite")),
		strField(&c.Jobs.DSN, "WEBXD_DSN", "Jobs", "webxd store DSN: postgres://… or a sqlite file path.", "", nil).secret(),
		intField(&c.Jobs.Workers, "WEBXD_WORKERS", "Jobs", "webxd job workers.", 4, 1),

		// ── MCP ──
		strField(&c.MCP.Tools, "WEBX_MCP_TOOLS", "MCP", "Exposed tools: default | all | comma list.", "", nil),
		listField(&c.MCP.Origins, "WEBX_MCP_ORIGINS", "MCP", "Extra browser origins allowed on /mcp (loopback always is).", false, nil),

		// ── Docs ──
		strField(&c.Docs.Dir, "WEBX_DOCS_DIR", "Docs", "Offline doc-pack directory (default ~/.webx/docs).", "", nil),
		strField(&c.Docs.PacksURL, "WEBX_DOCPACKS_URL", "Docs", "Remote doc-pack index base URL.", "", httpURL),

		// ── Eval ──
		strField(&c.Eval.ExaKey, "EXA_API_KEY", "Eval", "Exa key for `webx eval --vs exa`.", "", nil).secret(),
		strField(&c.Eval.TavilyKey, "TAVILY_API_KEY", "Eval", "Tavily key for `webx eval --vs tavily`.", "", nil).secret(),
		strField(&c.Eval.FirecrawlKey, "FIRECRAWL_API_KEY", "Eval", "Firecrawl key for `webx eval --vs firecrawl`.", "", nil).secret(),
		strField(&c.Eval.FirecrawlBase, "FIRECRAWL_BASE_URL", "Eval", "Firecrawl-compatible base URL (default https://api.firecrawl.dev).", "", httpURL),

		// ── Fulfil (webxl) ──
		strField(&c.Fulfill.MaintainerKey, "WEBX_MAINTAINER_KEY", "Fulfil", "webxl: Ed25519 signing-key file (required by webxl).", "", nil).secret(),
		strField(&c.Fulfill.PolarSecret, "POLAR_WEBHOOK_SECRET", "Fulfil", "webxl: Polar webhook secret.", "", nil).secret(),
		strField(&c.Fulfill.PolarTiers, "POLAR_TIERS", "Fulfil", "webxl: product_id:tier[:days],… for Polar.", "", tierMap),
		strField(&c.Fulfill.StripeSecret, "STRIPE_WEBHOOK_SECRET", "Fulfil", "webxl: Stripe endpoint secret (whsec_…).", "", nil).secret(),
		strField(&c.Fulfill.StripeTiers, "STRIPE_TIERS", "Fulfil", "webxl: price_id:tier[:days],… for Stripe.", "", tierMap),
		strField(&c.Fulfill.StripeAPIKey, "STRIPE_SECRET_KEY", "Fulfil", "webxl: Stripe API key (sk_…).", "", nil).secret(),
		strField(&c.Fulfill.ResendKey, "RESEND_API_KEY", "Fulfil", "webxl: Resend key; without it licenses spool to MAILBOX_DIR.", "", nil).secret(),
		strField(&c.Fulfill.From, "LICENSE_FROM", "Fulfil", "webxl: license email sender.", "", nil),
		strField(&c.Fulfill.MailboxDir, "MAILBOX_DIR", "Fulfil", "webxl: spool directory (default ~/.webx/mailbox).", "", nil),
		strField(&c.Fulfill.Addr, "ADDR", "Fulfil", "webxl: listen address.", ":8090", nil),

		// ── Dev ──
		strField(&c.Dev.BenchBase, "WEBX_BENCH_BASE", "Dev", "bench: base URL of the webx server under test.", "", httpURL),
		strField(&c.Dev.TestPGDSN, "WEBX_TEST_PG_DSN", "Dev", "Integration tests: Postgres DSN.", "", nil).secret(),
	}
}
