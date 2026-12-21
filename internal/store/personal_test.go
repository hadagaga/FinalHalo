package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPersonalKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "personal.db")
	t.Setenv("FINALHALO_DB_KEY", "")
	if _, err := OpenPersonal(path, "", true); err == nil {
		t.Fatal("accepted no key")
	}
	const pass = "test +&中文"
	db, err := OpenPersonal(path, pass, true)
	if err != nil {
		t.Fatal(err)
	}
	if err = db.InstallSettings(t.Context(), "private-value"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	raw, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(raw), "private-value") {
		t.Fatal("plaintext", err)
	}
	if s, e := OpenPersonal(path, "test++&中文", false); e == nil {
		s.Close()
		t.Fatal("wrong key accepted")
	}
	db, err = OpenPersonal(path, pass, false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if body, ok, e := db.Settings(t.Context()); !ok || e != nil || body != "private-value" {
		t.Fatal(e)
	}
}

func TestPersonalLegacy(t *testing.T) {
	for _, key := range []string{"", strings.Repeat("ab", 32)} {
		path := filepath.Join(t.TempDir(), "legacy.db")
		t.Setenv("FINALHALO_DB_KEY", key)
		s, e := Open(path)
		if e != nil {
			t.Fatal(e)
		}
		old, e := s.NewSession("existing")
		if e != nil {
			t.Fatal(e)
		}
		s.Close()
		t.Setenv("FINALHALO_DB_KEY", strings.Repeat("ab", 32))
		s, e = OpenPersonal(path, "", false)
		if key == "" {
			if e == nil {
				s.Close()
				t.Fatal("plaintext accepted")
			}
			continue
		}
		if e != nil {
			t.Fatal(e)
		}
		if _, ok, e := s.Settings(t.Context()); ok || e != nil {
			t.Fatal(e)
		}
		if e := s.InstallSettings(t.Context(), "personal"); e != nil {
			t.Fatal(e)
		}
		if ok, e := s.HasSession(old.ID); !ok || e != nil {
			t.Fatal(e)
		}
		s.Close()
	}
}
