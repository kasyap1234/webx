package boot

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/kasyap1234/webx/internal/config"
	"github.com/kasyap1234/webx/web/fetch"
)

func load(t *testing.T, kv map[string]string) config.Config {
	t.Helper()
	c, err := config.Load(func(k string) string { return kv[k] })
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestApplyInstallsLibrarySettings(t *testing.T) {
	prev := fetch.Configure(fetch.Settings{})
	t.Cleanup(func() { fetch.Configure(prev) })

	if err := Apply(load(t, map[string]string{"WEBX_LLM_MODEL": "m"})); err != nil {
		t.Fatal(err)
	}
	if !fetch.LLMConfigured() {
		t.Fatal("LLM settings not installed into fetch")
	}
}

func TestApplyRejectsUnreadableWeights(t *testing.T) {
	c := load(t, map[string]string{"WEBX_SEARCH_WEIGHTS": filepath.Join(t.TempDir(), "missing.json")})
	err := Apply(c)
	if err == nil || !strings.Contains(err.Error(), "WEBX_SEARCH_WEIGHTS") {
		t.Fatalf("err = %v", err)
	}
}

func TestPolicyFollowsSecuritySettings(t *testing.T) {
	p := Policy(load(t, map[string]string{"WEBX_BLOCK_PRIVATE": "0", "WEBX_ALLOW_DOMAINS": "A.com", "WEBX_DENY_DOMAINS": "x.io"}))
	if p.BlockPrivate || !reflect.DeepEqual(p.Allow, []string{"a.com"}) || !reflect.DeepEqual(p.Deny, []string{"x.io"}) {
		t.Fatalf("policy = %+v", p)
	}
	if !Policy(load(t, nil)).BlockPrivate {
		t.Fatal("private targets must be blocked by default")
	}
}

func TestMCPOriginsIncludeCORSOrigins(t *testing.T) {
	o := MCPOptions(load(t, map[string]string{
		"WEBX_CORS_ORIGINS": "https://a.example, https://b.example", "WEBX_MCP_ORIGINS": "https://c.example",
	}))
	want := []string{"https://c.example", "https://a.example", "https://b.example"}
	if !reflect.DeepEqual(o.Origins, want) {
		t.Fatalf("origins = %v, want %v", o.Origins, want)
	}
}

func TestServeOptionsJobRetention(t *testing.T) {
	if ttl := ServeOptions(load(t, map[string]string{"WEBX_JOB_TTL": "0"})).JobTTL; ttl >= 0 {
		t.Fatalf("WEBX_JOB_TTL=0 must disable retention, got %v", ttl)
	}
	if ttl := ServeOptions(load(t, map[string]string{"WEBX_JOB_TTL": "-1h"})).JobTTL; ttl >= 0 {
		t.Fatalf("negative WEBX_JOB_TTL must disable retention, got %v", ttl)
	}
	if ttl := ServeOptions(load(t, nil)).JobTTL; ttl <= 0 {
		t.Fatalf("default retention must be positive, got %v", ttl)
	}
}

func TestWarningsFlagTypos(t *testing.T) {
	w := Warnings([]string{"WEBX_LLM_BASE", "WEBX_LLM_BAES", "HOME"})
	if len(w) != 1 || !strings.Contains(w[0], "WEBX_LLM_BAES") {
		t.Fatalf("warnings = %v", w)
	}
}
