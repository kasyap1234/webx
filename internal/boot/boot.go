// Package boot wires a validated config.Config into the library packages.
// It is the single seam between "what the operator asked for" (internal/config)
// and "what each library does" (their own Settings types), so every binary
// (webx, webxd) configures the libraries identically and
// the libraries themselves stay free of environment access.
package boot

import (
	"encoding/base64"
	"fmt"
	"log/slog"
	"time"

	"github.com/kasyap1234/webx/internal/config"
	"github.com/kasyap1234/webx/internal/license"
	"github.com/kasyap1234/webx/internal/mcp"
	"github.com/kasyap1234/webx/internal/serve"
	"github.com/kasyap1234/webx/web/docs"
	"github.com/kasyap1234/webx/web/eval"
	"github.com/kasyap1234/webx/web/fetch"
	"github.com/kasyap1234/webx/web/index"
	"github.com/kasyap1234/webx/web/netguard"
	"github.com/kasyap1234/webx/web/render"
	"github.com/kasyap1234/webx/web/search"
)

// Apply installs c into every library package. Call it once at startup,
// before any work starts. It fails only on a resource the config points at
// but cannot be used (an unreadable search-weights file).
func Apply(c config.Config) error {
	fetch.Configure(fetch.Settings{
		Proxy:            c.Fetch.Proxy,
		ProxyAllow:       c.Fetch.ProxyAllow,
		BotKey:           c.Fetch.BotKey,
		BotDirectory:     c.Fetch.BotDirectory,
		CrawlConcurrency: c.Fetch.CrawlConcurrency,
		LLM: fetch.LLMSettings{
			Base: c.LLM.Base, Model: c.LLM.Model, Key: c.LLM.Key,
			MaxTokens: c.LLM.MaxTokens, Timeout: c.LLM.Timeout,
		},
	})
	render.Configure(render.Settings{
		Engine: c.Render.Engine, URL: c.Render.URL, CDPURL: c.Render.CDPURL,
		LightpandaURL: c.Render.LightpandaURL, ChromeBin: c.Render.ChromeBin,
		Browsers: c.Render.Browsers, Tabs: c.Render.Tabs, Sessions: c.Render.Sessions,
		SessionTTL: c.Render.SessionTTL, Headful: c.Render.Headful,
	})
	search.Configure(search.Settings{
		SearxngURLs: c.Search.SearxngURLs, BraveKey: c.Search.BraveKey,
		MojeekKey: c.Search.MojeekKey, KagiToken: c.Search.KagiToken,
		GithubToken:     c.Search.GithubToken,
		ProviderTimeout: c.Search.ProviderTimeout, Timeout: c.Search.Timeout,
	})
	index.Configure(index.Settings{
		DB: c.Index.DB, EmbedModel: c.Index.EmbedModel, EmbedBase: c.Index.EmbedBase,
		EmbedKey: c.Index.EmbedKey, PageEmbed: c.Index.EmbedMode == "page", ANNMin: c.Index.ANNMin,
	})
	docs.Configure(docs.Settings{Dir: c.Docs.Dir, PacksURL: c.Docs.PacksURL})
	eval.Configure(eval.Settings{
		ExaKey: c.Eval.ExaKey, TavilyKey: c.Eval.TavilyKey,
		FirecrawlKey: c.Eval.FirecrawlKey, FirecrawlBase: c.Eval.FirecrawlBase,
	})

	if c.Search.WeightsFile != "" {
		w, err := search.LoadWeights(c.Search.WeightsFile)
		if err != nil {
			return fmt.Errorf("WEBX_SEARCH_WEIGHTS: %w", err)
		}
		search.SetWeights(w)
	}
	license.SetPublicKey(licenseKey(c.Security.LicensePubKey))
	return nil
}

// licenseKey decodes the (already validated) base64 override; nil = embedded.
func licenseKey(b64 string) []byte {
	if b64 == "" {
		return nil
	}
	b, _ := base64.StdEncoding.DecodeString(b64)
	return b
}

// Policy builds the outbound-target policy: private ranges blocked unless
// the operator opted out, plus the allow/deny domain lists.
func Policy(c config.Config) *netguard.Policy {
	return &netguard.Policy{
		BlockPrivate: c.Security.BlockPrivate,
		AllowNAT64:   c.Security.AllowNAT64,
		Allow:        c.Security.AllowDomains,
		Deny:         c.Security.DenyDomains,
	}
}

// MCPOptions builds the MCP server options. Origins allowed for CORS are
// allowed for /mcp too.
func MCPOptions(c config.Config) mcp.Options {
	origins := append(append([]string{}, c.MCP.Origins...), c.Server.CORSOrigins...)
	return mcp.Options{Tools: c.MCP.Tools, Origins: origins}
}

// ServeOptions builds the HTTP server options. A license that fails
// verification is logged and the server runs on the free tier.
func ServeOptions(c config.Config) serve.Options {
	lic, err := license.Resolve(c.Security.License)
	if err != nil {
		slog.Warn("webx: license rejected (running free tier)", "err", err)
	}
	ttl := c.Jobs.TTL
	if ttl <= 0 {
		ttl = -time.Second // serve: negative disables retention
	}
	return serve.Options{
		APIKey: c.Server.APIKey, Policy: Policy(c), License: lic,
		TrustedProxies: c.Server.TrustedProxies, MetricsPublic: c.Server.MetricsPublic,
		UpgradeURL: c.Server.UpgradeURL, WebhookSecret: c.Server.WebhookSecret,
		CORSOrigins: c.Server.CORSOrigins, RateRPM: c.Server.RateRPM,
		MaxConcurrency: c.Server.MaxConcurrency, TenantIndexMax: c.Server.TenantIndexMax,
		JobTTL: ttl, MCP: MCPOptions(c),
	}
}

// Warnings returns operator-facing warnings for names (typically the process
// environment keys plus config-file keys): unknown WEBX_* variables are
// almost always typos.
func Warnings(names []string) []string {
	var out []string
	for _, n := range config.Unknown(names) {
		out = append(out, fmt.Sprintf("unknown setting %s ignored (run `webx config` to list valid keys)", n))
	}
	return out
}
