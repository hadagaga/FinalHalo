package tools

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestTextContinuation(t *testing.T) {
	t.Setenv("FINALHALO_MAX_TOOL_OUTPUT", "30000")
	p := filepath.Join(t.TempDir(), "page")
	line := strings.Repeat("a中𐐀e\u0301", 16500)
	if err := os.WriteFile(p, []byte("前\n"+line+"\n后\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var got strings.Builder
	for pos := 1; ; {
		args := fmt.Sprintf(`{"path":%q,"offset":2,"limit":1,"char_offset":%d}`, p, pos)
		r := Execute(context.Background(), 0, ReadFile, args)
		if r.Error != "" || utf8.RuneCountInString(r.Output) > 30000 || capture(r.Output, 30000) != r.Output {
			t.Fatalf("page %d: %s", pos, r.Error)
		}
		body, ok := strings.CutPrefix(r.Output, "[共 3 行，显示 2-2 行]\n     2\t")
		if !ok {
			t.Fatal("missing header")
		}
		chunk, footer, more := strings.Cut(body, "\n")
		got.WriteString(chunk)
		if !more {
			break
		}
		n := utf8.RuneCountInString(chunk)
		pos += n
		if n == 0 || footer != fmt.Sprintf("[left %d characters, next char_offset=%d]", 82501-pos, pos) {
			t.Fatalf("bad footer %q", footer)
		}
	}
	if got.String() != line {
		t.Fatal("lost or duplicated characters")
	}
}

func TestTextBoundaries(t *testing.T) {
	for _, raw := range []string{"", "\n", "a\n\n", "a\r\nb", "𐐀\n中\n"} {
		r := readText(t.Context(), strings.NewReader(raw), 1, 1, 10, 100)
		want := "[共 0 行]"
		if raw != "" {
			lines := strings.Split(strings.TrimSuffix(raw, "\n"), "\n")
			want = readHeader(len(lines), 1, len(lines))
			for i, v := range lines {
				want += fmt.Sprintf("\n%6d\t%s", i+1, v)
			}
		}
		if r.Output != want {
			t.Errorf("%q: %q", raw, r.Output)
		}
	}
	r := readText(t.Context(), strings.NewReader("1\n中b\nc\nd"), 2, 2, 2, 100)
	if r.Output != "[共 4 行，显示 2-3 行]\n     2\tb\n     3\tc" {
		t.Fatal(r)
	}
	r = readText(t.Context(), strings.NewReader("a\n"+strings.Repeat("b", 100)), 1, 1, 2, 90)
	if r.Output != "[共 2 行，显示 1-1 行]\n     1\ta" {
		t.Fatal(r)
	}
	for _, pos := range []int{-1, 0, 1, 101} {
		r = readText(t.Context(), strings.NewReader(strings.Repeat("x", 100)), 1, pos, 1, 40)
		if r.Error == "" {
			t.Fatal(pos, r)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if r := readText(ctx, strings.NewReader("a"), 1, 1, 1, 100); r.Error == "" {
		t.Fatal("cancel ignored")
	}
}

func TestImagePreflight(t *testing.T) {
	webp, err := base64.StdEncoding.DecodeString("UklGRiIAAABXRUJQVlA4IBYAAAAwAQCdASoBAAEADsD+JaQAA3AAAAAA")
	if err != nil {
		t.Fatal(err)
	}
	if r := readImageFile("a.webp", webp); len(r.Images) != 1 || !strings.Contains(r.Output, "尺寸=1x1") {
		t.Fatal(r)
	}
	if r := readImageFile("a.webp", webp[:16]); r.Error == "" || len(r.Images) != 0 {
		t.Fatal(r)
	}
	for _, rect := range []image.Rectangle{image.Rect(0, 0, 4096, 1), image.Rect(0, 0, 4097, 1), image.Rect(0, 0, 1, 4097)} {
		var buf bytes.Buffer
		if err := png.Encode(&buf, image.NewGray(rect)); err != nil {
			t.Fatal(err)
		}
		r := readImageFile("a.png", buf.Bytes())
		if (len(r.Images) == 1) != (rect.Dx() <= 4096 && rect.Dy() <= 4096) {
			t.Fatal(rect, r.Error)
		}
	}
}

func TestProcessArchive(t *testing.T) {
	t.Setenv("FINALHALO_DATA_DIR", t.TempDir())
	for _, size := range []int{64, 140, 1000} {
		raw := strings.Repeat("中a𐐀", size)
		for _, capBytes := range []int{len(raw), len(raw) - 1, 137} {
			o := processOutput{sessionID: 3, limit: 201, diskLeft: capBytes}
			for i := 0; i < len(raw); i += 7 {
				part := raw[i:min(i+7, len(raw))]
				if n, err := o.Write([]byte(part)); n != len(part) || err != nil {
					t.Fatal(n, err)
				}
			}
			r := o.finish()
			if size == 64 {
				if r.Output != raw || o.ref != "" {
					t.Fatal(r)
				}
				continue
			}
			if utf8.RuneCountInString(r.Output) != 201 || strings.Contains(r.Output, "�") || !strings.Contains(r.Output, o.ref) || strings.Contains(r.Output, "不完整") != (capBytes < len(raw)) {
				t.Fatal(r)
			}
			path := resolvePath(o.ref, 3)
			b, err := os.ReadFile(path)
			if err != nil || string(b) != raw[:capBytes] {
				t.Fatal(err, len(b))
			}
			if !isCrossSessionHistoryPath(path, 4) || !isProtectedHistoryPath(path, 3) {
				t.Fatal(path)
			}
		}
	}
}

func TestArchiveWriteFailure(t *testing.T) {
	t.Setenv("FINALHALO_DATA_DIR", t.TempDir())
	o := processOutput{sessionID: 2, limit: 150, diskLeft: maxArchiveBytes}
	first := bytes.Repeat([]byte("a"), 700)
	o.Write(first)
	if o.file == nil {
		t.Fatal("archive not created")
	}
	o.file.Close()
	if n, err := o.Write([]byte("end")); n != 3 || err != nil {
		t.Fatal(n, err)
	}
	r := o.finish()
	b, err := os.ReadFile(resolvePath(o.ref, 2))
	if err != nil || !bytes.Equal(first, b) || !strings.Contains(r.Output, "不完整") || !strings.HasSuffix(r.Output, "end") {
		t.Fatal(r, err)
	}
}

func BenchmarkReadLongLine(b *testing.B) {
	for _, n := range []int{1 << 20, 16 << 20} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			src := strings.Repeat("a", n)
			b.ReportAllocs()
			for b.Loop() {
				readText(b.Context(), strings.NewReader(src), 1, 1, 1, 30000)
			}
		})
	}
}

func TestArchiveCreationFailureDoesNotStopProcess(t *testing.T) {
	t.Setenv("FINALHALO_DATA_DIR", t.TempDir())
	t.Setenv("FINALHALO_MAX_TOOL_OUTPUT", "150")
	root := ResolvePaths(2).Session
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "history"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	r := Execute(t.Context(), 2, Bash, `{"command":"seq 1 50000; printf finished"}`)
	if r.Error != "" || !strings.Contains(r.Output, "归档不完整") || !strings.HasSuffix(r.Output, "finished") {
		t.Fatal(r)
	}
}

func TestCaptureIncludesMarkerInBudget(t *testing.T) {
	if got := capture(strings.Repeat("a中", 24), 20); !strings.Contains(got, "\n[字符已截断]\n") || utf8.RuneCountInString(got) != 20 {
		t.Fatal(got)
	}
	for _, limit := range []int{1, 7, 100, 101} {
		got := capture(strings.Repeat("中", limit+1), limit)
		if utf8.RuneCountInString(got) != limit || capture(got, limit) != got {
			t.Fatal(limit, got)
		}
	}
}

func TestStreamStatus(t *testing.T) {
	for _, tc := range []struct {
		command, want string
		failed        bool
	}{
		{"true", "[exit_code=0]", false},
		{"printf warning >&2", "[exit_code=0]\n[stderr]\nwarning", false},
		{"printf ok; printf warning >&2", "[exit_code=0]\n[stdout]\nok\n[stderr]\nwarning", false},
		{"printf bad >&2; exit 9", "ERROR: [exit_code=9] exit status 9\n[stderr]\nbad", true},
	} {
		r := Execute(t.Context(), 0, Bash, fmt.Sprintf(`{"command":%q}`, tc.command))
		if r.Output != tc.want || (r.Error != "") != tc.failed || r.Truncated {
			t.Fatalf("%s: %+v", tc.command, r)
		}
	}
	r := Execute(t.Context(), 0, Python, `{"code":"import sys; print('notice', file=sys.stderr)"}`)
	if r.Error != "" || r.Output != "[exit_code=0]\n[stderr]\nnotice\n" {
		t.Fatal(r)
	}
	r = Execute(t.Context(), 0, Bash, `{"command":"kill -TERM $$"}`)
	if r.Error == "" || !strings.Contains(r.Output, "exit_code=-1") || !strings.Contains(r.Output, "signal:") {
		t.Fatal(r)
	}
	t.Setenv("PATH", t.TempDir())
	r = Execute(t.Context(), 0, Bash, `{"command":"true"}`)
	if r.Error == "" || !strings.Contains(r.Output, "exit_code=unavailable") {
		t.Fatal(r)
	}
}

func TestIndependentArchives(t *testing.T) {
	t.Setenv("FINALHALO_DATA_DIR", t.TempDir())
	t.Setenv("FINALHALO_MAX_TOOL_OUTPUT", "150")
	r := Execute(t.Context(), 7, Python, `{"code":"import sys; print('中'*20000); print('err'*10000,file=sys.stderr); sys.exit(7)"}`)
	out, errOut, ok := strings.Cut(r.Output, "\n[stderr]\n")
	out, header := strings.CutPrefix(out, "ERROR: [exit_code=7] exit status 7\n[stdout]\n")
	if !ok || !header || !r.Truncated || r.Error == "" {
		t.Fatal(r)
	}
	for _, tc := range []struct{ part, want string }{{out, strings.Repeat("中", 20000) + "\n"}, {errOut, strings.Repeat("err", 10000) + "\n"}} {
		_, s, found := strings.Cut(tc.part, "[字符已截断，归档完整 ")
		ref, _, _ := strings.Cut(s, "]")
		raw, err := os.ReadFile(resolvePath(ref, 7))
		if !found || utf8.RuneCountInString(tc.part) != 150 || strings.ContainsRune(tc.part, utf8.RuneError) || err != nil || string(raw) != tc.want {
			t.Fatal(tc.part, err)
		}
	}
}

func TestLargeSkippedLines(t *testing.T) {
	long := strings.Repeat("中", 100000)
	r := readText(t.Context(), strings.NewReader(long+"\n正文\n"+long+"\n"+long), 2, 1, 1, 100)
	if r.Output != "[共 4 行，显示 2-2 行]\n     2\t正文" {
		t.Fatal(r)
	}
}

func BenchmarkReadFirstPage(b *testing.B) {
	src := strings.Repeat("123456789abcdef\n", 1<<20)
	b.SetBytes(int64(len(src)))
	b.ReportAllocs()
	for b.Loop() {
		readText(b.Context(), strings.NewReader(src), 1, 1, 50, 30000)
	}
}

func TestPageTailCount(t *testing.T) {
	for _, tail := range []string{"", "\n", "x", "x\n", "x\n\n"} {
		raw := "first\n" + strings.Repeat("a\n", 8192) + tail
		r := readText(t.Context(), strings.NewReader(raw), 1, 1, 1, 100)
		want := strings.Count(strings.TrimSuffix(raw, "\n"), "\n") + 1
		if r.Output != readHeader(want, 1, 1)+"\n     1\tfirst" {
			t.Fatalf("%q: %+v", tail, r)
		}
	}
}
