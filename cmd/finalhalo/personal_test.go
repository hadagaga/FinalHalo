package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hadagaga/FinalHalo/internal/agent"
	"github.com/hadagaga/FinalHalo/internal/config"
	"github.com/hadagaga/FinalHalo/internal/store"
)

func TestPersonalInstall(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("FINALHALO_DB", "")
	t.Setenv("FINALHALO_DB_KEY", strings.Repeat("ab", 32))
	t.Setenv("FINALHALO_CONFIG", "do-not-read")
	t.Setenv("FINALHALO_API_KEY", "ephemeral")
	t.Setenv("FINALHALO_MODEL", "override")
	t.Setenv("FINALHALO_BASE_URL", "")
	t.Setenv("FINALHALO_LOG_FILE", "none")
	dbPath := filepath.Join(dir, ".finalhalo", "finalhalo.db")
	file := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(file, []byte(`[llm]
model="stored"
base_url="https://example.org/v1"
api_key="personal-secret"
[paths]
data_dir="work"
`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	ctx := t.Context()
	calls := 0
	check := func(_ *agent.Agent, s *store.Store) error {
		calls++
		body, ok, e := s.Settings(ctx)
		if e != nil || !ok || strings.Contains(body, "ephemeral") || strings.Contains(body, "override") || strings.Contains(body, dbPath) {
			t.Fatal("invalid persistent settings", e)
		}
		cfg, e := config.PersonalConfig(body, dbPath)
		if e != nil || cfg.LLM.Model != "override" || cfg.LLM.APIKey != "ephemeral" || cfg.Paths.DataDir != filepath.Join(dir, "work") {
			t.Fatal("runtime config", e)
		}
		if e = s.InstallSettings(ctx, "overwrite"); e == nil {
			t.Fatal("overwrite")
		}
		return nil
	}
	if err := withPersonal(ctx, "", "", func(*config.Config) error { return context.Canceled }, check); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := os.Stat(dbPath); !os.IsNotExist(err) {
		t.Fatal("created on cancel")
	}
	if err := withPersonal(ctx, file, "", nil, check); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if err := withPersonal(ctx, file, "", nil, check); err == nil || !strings.Contains(err.Error(), "已安装") {
		t.Fatal(err)
	}
	if err := withPersonal(ctx, "", "", nil, check); err != nil || calls != 2 {
		t.Fatal(calls, err)
	}
	dst := filepath.Join(dir, "snapshot")
	if err := store.Export(ctx, dbPath, dst); err == nil || !strings.Contains(err.Error(), "禁止") {
		t.Fatal(err)
	}
	if _, err := os.Stat(dst); !os.IsNotExist(err) {
		t.Fatal("plaintext created")
	}
	t.Setenv("FINALHALO_API_KEY", "")
	t.Setenv("FINALHALO_MODEL", "")
	if err := withPersonal(ctx, "", "", nil, func(_ *agent.Agent, s *store.Store) error {
		body, _, e := s.Settings(ctx)
		c, ce := config.PersonalConfig(body, dbPath)
		if e != nil || ce != nil || c.LLM.Model != "stored" || c.LLM.APIKey != "personal-secret" {
			t.Fatal("missing stored settings")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestPersonalInvalidFile(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "private.db")
	t.Setenv("FINALHALO_DB", db)
	t.Setenv("FINALHALO_DB_KEY", strings.Repeat("01", 32))
	file := filepath.Join(dir, "install.toml")
	for _, body := range []string{"", "api_key=secret-value", "[llm]\nmodel='m'", "[llm]\nmodel='m'\nbase_url='https://example.org'\n[paths]\ndb_file='other.db'"} {
		if body != "" {
			if err := os.WriteFile(file, []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
		}
		err := withPersonal(t.Context(), file, "", nil, func(*agent.Agent, *store.Store) error { t.Fatal("unexpected launch"); return nil })
		if err == nil || strings.Contains(err.Error(), "secret-value") {
			t.Fatal("invalid file accepted or secret disclosed")
		}
		if _, err := os.Stat(db); !os.IsNotExist(err) {
			t.Fatal("created database on invalid file")
		}
	}
}
