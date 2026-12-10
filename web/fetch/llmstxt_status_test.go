package fetch

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestProbeLLMSTxtOnlyDefinitiveOn200404410(t *testing.T) {
	for _, c := range []struct {
		status     int
		body       string
		wantFound  bool
		definitive bool
	}{
		{200, "# Site\n> docs", true, true},
		{200, "<!doctype html><html>", false, true},
		{404, "", false, true},
		{410, "", false, true},
		{403, "", false, false},
		{429, "", false, false},
		{500, "", false, false},
		{503, "", false, false},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(c.status)
			_, _ = w.Write([]byte(c.body))
		}))
		found, def := probeLLMSTxt(context.Background(), noRedirects(srv.Client()), srv.URL)
		srv.Close()
		if found != c.wantFound || def != c.definitive {
			t.Errorf("status %d: found=%v definitive=%v, want %v/%v", c.status, found, def, c.wantFound, c.definitive)
		}
	}
}
