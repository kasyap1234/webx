package config

// file.go — ~/.webx/config.toml: durable defaults for WEBX_* settings.
//
// The file is a flat key = value list (a TOML subset, so no dependency).
// Keys are WEBX_* names, case-insensitive, with the WEBX_ prefix optional
// (`llm_base` == `WEBX_LLM_BASE`). It is layered under the process
// environment: a variable that is set always wins.

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// OSEnv is the process environment accessor — the only direct read of it
// outside tests. Binaries pass it to Load/FilePath.
func OSEnv(key string) string { return os.Getenv(key) }

// EnvNames lists the names of every variable in the process environment,
// for typo detection (see Unknown).
func EnvNames() []string {
	environ := os.Environ()
	names := make([]string, 0, len(environ))
	for _, kv := range environ {
		name, _, _ := strings.Cut(kv, "=")
		names = append(names, name)
	}
	return names
}

// FilePath resolves the config file location: $WEBX_CONFIG, else
// ~/.webx/config.toml. It is empty when no home directory exists.
func FilePath(env func(string) string) string {
	if p := env("WEBX_CONFIG"); p != "" {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".webx", "config.toml")
}

// Layer returns an env lookup that answers from env first and falls back to
// the file values.
func Layer(env func(string) string, file map[string]string) func(string) string {
	return func(key string) string {
		if v := env(key); v != "" {
			return v
		}
		if v, ok := file[key]; ok {
			return v
		}
		// File keys are normalised to WEBX_*; settings outside that
		// namespace (WEBXD_*, POLAR_*, ...) are found by their bare name.
		if !strings.HasPrefix(key, "WEBX_") || strings.HasPrefix(key, "WEBXD_") {
			return file["WEBX_"+key]
		}
		return ""
	}
}

// OSLayered is the standard startup lookup for every binary: the process
// environment over the config file ($WEBX_CONFIG or ~/.webx/config.toml).
// fileKeys are the file's keys (for typo warnings); a broken file yields
// whatever parsed plus a non-nil err the caller should warn about, never a
// reason to refuse to start.
func OSLayered() (get func(string) string, fileKeys []string, path string, err error) {
	path = FilePath(OSEnv)
	file, err := ReadFile(path)
	for k := range file {
		fileKeys = append(fileKeys, k)
	}
	return Layer(OSEnv, file), fileKeys, path, err
}

// ParseFile reads flat `key = value` lines. Blank lines, # comments and
// [section] headers are skipped; values may be "quoted" or bare. Returned
// keys are normalised to WEBX_*; a leading ~/ in values expands to $HOME.
func ParseFile(r io.Reader) (map[string]string, error) {
	out := map[string]string{}
	sc := bufio.NewScanner(r)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] == '#' || line[0] == '[' {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			return out, fmt.Errorf("line %d: expected key = value", n)
		}
		key := strings.ToUpper(strings.TrimSpace(k))
		if !strings.HasPrefix(key, "WEBX_") {
			key = "WEBX_" + key
		}
		out[key] = expandHome(unquote(stripComment(strings.TrimSpace(v))))
	}
	return out, sc.Err()
}

// ReadFile loads and parses the config file at path. A missing file is not
// an error (nil map, nil error): the file is optional.
func ReadFile(path string) (map[string]string, error) {
	if path == "" {
		return nil, nil
	}
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()
	return ParseFile(f)
}

// stripComment drops a trailing `# comment` that follows the value
// (outside quotes).
func stripComment(v string) string {
	if strings.HasPrefix(v, `"`) {
		if end := strings.Index(v[1:], `"`); end >= 0 {
			return v[:end+2]
		}
		return v
	}
	if i := strings.Index(v, " #"); i >= 0 {
		return strings.TrimSpace(v[:i])
	}
	return v
}

func unquote(v string) string {
	if len(v) >= 2 && (v[0] == '"' && v[len(v)-1] == '"' || v[0] == '\'' && v[len(v)-1] == '\'') {
		return v[1 : len(v)-1]
	}
	return v
}

func expandHome(v string) string {
	if rest, ok := strings.CutPrefix(v, "~/"); ok {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, rest)
		}
	}
	return v
}
