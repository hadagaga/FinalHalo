// 中间件测试：直接驱动内置工具。
package tools

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/hadagaga/FinalHalo/internal/config"
)

func TestMain(m *testing.M) {
	// 普通相对路径的测试以项目根为工作目录。
	if err := os.Chdir(filepath.Join("..", "..")); err != nil {
		panic(err)
	}
	os.Exit(m.Run())
}

func TestBashScript(t *testing.T) {
	r := Execute(context.Background(), 0, Bash, `{"command":"echo hello; echo world"}`)
	if r.Error != "" {
		t.Fatalf("bash 异常: %s (%s)", r.Error, r.Output)
	}
	if !strings.Contains(r.Output, "hello") || !strings.Contains(r.Output, "world") {
		t.Fatalf("输出应直接进入上下文: %q", r.Output)
	}
	if strings.Contains(r.Output, "已写入") || !strings.HasPrefix(r.Output, "[exit_code=0]") {
		t.Fatalf("不应再有落盘痕迹: %q", r.Output)
	}
}

func TestPythonScript(t *testing.T) {
	r := Execute(context.Background(), 0, Python, `{"code":"print(21*2)\nprint('py-ok')"}`)
	if r.Error != "" {
		t.Fatalf("python3 异常: %s (%s)", r.Error, r.Output)
	}
	if !strings.Contains(r.Output, "42") || !strings.Contains(r.Output, "py-ok") {
		t.Fatalf("代码执行输出异常: %q", r.Output)
	}

	// 代码错误：非零退出码进 error，traceback 可见
	r = Execute(context.Background(), 0, Python, `{"code":"1/0"}`)
	if r.Error == "" || !strings.Contains(r.Error, "exit status 1") {
		t.Fatalf("代码异常应报告退出码: %+v", r)
	}
	if !strings.Contains(r.Output, "ZeroDivisionError") {
		t.Fatalf("traceback 应保留: %q", r.Output)
	}

	// 空代码报错
	if r := Execute(context.Background(), 0, Python, `{"code":"  "}`); r.Error == "" {
		t.Fatal("空代码应报错")
	}
}

func TestBashExitCode(t *testing.T) {
	r := Execute(context.Background(), 0, Bash, `{"command":"exit 3"}`)
	if r.Error == "" || !strings.Contains(r.Error, "exit status 3") {
		t.Fatalf("应报告退出码: %+v", r)
	}
}

func TestWriteRequiresContent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "original")
	if err := os.WriteFile(path, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	write := func(p, extra string) Result {
		return Execute(t.Context(), 0, WriteFile, `{"path":`+strconv.Quote(p)+extra+`}`)
	}
	for _, extra := range []string{"", `,"content":null`, `,"content":42`, `,"contents":"oops"`} {
		if r := write(path, extra); r.Error == "" {
			t.Fatal(extra, r)
		}
		if b, err := os.ReadFile(path); err != nil || string(b) != "original" {
			t.Fatal(extra, string(b), err)
		}
	}
	if r := write(filepath.Join(dir, "missing", "file"), ""); r.Error == "" {
		t.Fatal(r)
	}
	if _, err := os.Stat(filepath.Join(dir, "missing")); !os.IsNotExist(err) {
		t.Fatal("unexpected directory", err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if r := write(link, `,"content":""`); r.Error != "" {
		t.Fatal(r)
	}
	if b, err := os.ReadFile(path); err != nil || len(b) != 0 {
		t.Fatal(string(b), err)
	}
}

func TestFileToolsRejectFIFO(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "pipe")
	if err := syscall.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.png")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{path, link} {
		for _, name := range []string{ReadFile, WriteFile} {
			done := make(chan Result, 1)
			go func() { done <- Execute(t.Context(), 0, name, `{"path":`+strconv.Quote(p)+`,"content":"x"}`) }()
			select {
			case r := <-done:
				if r.Error == "" {
					t.Fatal(name, r)
				}
			case <-time.After(2 * time.Second):
				if peer, err := os.OpenFile(path, os.O_RDWR|syscall.O_NONBLOCK, 0); err == nil {
					peer.Close()
				}
				t.Fatal(name, "blocked on FIFO")
			}
		}
	}
}

