// Command qaq-feishu 是 QAQ 的飞书 adapter 长驻服务（BUILD-CONTRACT-FEISHU）：
// 长连接（WebSocket）双向问答 + 卡片交互回调 + webhook 通知面，复用 internal/pipeline。
//
// 子命令：
//
//	run          启动长驻服务（长连接问答 + 卡片回调 + 通知面）
//	notify       真发一张通知卡（回归/更新/GAP）——默认走 app bot 发群（-via bot），
//	             webhook 通道已注销并降级为显式开关（-via webhook，默认关闭）
//	card         渲染六态卡片样张 JSON 到目录（默认 run-evidence/feishu）
//	send-card    真发/patch 一张卡片（2.0 样张过审验证；-chat-id 或 -patch）
//	verify-sign  计算/校验 webhook 签名（算法自测）
//
// 每个命令输出一行 JSON；错误输出 {"error":{...}} 到 stderr 并非零退出。
// 凭证/签名密钥只从 config [feishu] 读取（支持环境变量覆盖），绝不入代码常量、不进日志。
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/Yorha9e/qaq-agent/internal/client"
	"github.com/Yorha9e/qaq-agent/internal/config"
	"github.com/Yorha9e/qaq-agent/internal/feishu"
	"github.com/Yorha9e/qaq-agent/internal/llm"
	"github.com/Yorha9e/qaq-agent/internal/pipeline"
	"github.com/Yorha9e/qaq-agent/internal/thread"
	"github.com/Yorha9e/qaq-agent/internal/trace"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "用法: qaq-feishu <run|notify|card|send-card|demo|verify-sign> [flags]")
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "run":
		err = cmdRun(os.Args[2:])
	case "notify":
		err = cmdNotify(os.Args[2:])
	case "card":
		err = cmdCard(os.Args[2:])
	case "send-card":
		err = cmdSendCard(os.Args[2:])
	case "demo":
		err = cmdDemo(os.Args[2:])
	case "verify-sign":
		err = cmdVerifySign(os.Args[2:])
	default:
		fmt.Fprintf(os.Stderr, "未知子命令: %s\n", os.Args[1])
		os.Exit(2)
	}
	if err != nil {
		emitErr(err)
		os.Exit(1)
	}
}

// ---- run ----

func cmdRun(args []string) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	var (
		configPath = fs.String("config", "config.toml", "配置文件")
		server     = fs.String("server", "", "服务端 base URL（空=取 [feishu].server 或 [server].addr）")
		token      = fs.String("token", "", "Bearer token（空=取 [feishu].token 或 dev-token-alpha）")
		threads    = fs.String("threads", "", "本地线程库路径（空=用户数据目录）")
		traceDir   = fs.String("trace-dir", "", "trace 目录（空=取 [storage].trace_dir）")
		snapshots  = fs.String("snapshots", "snapshots", "本地快照目录")
		logLevel   = fs.String("log", "info", "日志级别 debug|info|warn|error")
	)
	if err := fs.Parse(args); err != nil {
		return err
	}

	logger := newLogger(*logLevel)
	deps, err := buildDeps(*configPath, *server, *token, *threads, *traceDir, *snapshots, logger)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	svc := deps.service
	svc.SetBaseContext(ctx)
	logger.Info("qaq-feishu: 服务启动", "settings", deps.settings.Redacted())

	runErr := svc.Run(ctx)

	// 优雅停机（SIGINT/SIGTERM）时 Start 返回 nil → 退出码 0；
	// 长连接致命错误时返回该 error → main 走 emitErr + 退出码 1（便于守护进程重启）。
	emit(map[string]any{"event": "run_stopped"})
	if runErr != nil {
		return fmt.Errorf("长连接异常终止: %w", runErr)
	}
	return nil
}

// ---- notify ----

// feishuNotifyTimeout 通知调用的超时（与 internal/feishu 的布防一致，双层保险）。
const feishuNotifyTimeout = 10 * time.Second

