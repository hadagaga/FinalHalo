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

func TestSkillSearchRouterReply(t *testing.T) {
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
		if reply == "[]" && (code != 0 || strings.TrimSpace(out.String()) != "[]" || diag.Len() != 0) {
			t.Fatalf("reply=%s code=%d out=%s diag=%s", reply, code, &out, &diag)
		}
		if reply == "invalid" && (code != 1 || out.Len() != 0 || !strings.Contains(diag.String(), "router JSON error")) {
			t.Fatalf("reply=%s code=%d out=%s diag=%s", reply, code, &out, &diag)
		}
	}
	for _, top := range []string{"0", "-1"} {
		var out, diag bytes.Buffer
		if code := runSkillSearch(t.Context(), []string{"--catalog", cat, "--top", top, "--json", "formatting"}, &out, &diag); code != 2 || out.Len() != 0 {
			t.Fatalf("top=%s code=%d out=%s diag=%s", top, code, &out, &diag)
		}
	}
	t.Setenv("FINALHALO_API_KEY", "")
	var out, diag bytes.Buffer
	if code := runSkillSearch(t.Context(), []string{"--catalog", cat, "--json", "formatting"}, &out, &diag); code != 1 || strings.Contains(diag.String(), "<nil>") {
		t.Fatalf("missing key code=%d out=%s diag=%s", code, &out, &diag)
	}
}
