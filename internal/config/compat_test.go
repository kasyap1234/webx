package config

import (
	"strings"
	"testing"
)

// Regression: webxd/webxl settings live outside the WEBX_ namespace but must
// still come from config.toml (file keys are normalised to WEBX_*).
func TestLayerFindsBareNamesInFile(t *testing.T) {
	file, err := ParseFile(strings.NewReader("webxd_addr = \":9\"\npolar_webhook_secret = \"s\"\nwebx_proxy = \"http://p:1\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	get := Layer(envOf(map[string]string{"WEBXD_ADDR": ":env"}), file)
	c, err := Load(get)
	if err != nil {
		t.Fatal(err)
	}
	if c.Jobs.Addr != ":env" || c.Fulfill.PolarSecret != "s" || c.Fetch.Proxy != "http://p:1" {
		t.Fatalf("layering: %+v %+v %+v", c.Jobs, c.Fulfill, c.Fetch)
	}
	var names []string
	for k := range file {
		names = append(names, k)
	}
	if u := Unknown(names); len(u) != 0 {
		t.Fatalf("file keys flagged as typos: %v", u)
	}
}

// Regression: knobs that older releases accepted must not abort startup.
func TestLegacyValuesStillAccepted(t *testing.T) {
	c, err := Load(envOf(map[string]string{"WEBX_RATE_RPM": "0", "WEBX_JOB_TTL": "-1h"}))
	if err != nil {
		t.Fatalf("RATE_RPM=0 / JOB_TTL=-1h rejected: %v", err)
	}
	if c.Server.RateRPM != 0 {
		t.Errorf("RateRPM = %d, want 0 (serve maps it to the default)", c.Server.RateRPM)
	}
	if c.Jobs.TTL >= 0 {
		t.Errorf("negative TTL = %v, want negative (retention off)", c.Jobs.TTL)
	}
}
