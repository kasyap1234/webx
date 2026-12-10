package docs

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// TestExportThenPull publishes a pack the way CI does (Export into a release
// directory, merged with a previous index) and installs it the way users do.
func TestExportThenPull(t *testing.T) {
	t.Setenv("WEBX_EMBED_MODEL", "")
	site := newDocsSite(t)
	builder := Store{Dir: t.TempDir()}
	buildDemo(t, builder, site, "1.0.0")

	release := t.TempDir()
	if _, err := builder.Export(release); err != nil {
		t.Fatal(err)
	}
	// A later run builds a newer version in a fresh store; the old entry must survive the merge.
	next := Store{Dir: t.TempDir()}
	buildDemo(t, next, site, "1.1.0")
	idx, err := next.Export(release)
	if err != nil || len(idx.Packs) != 2 || idx.Packs[0].Version != "1.1.0" {
		t.Fatalf("merged index = %+v, %v", idx, err)
	}
	if _, err := os.Stat(filepath.Join(release, idx.Packs[0].File)); err != nil {
		t.Fatalf("asset missing: %v", err)
	}

	srv := httptest.NewServer(http.FileServer(http.Dir(release)))
	t.Cleanup(srv.Close)
	user := Store{Dir: t.TempDir()}
	p := &Puller{HTTP: srv.Client(), BaseURL: srv.URL, Store: user}
	for _, spec := range []Spec{{Lib: "demo", Version: "1.0.0"}, {Lib: "demo"}} {
		if _, _, err := p.Pull(context.Background(), spec); err != nil {
			t.Fatalf("pull %s: %v", spec, err)
		}
	}
	if !user.Has(NPM, "demo", "1.0.0") || !user.Has(NPM, "demo", "1.1.0") {
		t.Error("both versions should be installed")
	}
}

func TestAssetNameIsReleaseSafe(t *testing.T) {
	if got := AssetName(NPM, "@types/node", "20.1.0"); got != "npm--_types_node--20.1.0.db" {
		t.Errorf("AssetName = %q", got)
	}
}
