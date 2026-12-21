package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEncryptedExport(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "a #?.db"), filepath.Join(dir, "out.db")
	key := strings.Repeat("ab", 32)
	t.Setenv("FINALHALO_DB_KEY", key)
	s, e := Open(src)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	if _, e = s.NewSession("export-test"); e != nil {
		t.Fatal(e)
	}
	ctx := context.Background()
	if e = Export(ctx, src, dst); e != nil {
		t.Fatal(e)
	}
	if e = Export(ctx, src, dst); e == nil {
		t.Fatal("overwrote destination")
	}
	if files, err := filepath.Glob(filepath.Join(dir, ".finalhalo-export-*")); err != nil || len(files) != 0 {
		t.Fatal(files, err)
	}
	db, e := sql.Open("sqlite3", dst)
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	var title string
	if e = db.QueryRow("select title from sessions").Scan(&title); e != nil || title != "export-test" {
		t.Fatal(title, e)
	}
	if _, e = Open(dst); e == nil {
		t.Fatal("plaintext accepted with key")
	}
	if e = s.Close(); e != nil {
		t.Fatal(e)
	}
	for _, bad := range []string{"", "invalid", strings.Repeat("cd", 32)} {
		t.Setenv("FINALHALO_DB_KEY", bad)
		if _, e = Open(src); e == nil {
			t.Fatal("bad key accepted")
		}
		if e = Export(ctx, src, dst+".bad"); e == nil {
			t.Fatal("bad export")
		}
		if _, e = os.Stat(dst + ".bad"); !os.IsNotExist(e) {
			t.Fatal("partial export")
		}
	}
	t.Setenv("FINALHALO_DB_KEY", key)
	again, e := Open(src)
	if e != nil {
		t.Fatal(e)
	}
	again.Close()
}

func TestCleanupExport(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "child"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	original := errors.New("backup failed")
	for _, prior := range []error{nil, original} {
		err := cleanupExport(dir, prior)
		var pathErr *os.PathError
		if !errors.As(err, &pathErr) || pathErr.Path != dir || (prior != nil && !errors.Is(err, prior)) {
			t.Fatal(err)
		}
		if err := cleanupExport(filepath.Join(dir, "absent"), prior); err != prior {
			t.Fatal(err)
		}
	}
}