// cmdNotify 发一张通知卡（回归/更新/GAP）。
//
// 契约修订后**默认走 app bot 发群**（-via bot）：目标群取自 [feishu].chat_bindings；
// webhook 通道（-via webhook）已降级为显式开关，默认关闭（需 webhook_enabled=true）。
func cmdNotify(args []string) error {
	fs := flag.NewFlagSet("notify", flag.ContinueOnError)
	var (
		configPath = fs.String("config", "config.toml", "配置文件")
		kind       = fs.String("kind", "update", "regression|update|gap")
		title      = fs.String("title", "QAQ 通知", "通知标题")
		body       = fs.String("body", "这是一条来自 qaq-feishu 的通知测试。", "通知正文")
		via        = fs.String("via", "bot", "通知通道：bot(app bot 发群，主通道)|webhook(已注销，默认关闭)")
		out        = fs.String("out", "", "留证：把请求/响应 JSON 写入该文件（可选）")
	)
	if err := fs.Parse(args); err != nil {
		return err
	}
	settings, err := feishu.LoadSettings(*configPath)
	if err != nil {
		return err
	}
	if !settings.NotifyEnabled() {
		return errors.New("notify: 通知面总开关关闭（[feishu].notify=false）")
	}
	kindV := feishu.NotificationKind(*kind)
	switch *via {
	case "bot":
		deps, err := buildDeps(*configPath, "", "", "", "", "snapshots", newLogger("warn"))
		if err != nil {
			return err
		}
		// 超时布防：通知调用有界（网络黑洞时按时返回，不拖住命令）。
		ctx, cancel := context.WithTimeout(context.Background(), feishuNotifyTimeout)
		defer cancel()
		results, err := deps.service.NotifyBot(ctx, kindV, *title, *body)
		if *out != "" {
			writeNotifyEvidence(*out, map[string]any{
				"via":     "bot",
				"targets": deps.service.NotifyTargets(),
				"results": results,
			})
		}
		if err != nil {
			return fmt.Errorf("notify: %w", err)
		}
		emit(map[string]any{"via": "bot", "targets": deps.service.NotifyTargets(), "results": results})
		return nil
	case "webhook":
		if !settings.HasWebhook() {
			return errors.New("notify: webhook 通道未启用（需 [feishu].webhook_enabled=true 且 webhook_url 非空）")
		}
		n := feishu.NewNotifier(settings.WebhookURL, settings.WebhookSecret)
		res, err := n.SendCard(context.Background(), feishu.NotificationCard(kindV, *title, *body))
		// 无论成败都留证（请求体已掩码 sign；URL 掩码）；失败时返回 error 令退出码非零。
		if *out != "" {
			writeNotifyEvidence(*out, map[string]any{
				"via":            "webhook",
				"webhook_url":    feishu.MaskWebhookURL(settings.WebhookURL),
				"webhook_signed": settings.Signed(),
				"result":         res,
			})
		}
		if err != nil {
			return fmt.Errorf("notify: %w", err)
		}
		emit(map[string]any{"via": "webhook", "ok": res.OK, "code": res.Code, "msg": res.Msg,
			"signed": res.Signed, "elapsed_ms": res.ElapsedMs})
		return nil
	default:
		return fmt.Errorf("notify: 未知通道 %q（bot|webhook）", *via)
	}
}

// writeNotifyEvidence 落通知留证（缩进 JSON）。
func writeNotifyEvidence(path string, v any) {
	if path == "" {
		return
	}
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	b, _ := json.MarshalIndent(v, "", "  ")
	_ = os.WriteFile(path, b, 0o644)
}

// ---- card ----

func cmdCard(args []string) error {
	fs := flag.NewFlagSet("card", flag.ContinueOnError)
	var (
		configPath = fs.String("config", "config.toml", "配置文件")
		dir        = fs.String("dir", "run-evidence/feishu", "样张输出目录")
	)
	if err := fs.Parse(args); err != nil {
		return err
	}
	settings, _ := feishu.LoadSettings(*configPath) // 失败也用空 settings 渲染样张
	prefix := ""
	if settings != nil {
		prefix = settings.CardTitle
	}
	samples := feishu.SampleCards(prefix)
	if err := os.MkdirAll(*dir, 0o755); err != nil {
		return err
	}
	written := []string{}
	for name, c := range samples {
		b, err := json.MarshalIndent(c, "", "  ")
		if err != nil {
			return err
		}
		path := filepath.Join(*dir, name+".json")
		if err := os.WriteFile(path, append(b, '\n'), 0o644); err != nil {
			return err
		}
		written = append(written, path)
	}
	emit(map[string]any{"written": written})
	return nil
}

// ---- send-card ----