func TestReadAndWriteScripts(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "sub", "x.txt")

	r := Execute(context.Background(), 0, WriteFile,
		`{"path":"`+p+`","content":"line1\nline2\n"}`)
	if r.Error != "" {
		t.Fatalf("write_file 异常: %s", r.Error)
	}
	if !strings.Contains(r.Output, "已写入") {
		t.Fatalf("write_file 返回异常: %q", r.Output)
	}

	r = Execute(context.Background(), 0, ReadFile, `{"path":"`+p+`","offset":2}`)
	if r.Error != "" || !strings.Contains(r.Output, "line2") || !strings.Contains(r.Output, "[共 2 行") {
		t.Fatalf("read_file 异常: %+v", r)
	}

	r = Execute(context.Background(), 0, ReadFile, `{"path":"`+p+`","offset":9}`)
	if r.Error == "" || !strings.Contains(r.Error, "越界") {
		t.Fatalf("offset 越界应报错: %+v", r)
	}
}

func TestCaptureTruncates(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("FINALHALO_MAX_TOOL_OUTPUT", "1000")
	r := Execute(context.Background(), 0, Bash, `{"command":"seq 1 5000"}`)
	if r.Error != "" {
		t.Fatal(r.Error)
	}
	if !strings.Contains(r.Output, "字符已截断") {
		t.Fatalf("超限应带截断标记: %q", r.Output[:200])
	}
	if got := len([]rune(strings.TrimPrefix(r.Output, "[exit_code=0]\n[stdout]\n"))); got > 1000 {
		t.Fatalf("截断后仍超限: %d 字符", got)
	}
	if !strings.HasPrefix(r.Output, "[exit_code=0]\n[stdout]\n1\n") || !strings.Contains(r.Output, "5000") {
		t.Fatalf("截断应保留头尾: %q", r.Output[:100])
	}
}

func TestCaptureRuneSafe(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("FINALHALO_MAX_TOOL_OUTPUT", "50")
	r := Execute(context.Background(), 0, Bash, `{"command":"python3 -c \"print('中'*100)\""}`)
	if r.Error != "" {
		t.Fatal(r.Error)
	}
	r.Output = strings.TrimPrefix(r.Output, "[exit_code=0]\n[stdout]\n")
	if strings.Contains(r.Output, "\ufffd") || !strings.HasPrefix(r.Output, "中") || len([]rune(r.Output)) > 50 {
		t.Fatalf("rune 切割不应产生乱码: %q", r.Output)
	}
}

