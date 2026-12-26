package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/hadagaga/FinalHalo/internal/api"
	"github.com/hadagaga/FinalHalo/internal/config"
	"github.com/hadagaga/FinalHalo/internal/logging"
	"github.com/hadagaga/FinalHalo/internal/store"
)

// serve 运行外部调度 HTTP 服务（finalhalo serve [--addr 127.0.0.1:7878] [--config path]）。
func serve(ctx context.Context, args []string, out, diag io.Writer) int {
	fs := flag.NewFlagSet("finalhalo serve", flag.ContinueOnError)
	fs.SetOutput(diag)
	addr := fs.String("addr", "127.0.0.1:7878", "监听地址（默认仅本机回环）")
	path := fs.String("config", "", "配置文件路径")
	fs.Usage = func() {
		fmt.Fprintln(diag, "用法: finalhalo serve [--addr 127.0.0.1:7878] [--config config.toml]")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	cfg, err := config.Load(*path)
	if err != nil {
		fmt.Fprintln(diag, err)
		return 1
	}
	_ = logging.Init(logging.Config{
		Level: cfg.Log.Level, File: cfg.Log.File,
	})
	defer func() { _ = logging.Close() }()

	db, err := store.Open(cfg.Paths.DBFile)
	if err != nil {
		fmt.Fprintln(diag, err)
		return 1
	}
	defer db.Close()

	srv, err := api.New(cfg, db)
	if err != nil {
		fmt.Fprintln(diag, err)
		return 1
	}
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		fmt.Fprintln(diag, err)
		return 1
	}
	runs, toolsN, reqs := srv.Recovered()
	if runs > 0 || toolsN > 0 || reqs > 0 {
		fmt.Fprintf(diag, "启动恢复：中断运行 %d，未知工具执行 %d，未知请求 %d\n", runs, toolsN, reqs)
	}
	httpSrv := &http.Server{Handler: srv.Handler()}
	go func() {
		<-ctx.Done()
		shCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shCtx)
	}()
	fmt.Fprintf(out, "finalhalo serve listening on http://%s\n", ln.Addr().String())
	err = httpSrv.Serve(ln)
	srv.Close()
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		fmt.Fprintln(diag, err)
		return 1
	}
	return 0
}
