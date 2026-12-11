package serve

import (
	"time"

	"github.com/kasyap1234/webx/internal/license"
	"github.com/kasyap1234/webx/internal/mcp"
	"github.com/kasyap1234/webx/web/netguard"
)

// Defaults applied by Options.resolve.
const (
	defaultRateRPM    = 240 // generous single-tenant default; tighten per deploy
	defaultJobTTL     = 7 * 24 * time.Hour
	defaultUpgradeURL = "https://github.com/kasyap1234/webx#pricing"
)

// Options configures a Server. The package never reads the environment;
// the host program builds Options from its validated configuration. The
// zero value is a safe, working server: no auth, private targets blocked,
// CORS off, default limits.
type Options struct {
	APIKey         string           // master key; "" with no stored keys = open server
	Policy         *netguard.Policy // outbound target policy; nil → block private targets
	License        *license.License // nil = free tier
	TrustedProxies []string         // IPs/CIDRs whose X-Forwarded-For is honoured
	MetricsPublic  bool             // serve /metrics without auth
	UpgradeURL     string           // 402 upsell link; "" → project pricing page
	WebhookSecret  string           // default HMAC secret for job webhooks
	CORSOrigins    []string         // allowed browser origins or "*"; empty = CORS off
	RateRPM        int              // per-client requests/minute; <= 0 → 240
	MaxConcurrency int              // global in-flight cap; <= 0 → unlimited
	TenantIndexMax int              // open per-tenant indexes; <= 0 → 64
	JobTTL         time.Duration    // finished-job retention; 0 → 7 days, negative disables
	MCP            mcp.Options      // /mcp endpoint configuration
}

// resolve fills defaults so the rest of the package reads plain values.
func (o Options) resolve() Options {
	if o.Policy == nil {
		o.Policy = &netguard.Policy{BlockPrivate: true}
	}
	if o.RateRPM <= 0 {
		o.RateRPM = defaultRateRPM
	}
	if o.TenantIndexMax <= 0 {
		o.TenantIndexMax = defaultTenantIndexMax
	}
	if o.UpgradeURL == "" {
		o.UpgradeURL = defaultUpgradeURL
	}
	if o.JobTTL == 0 {
		o.JobTTL = defaultJobTTL
	}
	return o
}