func TestGlobalPathResolution(t *testing.T) {
	memory := t.TempDir()
	if err := os.WriteFile(filepath.Join(memory, "tool-development.md"), []byte("# 工具\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FINALHALO_MEMORY_DIR", memory)
	tool := t.TempDir()
	if err := os.WriteFile(filepath.Join(tool, "mcp.py"), []byte("# mcp fixture\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FINALHALO_TOOL_DIR", tool)

	r := Execute(context.Background(), 0, ReadFile, `{"path":"doc/tool-development.md","limit":2}`)
	if r.Error != "" {
		t.Fatalf("doc/ 前缀应解析到全局目录: %s", r.Error)
	}
	if !strings.Contains(r.Output, "工具") {
		t.Fatalf("应读到用法文档: %q", r.Output)
	}
	r = Execute(context.Background(), 0, ReadFile, `{"path":"src/mcp.py","limit":5}`)
	if r.Error != "" || !strings.Contains(r.Output, "mcp") {
		t.Fatalf("src/ 前缀应读到工具源码: %+v", r)
	}

	skills := t.TempDir()
	os.WriteFile(filepath.Join(skills, "INDEX.md"), []byte("# 技能索引\n"), 0o644)
	t.Setenv("FINALHALO_SKILLS_DIR", skills)
	r = Execute(context.Background(), 0, ReadFile, `{"path":"skill/INDEX.md","limit":2}`)
	if r.Error != "" || !strings.Contains(r.Output, "技能索引") {
		t.Fatalf("skill/ 前缀应解析到技能库: %+v", r)
	}

	absIdx := filepath.Join(skills, "INDEX.md")
	r = Execute(context.Background(), 0, ReadFile, `{"path":"`+absIdx+`","limit":2}`)
	if r.Error != "" || !strings.Contains(r.Output, "技能索引") {
		t.Fatalf("真实绝对路径应可直接读到技能索引: %+v", r)
	}

	dataDir := t.TempDir()
	t.Setenv("FINALHALO_DATA_DIR", dataDir)
	r = Execute(context.Background(), 7, WriteFile, `{"path":"out.txt","content":"sess7-ok\n"}`)
	if r.Error != "" {
		t.Fatalf("会话内 write_file 异常: %+v", r)
	}
	r = Execute(context.Background(), 7, ReadFile, `{"path":"out.txt"}`)
	if r.Error != "" || !strings.Contains(r.Output, "sess7-ok") {
		t.Fatalf("会话内相对路径 read_file 异常: %+v", r)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "session-7", "out.txt")); err != nil {
		t.Fatalf("相对路径产物应落在 session-7 目录: %v", err)
	}

	r = Execute(context.Background(), 0, ReadFile, `{"path":"go.mod","limit":1}`)
	if r.Error != "" || !strings.Contains(r.Output, "module github.com/hadagaga/FinalHalo") {
		t.Fatalf("非前缀路径应按 cwd 解析: %+v", r)
	}
}

func TestBashCancelKillsGrandchild(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan Result, 1)
	go func() {
		cmd := `python3 -c "import os, time; open('` + pidFile + `', 'w').write(str(os.getpid())); time.sleep(30)"`
		done <- Execute(ctx, 0, Bash, `{"command":`+strconv.Quote(cmd)+`}`)
	}()

	var pid int
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if raw, err := os.ReadFile(pidFile); err == nil && len(raw) > 0 {
			if n, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && n > 0 {
				pid = n
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if pid == 0 {
		t.Fatal("等待孙进程写入 PID 超时")
	}

	start := time.Now()
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		_ = syscall.Kill(pid, syscall.SIGKILL)
		t.Fatal("取消 bash 后未及时返回（孙进程可能持有管道未死）")
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("返回耗时过长: %v", time.Since(start))
	}

	time.Sleep(50 * time.Millisecond)
	if err := syscall.Kill(pid, 0); err == nil {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		t.Fatalf("孙进程 pid=%d 在取消后仍存活", pid)
	}
}

func TestExecTimeoutPreservesPartialOutputAndKillsGrandchild(t *testing.T) {
	t.Setenv("FINALHALO_EXEC_TIMEOUT", "1")
	pidFile := filepath.Join(t.TempDir(), "timeout-child.pid")
	cmd := `python3 -c "import os, time; open('` + pidFile + `', 'w').write(str(os.getpid())); print('partial-stdout-ok'); time.sleep(10)"`
	r := Execute(context.Background(), 0, Bash, `{"command":`+strconv.Quote(cmd)+`}`)
	if r.Error == "" || !strings.Contains(r.Error, "超时") {
		t.Fatalf("期望超时错误, got %+v", r)
	}
	if !strings.Contains(r.Output, "partial-stdout-ok") {
		t.Fatalf("超时应保留已打印的部分输出（PYTHONUNBUFFERED=1）, got %q", r.Output)
	}
	if raw, err := os.ReadFile(pidFile); err == nil {
		if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && pid > 0 {
			time.Sleep(50 * time.Millisecond)
			if err := syscall.Kill(pid, 0); err == nil {
				_ = syscall.Kill(pid, syscall.SIGKILL)
				t.Fatalf("超时后孙进程 pid=%d 仍存活", pid)
			}
		}
	}
}

func TestDefaultExecEnvVars(t *testing.T) {
	r := Execute(context.Background(), 0, Bash, `{"command":"echo py=$PYTHONUNBUFFERED omp=$OMP_THREAD_LIMIT"}`)
	if r.Error != "" {
		t.Fatalf("bash 失败: %s", r.Error)
	}
	if !strings.Contains(r.Output, "py=1") || !strings.Contains(r.Output, "omp=1") {
		t.Fatalf("默认环境变量未注入: %q", r.Output)
	}

	t.Setenv("OMP_THREAD_LIMIT", "4")
	r2 := Execute(context.Background(), 0, Bash, `{"command":"echo omp=$OMP_THREAD_LIMIT"}`)
	if r2.Error != "" || !strings.Contains(r2.Output, "omp=4") {
		t.Fatalf("显式环境变量应覆盖默认值: %+v", r2)
	}
}

func TestConcurrentExecCommandNoRace(t *testing.T) {
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			r := Execute(context.Background(), 0, Bash, `{"command":"echo concurrent-`+strconv.Itoa(idx)+`"}`)
			if r.Error != "" || !strings.Contains(r.Output, "concurrent-"+strconv.Itoa(idx)) {
				t.Errorf("并发执行异常 idx=%d: %+v", idx, r)
			}
		}(i)
	}
	wg.Wait()
}

