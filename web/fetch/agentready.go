package fetch

// agentready.go — how agent-friendly is this host? One struct answering
// what every agent asks before trusting a site: does it publish llms.txt,
// does it serve markdown natively, which AI crawlers does robots.txt allow,
// does it expose WebMCP tools, and what schema.org types does it carry.
// Nobody else emits this; it's all metadata we can compute cheaply.
import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"sync"
)

// AgentReady is the host's agent-friendliness report.
type AgentReady struct {
	MarkdownNative bool              `json:"markdown_native,omitempty"` // origin served text/markdown directly
	LLMsTxt        string            `json:"llms_txt,omitempty"`        // URL when /llms.txt exists
	AIBots         map[string]string `json:"ai_bots,omitempty"`         // bot → allowed|blocked|unmentioned
	JSONLDTypes    []string          `json:"jsonld_types,omitempty"`    // schema.org @types present
	WebMCP         bool              `json:"webmcp,omitempty"`          // navigator.modelContext detected (render only)
	AgentTools     []string          `json:"agent_tools,omitempty"`     // WebMCP tool names when listable
	APICatalog     string            `json:"api_catalog,omitempty"`     // /.well-known/api-catalog URL (IETF api-catalog — ARD's site catalog)
	// Compliance surface — what an accountable agent checks before consuming:
	TDMReserved bool     `json:"tdm_reserved,omitempty"` // TDMRep well-known or tdm-reservation header — EU text/data-mining opt-out
	AITxt       bool     `json:"ai_txt,omitempty"`       // /ai.txt present (spawning.ai-style consent file)
	AgentsMD    bool     `json:"agents_md,omitempty"`    // /AGENTS.md present (agent instructions standard)
	AgentCard   string   `json:"agent_card,omitempty"`   // /.well-known/agent.json — A2A agent card URL
	Sitemaps    []string `json:"sitemaps,omitempty"`     // Sitemap: lines from robots.txt — the host's own map
}

// aiBotAgents are the crawlers sites explicitly gate in robots.txt.
var aiBotAgents = []string{
	"gptbot", "claudebot", "ccbot", "google-extended", "bytespider",
	"amazonbot", "perplexitybot", "anthropic-ai", "chatgpt-user", "meta-externalagent",
}

// hostProber carries what the probes share: a pooled client honoring the
// fetch's proxy/TLS/policy settings, and the robots cache.
type hostProber struct {
	client *http.Client
	robots *RobotsChecker
}

// probeAgentReady fills Document.AgentReady from host metadata. Probes are
// small well-known GETs — robots.txt, a few standards files — best-effort,
// issued concurrently so the report costs one round-trip, not seven.
func probeAgentReady(ctx context.Context, p hostProber, finalURL *url.URL, doc *Document, respHeader http.Header) {
	ar := &AgentReady{}
	if doc.AgentReady != nil && doc.AgentReady.MarkdownNative {
		ar.MarkdownNative = true
	}
	if doc.LLMSTxt {
		ar.LLMsTxt = finalURL.Scheme + "://" + finalURL.Host + "/llms.txt"
	}
	// TDMRep — the EU's machine-readable text/data-mining reservation:
	// /.well-known/tdmrep.json or the tdm-reservation response header.
	headerTDM := respHeader != nil && strings.EqualFold(strings.TrimSpace(respHeader.Get("tdm-reservation")), "1")

	var wg sync.WaitGroup
	probe := func(dst *string, path string, wantCT ...string) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			*dst = p.probeWellKnown(ctx, finalURL, path, wantCT...)
		}()
	}
	var catalog, card, tdm, aiTxt, agentsMD string
	probe(&catalog, "/.well-known/api-catalog", "json", "linkset")
	probe(&card, "/.well-known/agent.json", "json")
	if !headerTDM {
		probe(&tdm, "/.well-known/tdmrep.json", "json")
	}
	probe(&aiTxt, "/ai.txt", "text")
	probe(&agentsMD, "/AGENTS.md", "text", "markdown")
	rf := p.robots.file(ctx, finalURL)
	wg.Wait()

	if rf.present {
		ar.AIBots = aiBotPolicy(rf)
		ar.Sitemaps = rf.sitemaps
	}
	ar.APICatalog, ar.AgentCard = catalog, card
	ar.TDMReserved = headerTDM || tdm != ""
	ar.AITxt, ar.AgentsMD = aiTxt != "", agentsMD != ""
	ar.JSONLDTypes = jsonldTypes(doc.JSONLD)
	// Always attach — an empty agent_ready{} distinguishes "probed, host
	// exposes nothing" from "flag not passed" in JSON output.
	doc.AgentReady = ar
}

// jsonldTypes collects the distinct schema.org @type names across entities.
func jsonldTypes(entities []json.RawMessage) []string {
	var types []string
	for _, raw := range entities {
		var probe struct {
			Type any `json:"@type"`
		}
		if json.Unmarshal(raw, &probe) != nil {
			continue
		}
		switch t := probe.Type.(type) {
		case string:
			types = appendIfNew(types, t)
		case []any:
			for _, v := range t {
				if s, ok := v.(string); ok {
					types = appendIfNew(types, s)
				}
			}
		}
	}
	return types
}

// probeWellKnown GETs a well-known/site-root file and returns its URL when
// it answers 200 with one of the expected content-type fragments.
func (p hostProber) probeWellKnown(ctx context.Context, u *url.URL, path string, wantCT ...string) string {
	target := u.Scheme + "://" + u.Host + path
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return ""
	}
	signBotRequest(req)
	resp, err := p.client.Do(req)
	if err != nil {
		return ""
	}
	defer drainClose(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	for _, w := range wantCT {
		if strings.Contains(ct, w) {
			return target
		}
	}
	return ""
}

func appendIfNew(xs []string, s string) []string {
	for _, x := range xs {
		if x == s {
			return xs
		}
	}
	return append(xs, s)
}

// aiBotPolicy reports, per known AI crawler, whether robots.txt lets it
// fetch the site root: "blocked" when its group (or *) disallows /, else
// "allowed". Per-path nuance is intentionally not reported.
func aiBotPolicy(rf *robotsFile) map[string]string {
	out := make(map[string]string, len(aiBotAgents))
	for _, bot := range aiBotAgents {
		if rf.allowed(bot, "/") {
			out[bot] = "allowed"
		} else {
			out[bot] = "blocked"
		}
	}
	return out
}