// cmdSendCard 真发一张卡片（2.0 样张过审验证 / 联调复现）。
//
// 默认发样张 "01-A0-answer"（含**原生表格**信用面板）到 -chat-id；
// -file 则发指定卡片 JSON 文件；-patch <message_id> 改为 patch 一张已发出的卡
// （生产路径「思考中卡 → 最终卡」的 2.0 更新验证）。
//
// 凭证只从 config [feishu] 读（支持环境变量覆盖），绝不进日志/证据。
func cmdSendCard(args []string) error {
	fs := flag.NewFlagSet("send-card", flag.ContinueOnError)
	var (
		configPath = fs.String("config", "config.toml", "配置文件")
		chatID     = fs.String("chat-id", "", "目标 chat_id（send 必填）")
		sample     = fs.String("sample", "01-A0-answer", "样张名（card 子命令产物）")
		file       = fs.String("file", "", "直接发指定卡片 JSON 文件（优先于 -sample）")
		patchID    = fs.String("patch", "", "改为 patch 该 message_id（思考中卡 → 最终卡）")
		out        = fs.String("out", "", "留证：把发送/响应结果写入该文件（可选）")
	)
	if err := fs.Parse(args); err != nil {
		return err
	}
	settings, err := feishu.LoadSettings(*configPath)
	if err != nil {
		return err
	}
	// 卡片来源：-file（任意卡片 JSON）优先，否则取样张。
	var (
		card map[string]any
		from = *sample
	)
	switch {
	case *file != "":
		b, err := os.ReadFile(*file)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(b, &card); err != nil {
			return fmt.Errorf("send-card: 解析卡片文件失败: %w", err)
		}
		from = *file
	default:
		samples := feishu.SampleCards(settings.CardTitle)
		c, ok := samples[*sample]
		if !ok {
			return fmt.Errorf("send-card: 未知样张 %q", *sample)
		}
		card = c
	}
	schema, _ := card["schema"].(string)

	ctx, cancel := context.WithTimeout(context.Background(), feishuNotifyTimeout)
	defer cancel()
	var (
		res feishu.BotNotifyResult
	)
	if *patchID != "" {
		res, err = feishu.PatchCardOnce(ctx, settings.AppID, settings.AppSecret, *patchID, card)
	} else {
		if *chatID == "" {
			return errors.New("send-card: 需 -chat-id（或用 -patch <message_id>）")
		}
		res, err = feishu.SendCardOnce(ctx, settings.AppID, settings.AppSecret, *chatID, card)
	}
	evidence := map[string]any{
		"mode":       map[bool]string{true: "patch", false: "send"}[*patchID != ""],
		"card":       from,
		"schema":     schema,
		"ok":         res.OK,
		"code":       res.Code,
		"msg":        res.Msg,
		"chat_id":    res.ChatID,
		"target":     map[bool]string{true: *patchID, false: *chatID}[*patchID != ""],
		"message_id": res.MessageID,
		"elapsed_ms": res.ElapsedMs,
	}
	if *out != "" {
		writeNotifyEvidence(*out, evidence)
	}
	emit(evidence)
	if err != nil {
		return err
	}
	return nil
}

// ---- demo ----