func TestImageDecodeAfterPreflight(t *testing.T) {
	img := image.NewGray(image.Rect(0, 0, 16, 16))
	var p, j, g bytes.Buffer
	if err := png.Encode(&p, img); err != nil {
		t.Fatal(err)
	}
	if err := jpeg.Encode(&j, img, nil); err != nil {
		t.Fatal(err)
	}
	if err := gif.Encode(&g, img, nil); err != nil {
		t.Fatal(err)
	}
	for name, raw := range map[string][]byte{"ok.jpg": j.Bytes(), "ok.gif": g.Bytes()} {
		if r := readImageFile(name, raw); len(r.Images) != 1 || r.Error != "" {
			t.Fatal(name, r.Error)
		}
	}
	bad := bytes.Clone(p.Bytes())
	bad[bytes.Index(bad, []byte("IDAT"))+4] ^= 255
	for name, raw := range map[string][]byte{"idat.png": bad, "iend.png": p.Bytes()[:p.Len()-12], "cut.jpg": j.Bytes()[:j.Len()-2]} {
		if _, _, err := image.DecodeConfig(bytes.NewReader(raw)); err != nil {
			t.Fatal(name, err)
		}
		path := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(path, raw, 0600); err != nil {
			t.Fatal(err)
		}
		r := Execute(context.Background(), 0, ReadFile, `{"path":`+strconv.Quote(path)+`}`)
		if r.Error == "" || !strings.Contains(r.Output, "图片数据损坏") || len(r.Images) != 0 {
			t.Fatal(name, r.Output)
		}
	}
}

