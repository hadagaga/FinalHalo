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
	if err := openTestPersonal(ctx, "", "", func(*config.Config) error { return context.Canceled }, check); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := os.Stat(dbPath); !os.IsNotExist(err) {
		t.Fatal("created on cancel")
	}
	if err := openTestPersonal(ctx, file, "", nil, check); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if err := openTestPersonal(ctx, file, "", nil, check); err == nil || !strings.Contains(err.Error(), "已安装") {
		t.Fatal(err)
	}
	if err := openTestPersonal(ctx, "", "", nil, check); err != nil || calls != 2 {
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
	if err := openTestPersonal(ctx, "", "", nil, func(_ *agent.Agent, s *store.Store) error {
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
		err := openTestPersonal(t.Context(), file, "", nil, func(*agent.Agent, *store.Store) error { t.Fatal("unexpected launch"); return nil })
		if err == nil || strings.Contains(err.Error(), "secret-value") {
			t.Fatal("invalid file accepted or secret disclosed")
		}
		if _, err := os.Stat(db); !os.IsNotExist(err) {
			t.Fatal("created database on invalid file")
		}
	}
}

func openTestPersonal(ctx context.Context, file, pass string, fill func(*config.Config) error, execute func(*agent.Agent, *store.Store) error) error {
	path, fresh, err := config.PersonalPath()
	if err != nil {
		return err
	}
	return withPersonal(ctx, path, fresh, file, pass, fill, execute)
}

func TestPersonalLegacyPlaintext(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("FINALHALO_DB", "")
	t.Setenv("FINALHALO_DB_KEY", "")
	t.Setenv("FINALHALO_LOG_FILE", "none")
	dir := filepath.Join(home, ".finalhalo")
	old := filepath.Join(dir, "finalhalo.db")
	alt := filepath.Join(dir, "personal.db")
	db, err := store.Open(old)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	before, err := os.ReadFile(old)
	if err != nil {
		t.Fatal(err)
	}
	check := func(fresh bool) {
		p, f, e := config.PersonalPath()
		if e != nil || p != alt || f != fresh {
			t.Fatal(p, f, e)
		}
	}
	check(true)
	fill := func(c *config.Config) error { c.LLM.Model = "test"; c.LLM.BaseURL = "https://example.org"; return nil }
	calls := 0
	run := func(*agent.Agent, *store.Store) error { calls++; return nil }
	if e := openTestPersonal(t.Context(), "", "test", fill, run); e != nil {
		t.Fatal(e)
	}
	check(false)
	var unlock *unlockError
	if e := openTestPersonal(t.Context(), "", "wrong", nil, run); !errors.As(e, &unlock) {
		t.Fatalf("unexpected error %v", e)
	}
	if e := openTestPersonal(t.Context(), "", "test", nil, run); e != nil || calls != 2 {
		t.Fatal(e, calls)
	}
	t.Setenv("FINALHALO_DB", old)
	if _, _, e := config.PersonalPath(); e == nil || !strings.Contains(e.Error(), "明文") {
		t.Fatal(e)
	}
	after, e := os.ReadFile(old)
	if e != nil || string(before) != string(after) {
		t.Fatal("legacy database changed", e)
	}
	t.Setenv("FINALHALO_DB", "")
	if e := os.Rename(old, old+".bak"); e != nil {
		t.Fatal(e)
	}
	check(false)
	t.Setenv("FINALHALO_DB", dir)
	if _, _, e := config.PersonalPath(); e == nil {
		t.Fatal("accepted directory")
	}
}