// cmdDemo 跑一轮**真实** pipeline（复用 internal/pipeline，连真实 LLM+服务端），
// 用飞书卡片渲染器出图并落盘——联调/留证用（无需真实飞书会话即可验证卡片glue）。
func cmdDemo(args []string) error {
	fs := flag.NewFlagSet("demo", flag.ContinueOnError)
	var (
		configPath = fs.String("config", "config.toml", "配置文件")
		server     = fs.String("server", "http://127.0.0.1:8096", "服务端 base URL")
		token      = fs.String("token", "bench-token", "Bearer token")
		q          = fs.String("q", "", "问题文本")
		project    = fs.String("project", "", "显式项目域（P0 归属）")
		thread     = fs.String("thread", "feishu:demo", "线程键")
		out        = fs.String("out", "run-evidence/feishu/demo-card.json", "卡片样张输出")
		traceDir   = fs.String("trace-dir", "run-evidence/feishu/traces", "trace 目录")
	)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *q == "" {
		return errors.New("demo: 需 -q 问题")
	}
	logger := newLogger("warn")
	d, err := buildDeps(*configPath, *server, *token, filepath.Join(filepath.Dir(*out), "demo-threads.db"), *traceDir, filepath.Join(filepath.Dir(*out), "snapshots"), logger)
	if err != nil {
		return err
	}
	res, err := d.pipe.Turn(context.Background(), pipeline.TurnInput{
		ThreadID: *thread, Question: *q, ExplicitProject: *project,
	})
	if err != nil {
		return err
	}
	card := feishu.RenderTurnCard(res, feishu.CardOpts{
		TraceID: res.TraceID, CorrelationID: res.CorrelationID,
		ChatID: "oc_demo", ThreadKey: *thread, PatchMessageID: "om_demo",
		Project: res.Project, Question: *q, TitlePrefix: d.settings.CardTitle,
	})
	if err := os.MkdirAll(filepath.Dir(*out), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(card, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(*out, append(b, '\n'), 0o644); err != nil {
		return err
	}
	emit(map[string]any{
		"trace_id": res.TraceID, "action": res.Action, "project": res.Project,
		"answer_credit": res.AnswerCredit, "degraded": res.Degraded,
		"citations": res.Citations, "card_out": *out,
	})
	return nil
}

// ---- verify-sign ----

func cmdVerifySign(args []string) error {
	fs := flag.NewFlagSet("verify-sign", flag.ContinueOnError)
	var (
		ts     = fs.Int64("ts", time.Now().Unix(), "秒级时间戳")
		secret = fs.String("secret", "", "签名密钥（亦可环境变量 QAQ_FEISHU_WEBHOOK_SECRET）")
		sign   = fs.String("sign", "", "待校验签名（提供则校验，否则仅计算）")
	)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *secret == "" {
		*secret = os.Getenv("QAQ_FEISHU_WEBHOOK_SECRET")
	}
	if *secret == "" {
		return errors.New("verify-sign: 需 -secret 或环境变量 QAQ_FEISHU_WEBHOOK_SECRET")
	}
	computed := feishu.WebhookSign(*ts, *secret)
	out := map[string]any{"timestamp": *ts, "sign": computed}
	if *sign != "" {
		out["match"] = feishu.VerifyWebhookSign(*ts, *secret, *sign)
	}
	emit(out)
	return nil
}

// ---- 依赖组装 ----

type deps struct {
	settings *feishu.Settings
	service  *feishu.Service
	pipe     *pipeline.Pipeline
}

func buildDeps(configPath, server, token, threadsPath, traceDir, snapshots string, logger *slog.Logger) (*deps, error) {
	cfg, err := config.Load(configPath)
	if err != nil {
		return nil, err
	}
	settings, err := feishu.LoadSettings(configPath)
	if err != nil {
		return nil, err
	}
	if err := settings.Validate(); err != nil {
		return nil, err
	}
	// 连接面：flag > [feishu] > [server].addr
	if server == "" {
		server = firstNonEmpty(settings.ServerURL, "http://"+cfg.Server.Addr)
	}
	if token == "" {
		token = firstNonEmpty(settings.Token, "dev-token-alpha")
	}
	if traceDir == "" {
		traceDir = firstNonEmpty(settings.TraceDir, cfg.Storage.TraceDir)
	}

	lm := llm.NewFromConfig(cfg.LLM)
	lm.Stream = cfg.LLM.Stream
	tools := client.NewToolClient(server, token, snapshots)
	tools.SnapshotTTL = time.Duration(cfg.Storage.SnapshotTTLMinutes) * time.Minute
	sink, err := trace.NewSink(traceDir)
	if err != nil {
		return nil, err
	}
	if threadsPath == "" {
		threadsPath = firstNonEmpty(settings.ThreadsPath, defaultThreadsPath(configPath, server))
	}
	settings.ThreadsPath = threadsPath
	tstore, err := thread.Open(threadsPath)
	if err != nil {
		return nil, err
	}
	pipe := pipeline.New(cfg, lm, tools, sink, tstore)
	svc, err := feishu.NewService(cfg, settings, pipe, tools, tstore, logger)
	if err != nil {
		return nil, err
	}
	return &deps{settings: settings, service: svc, pipe: pipe}, nil
}

func defaultThreadsPath(configPath, server string) string {
	base, err := os.UserConfigDir()
	if err != nil || base == "" {
		base = os.TempDir()
	}
	absCfg, err := filepath.Abs(configPath)
	if err != nil {
		absCfg = configPath
	}
	sum := sha256.Sum256([]byte(absCfg + "\x1f" + server + "\x1f" + "feishu"))
	return filepath.Join(base, "qaq", hex.EncodeToString(sum[:])[:12], "threads.db")
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func newLogger(level string) *slog.Logger {
	var lv slog.Level
	switch level {
	case "debug":
		lv = slog.LevelDebug
	case "warn":
		lv = slog.LevelWarn
	case "error":
		lv = slog.LevelError
	default:
		lv = slog.LevelInfo
	}
	return slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: lv}))
}

// ---- IO ----

func emit(v any) {
	b, err := json.Marshal(v)
	if err != nil {
		emitErr(err)
		os.Exit(1)
	}
	fmt.Println(string(b))
}

func emitErr(err error) {
	code := "error"
	var apiErr *client.APIError
	if errors.As(err, &apiErr) {
		code = apiErr.Code
	}
	b, _ := json.Marshal(map[string]any{"error": map[string]string{"code": code, "message": err.Error()}})
	fmt.Fprintf(os.Stderr, "%s\n", string(b))
}