func TestReadFileImage(t *testing.T) {
	dir := t.TempDir()

	// 1. 合法 PNG
	imgPath := filepath.Join(dir, "sample.png")
	img := image.NewRGBA(image.Rect(0, 0, 4, 3))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(imgPath, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	r := Execute(context.Background(), 0, ReadFile, `{"path":`+strconv.Quote(imgPath)+`}`)
	if r.Error != "" {
		t.Fatalf("读取合法 PNG 失败: %+v", r)
	}
	if len(r.Images) != 1 || r.Images[0].MIMEType != "image/png" || !strings.HasPrefix(r.Images[0].DataURL, "data:image/png;base64,") {
		t.Fatalf("图片返回字段异常: %+v", r.Images)
	}
	if !strings.Contains(r.Output, "尺寸=4x3") || !strings.Contains(r.Output, "image/png") {
		t.Fatalf("图片元信息输出异常: %q", r.Output)
	}

	// 2. 伪装或损坏的 PNG
	badPath := filepath.Join(dir, "bad.png")
	if err := os.WriteFile(badPath, []byte("not really a png"), 0o644); err != nil {
		t.Fatal(err)
	}
	rBad := Execute(context.Background(), 0, ReadFile, `{"path":`+strconv.Quote(badPath)+`}`)
	if rBad.Error == "" || !strings.Contains(rBad.Error, "有效图片") || len(rBad.Images) != 0 {
		t.Fatalf("损坏图片应报错且不附带图像: %+v", rBad)
	}

	// 3. 空图片文件
	emptyPath := filepath.Join(dir, "empty.png")
	if err := os.WriteFile(emptyPath, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	rEmpty := Execute(context.Background(), 0, ReadFile, `{"path":`+strconv.Quote(emptyPath)+`}`)
	if rEmpty.Error == "" || !strings.Contains(rEmpty.Error, "为空") {
		t.Fatalf("空图片应报错: %+v", rEmpty)
	}

	// 4. 超大图片文件（>5 MiB）
	bigPath := filepath.Join(dir, "huge.png")
	bigData := make([]byte, defaultMaxImageBytes+1)
	copy(bigData, buf.Bytes())
	if err := os.WriteFile(bigPath, bigData, 0o644); err != nil {
		t.Fatal(err)
	}
	rBig := Execute(context.Background(), 0, ReadFile, `{"path":`+strconv.Quote(bigPath)+`}`)
	if rBig.Error == "" || !strings.Contains(rBig.Error, "过大") || len(rBig.Images) != 0 {
		t.Fatalf("超限图片应报错: %+v", rBig)
	}
}

func TestWriteFileBlocksProtectedHistoryDir(t *testing.T) {
	dataDir := t.TempDir()
	t.Setenv("FINALHALO_DATA_DIR", dataDir)

	sess1Dir := filepath.Join(dataDir, "session-1")
	hist1Dir := filepath.Join(sess1Dir, "history", "messages")
	hist2Dir := filepath.Join(dataDir, "session-2", "history")
	if err := os.MkdirAll(hist1Dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(hist2Dir, 0o755); err != nil {
		t.Fatal(err)
	}

	// 正常会话工作文件允许写入
	okRes := Execute(context.Background(), 1, WriteFile, `{"path":"work.txt","content":"ok"}`)
	if okRes.Error != "" {
		t.Fatalf("普通会话文件应允许写入: %+v", okRes)
	}

	// 相对路径、绝对路径、跨会话 history 路径、符号链接绕过均必须被拒绝
	linkPath := filepath.Join(sess1Dir, "escape-link")
	if err := os.Symlink(filepath.Join(sess1Dir, "history"), linkPath); err != nil {
		t.Fatal(err)
	}
	blockedTargets := []string{
		"history/index.jsonl",
		"history/messages/000001.txt",
		filepath.Join(sess1Dir, "history", "messages", "000002.txt"),
		"../session-2/history/index.jsonl",
		filepath.Join(linkPath, "tamper.txt"),
	}
	for _, target := range blockedTargets {
		res := Execute(context.Background(), 1, WriteFile, `{"path":`+strconv.Quote(target)+`,"content":"tamper"}`)
		if res.Error == "" || !strings.Contains(res.Error, "禁止写入") {
			t.Errorf("预期拒绝写入受保护历史路径 %q，实际: %+v", target, res)
		}
	}

	// read_file 允许读取本会话 history，禁止跨会话读取其他会话 history
	_ = os.WriteFile(filepath.Join(hist1Dir, "000001.txt"), []byte("own"), 0o444)
	_ = os.WriteFile(filepath.Join(hist2Dir, "secret.txt"), []byte("other-session"), 0o444)
	if r := Execute(context.Background(), 1, ReadFile, `{"path":"history/messages/000001.txt"}`); r.Error != "" || !strings.Contains(r.Output, "own") {
		t.Errorf("本会话 history 应允许 read_file 读取: %+v", r)
	}
	if r := Execute(context.Background(), 1, ReadFile, `{"path":"../session-2/history/secret.txt"}`); r.Error == "" || !strings.Contains(r.Error, "禁止跨会话") {
		t.Errorf("跨会话 history read_file 应被拒绝: %+v", r)
	}
}

func TestReplaceTextPreservesTarget(t *testing.T) {
	path := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(path, []byte("before"), 0700); err != nil {
		t.Fatal(err)
	}
	old, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	if err := replaceText(path, "after"); err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 6)
	if _, err = old.Read(b); err != nil || string(b) != "before" {
		t.Fatal(err, string(b))
	}
	if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0700 {
		t.Fatal(st, err)
	}
	if err = os.Link(path, path+".link"); err != nil {
		t.Fatal(err)
	}
	if err = replaceText(path, "bad"); err == nil {
		t.Fatal("hard link split")
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "after" {
		t.Fatal(err, string(b))
	}
}

func TestExecPrivateEnv(t *testing.T) {
	for _, k := range []string{"FINALHALO_DB", "FINALHALO_LOG_FILE", "FINALHALO_DB_KEY", "FINALHALO_API_KEY", "OPENAI_API_KEY"} {
		t.Setenv(k, "private-value")
	}
	r := Execute(context.Background(), 0, Bash, `{"command":"echo x$FINALHALO_DB$FINALHALO_LOG_FILE$FINALHALO_DB_KEY$FINALHALO_API_KEY$OPENAI_API_KEY!"}`)
	if r.Error != "" || !strings.Contains(r.Output, "x!") {
		t.Fatalf("%+v", r)
	}
}

func TestConfiguredToolsFreezeEnvironment(t *testing.T) {
	old := runtimeCfg.Load()
	t.Cleanup(func() { runtimeCfg.Store(old) })
	t.Chdir(t.TempDir())
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	keys := []string{"DATA_DIR", "MEMORY_DIR", "TOOL_DIR", "SKILLS_DIR", "MAX_TOOL_OUTPUT", "EXEC_TIMEOUT", "MAX_READ_LINES", "MAX_SUBAGENTS"}
	for _, key := range keys {
		t.Setenv("FINALHALO_"+key, "")
	}
	if err := os.WriteFile("test.toml", []byte(`[paths]
data_dir="data-file"
memory_dir="notes"
tool_dir="scripts"
skills_dir="lib"
[tools]
max_tool_output=450
exec_timeout=8
max_read_lines=36
[subagent]
max_concurrent=5`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FINALHALO_DATA_DIR", "env")
	t.Setenv("FINALHALO_MAX_TOOL_OUTPUT", "600")
	t.Setenv("FINALHALO_EXEC_TIMEOUT", "bad")
	t.Setenv("FINALHALO_MAX_READ_LINES", "-1")
	cfg, err := config.Load("test.toml")
	if err != nil {
		t.Fatal(err)
	}
	SetConfig(cfg)
	for _, key := range keys {
		t.Setenv("FINALHALO_"+key, "77")
	}
	t.Chdir(t.TempDir())
	want := Paths{Data: filepath.Join(dir, "env"), Memory: filepath.Join(dir, "notes"), Tool: filepath.Join(dir, "scripts"), Skills: filepath.Join(dir, "lib")}
	if got := ResolvePaths(0); got != want || maxOutputChars() != 600 || execTimeout() != 8*time.Second || maxReadLines() != 2000 || maxSubagentSlots() != 5 {
		t.Fatalf("paths=%+v config=%+v", got, getConfig())
	}
	var wg sync.WaitGroup
	for id := int64(101); id <= 108; id++ {
		wg.Go(func() {
			wd := filepath.Join(dir, strconv.FormatInt(id, 10))
			SetSessionWorkdir(id, wd)
			defer ClearSessionWorkdir(id)
			if p := ResolvePaths(id); p.Session != wd || p.Data != want.Data {
				t.Errorf("session %d: %+v", id, p)
			}
		})
	}
	wg.Wait()

	// Context-scoped workdir must isolate same/different sessions without mutating the
	// global compatibility map.
	ctxA := WithSessionWorkdir(context.Background(), 101, filepath.Join(dir, "ctx-a"))
	ctxB := WithSessionWorkdir(context.Background(), 102, filepath.Join(dir, "ctx-b"))
	if got := ResolvePathsCtx(ctxA, 101).Session; got != filepath.Join(dir, "ctx-a") {
		t.Fatalf("ctxA session=%q", got)
	}
	if got := ResolvePathsCtx(ctxB, 102).Session; got != filepath.Join(dir, "ctx-b") {
		t.Fatalf("ctxB session=%q", got)
	}
	if got := ResolvePathsCtx(ctxA, 102).Session; got != filepath.Join(want.Data, "session-102") {
		t.Fatalf("ctxA leaked into session 102: %q", got)
	}
	if got := ResolvePaths(101).Session; got != filepath.Join(want.Data, "session-101") {
		t.Fatalf("global map mutated by context binding: %q", got)
	}
}
