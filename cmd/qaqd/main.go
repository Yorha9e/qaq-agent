// Command qaqd 是 QAQ 知识问答 Harness 的服务端（知识基础设施）。
// 职责：多源 adapter 整合 / SQLite 存储（版本链+关系+哈希链事件）/ 索引 + embedding /
// 权限视图（claims→可见性谓词硬执行）。LLM 流量不进服务端（BYO-LLM）。
//
// 用法：
//
//	qaqd -config config.toml                 # 起服务
//	qaqd -config config.toml -seed demo-corpus  # 接入语料后起服务
//	qaqd -config config.toml -rebuild-index  # 从 chunks 重算（重嵌入）向量索引
package main

import (
	"context"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Yorha9e/qaq-agent/internal/config"
	"github.com/Yorha9e/qaq-agent/internal/embed"
	"github.com/Yorha9e/qaq-agent/internal/server"
	"github.com/Yorha9e/qaq-agent/internal/store"
	"github.com/Yorha9e/qaq-agent/internal/vector"
)

// newHTTPServer 建带超时的 HTTP 服务。
func newHTTPServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       180 * time.Second,
		WriteTimeout:      180 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
}

func main() {
	var (
		cfgPath = flag.String("config", "config.toml", "配置文件路径")
		seedDir = flag.String("seed", "", "接入语料目录（含 corpus.toml）后启动")
		rebuild = flag.Bool("rebuild-index", false, "从 chunks 重算向量索引后退出")
		addr    = flag.String("addr", "", "覆盖监听地址")
	)
	flag.Parse()

	log := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		log.Error("加载配置失败", "err", err)
		os.Exit(1)
	}
	if *addr != "" {
		cfg.Server.Addr = *addr
	}

	st, err := store.Open(cfg.Storage.SQLitePath)
	if err != nil {
		log.Error("打开存储失败", "err", err)
		os.Exit(1)
	}
	defer func() { _ = st.Close() }()

	emb := embed.New(cfg.Embedding.BaseURL, cfg.Embedding.Model, cfg.Embedding.APIKey, cfg.Embedding.Dimension)
	idx := vector.New()
	svc := server.New(st, emb, idx, cfg, log)

	if err := svc.LoadIndex(); err != nil {
		log.Error("加载索引失败", "err", err)
		os.Exit(1)
	}

	ctx := context.Background()
	if *seedDir != "" {
		res, err := svc.Seed(ctx, "seed", *seedDir)
		if err != nil {
			log.Error("接入语料失败", "err", err)
			os.Exit(1)
		}
		log.Info("语料接入完成", "files", res.FilesIngested, "entries", res.Entries, "relations", res.Relations, "idempotent", res.Idempotent)
		if err := svc.LoadIndex(); err != nil {
			log.Error("重载索引失败", "err", err)
			os.Exit(1)
		}
	}

	if *rebuild {
		n, err := svc.RebuildIndex(ctx)
		if err != nil {
			log.Error("重建索引失败", "err", err)
			os.Exit(1)
		}
		log.Info("索引已重建", "chunks", n)
		return
	}

	// 校验事件哈希链（启动自检，fail-closed）
	if err := st.VerifyChain(); err != nil {
		log.Error("事件哈希链校验失败", "err", err)
		os.Exit(1)
	}

	tokens := server.NewTokenIndex(cfg.Server.Tokens)
	srv := server.NewServer(svc, tokens, log)

	httpSrv := newHTTPServer(cfg.Server.Addr, srv)
	log.Info("qaqd 监听中", "addr", cfg.Server.Addr, "db", cfg.Storage.SQLitePath)

	// 优雅退出
	errCh := make(chan error, 1)
	go func() { errCh <- httpSrv.ListenAndServe() }()
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	select {
	case err := <-errCh:
		if err != nil {
			log.Error("服务退出", "err", err)
			os.Exit(1)
		}
	case <-sigCh:
		log.Info("收到退出信号，关闭中")
		_ = httpSrv.Shutdown(context.Background())
	}
}
