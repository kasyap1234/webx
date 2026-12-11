package main

import (
	"errors"
	"flag"
	"io"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/kasyap1234/webx/internal/config"
)

func env(kv map[string]string) func(string) string { return func(k string) string { return kv[k] } }

func TestParseConfigDefaultsAndPrecedence(t *testing.T) {
	cases := []struct {
		name string
		args []string
		env  map[string]string
		want daemon
	}{
		{"defaults", []string{"--dsn", "postgres://x"}, nil,
			daemon{Addr: ":8080", Backend: "pg", DSN: "postgres://x", Workers: 4}},
		{"env", nil, map[string]string{"WEBXD_ADDR": ":9", "WEBXD_STORE": "sqlite", "WEBXD_DSN": "/tmp/j.db", "WEBXD_WORKERS": "7"},
			daemon{Addr: ":9", Backend: "sqlite", DSN: "/tmp/j.db", Workers: 7}},
		{"flags beat env", []string{"--addr", ":1", "--workers", "2"}, map[string]string{"WEBXD_ADDR": ":9", "WEBXD_WORKERS": "7", "WEBXD_DSN": "d"},
			daemon{Addr: ":1", Backend: "pg", DSN: "d", Workers: 2}},
		{"postgres alias", []string{"--store", "postgres", "--dsn", "d"}, nil,
			daemon{Addr: ":8080", Backend: "pg", DSN: "d", Workers: 4}},
	}
	for _, c := range cases {
		got, err := parseConfig(c.args, env(c.env), io.Discard)
		got.Cfg = config.Config{} // the full config is covered by internal/config
		if err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %+v, %v; want %+v", c.name, got, err, c.want)
		}
	}
}

func TestParseConfigRejects(t *testing.T) {
	cases := []struct {
		name string
		args []string
		env  map[string]string
		want string
	}{
		{"pg without dsn", nil, nil, "--dsn"},
		{"unknown store", []string{"--store", "mysql"}, nil, "unknown --store"},
		{"zero workers", []string{"--store", "sqlite", "--workers", "0"}, nil, "--workers"},
		{"negative workers via env", []string{"--store", "sqlite"}, map[string]string{"WEBXD_WORKERS": "-3"}, "WEBXD_WORKERS"},
		{"invalid shared setting fails fast", []string{"--store", "sqlite"}, map[string]string{"WEBX_BLOCK_PRIVATE": "nope", "WEBX_RATE_RPM": "x"}, "WEBX_BLOCK_PRIVATE"},
		{"every problem reported", []string{"--store", "sqlite"}, map[string]string{"WEBX_BLOCK_PRIVATE": "nope", "WEBX_RATE_RPM": "x"}, "WEBX_RATE_RPM"},
		{"garbage workers env", []string{"--store", "sqlite"}, map[string]string{"WEBXD_WORKERS": "4x"}, "WEBXD_WORKERS"},
		{"empty addr", []string{"--store", "sqlite", "--addr", ""}, nil, "--addr"},
		{"stray arg", []string{"--store", "sqlite", "extra"}, nil, "unexpected argument"},
		{"unknown flag", []string{"--nope"}, nil, "flag provided but not defined"},
	}
	for _, c := range cases {
		_, err := parseConfig(c.args, env(c.env), io.Discard)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want it to mention %q", c.name, err, c.want)
		}
	}
}

func TestParseConfigHelp(t *testing.T) {
	var out strings.Builder
	_, err := parseConfig([]string{"-h"}, env(nil), &out)
	if !errors.Is(err, flag.ErrHelp) || !strings.Contains(out.String(), "--dsn") && !strings.Contains(out.String(), "-dsn") {
		t.Fatalf("help: err=%v out=%q", err, out.String())
	}
}

func TestOpenStoreSQLite(t *testing.T) {
	st, err := openStore(daemon{Backend: "sqlite", DSN: filepath.Join(t.TempDir(), "jobs.db")})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
}
