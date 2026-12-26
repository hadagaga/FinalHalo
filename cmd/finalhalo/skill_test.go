package main

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSkillSearchFallback(t *testing.T) {
	dir := t.TempDir()
	cat := filepath.Join(dir, "catalog.json")
	if err := os.WriteFile(cat, []byte(`{"skills":[{"name":"formatting","description":"formatting text"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(dir, "test.toml")
	if err := os.WriteFile(cfg, nil, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FINALHALO_CONFIG", cfg)
	t.Setenv("FINALHALO_API_KEY", "mock")
	t.Setenv("FINALHALO_MODEL", "mock")
	for _, reply := range []string{"[]", "invalid"} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","content":%q}}]}`, reply)
		}))
		t.Setenv("FINALHALO_BASE_URL", srv.URL)
		var out, diag bytes.Buffer
		code := runSkillSearch(t.Context(), []string{"--catalog", cat, "--json", "formatting"}, &out, &diag)
		srv.Close()
		if code != 0 || (reply == "[]" && (strings.TrimSpace(out.String()) != "[]" || diag.Len() != 0)) || (reply == "invalid" && (!strings.Contains(out.String(), "bm25") || !strings.Contains(diag.String(), "router JSON error"))) {
			t.Fatalf("reply=%s code=%d out=%s diag=%s", reply, code, &out, &diag)
		}
	}
}
