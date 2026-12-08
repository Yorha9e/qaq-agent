// Command qaq 是 QAQ 知识问答 Harness 的客户端（harness 本体）。
// 编排管道 P0–P2 / prompt 全套 / LLM 调用（BYO-LLM）/ credit 与触发表 / 线程持久化 / trace。
//
// 子命令：ask / ingest / feedback / regress / export-snapshot / import-snapshot
// 每个命令输出一行 JSON；错误输出 {"error":{...}} 到 stderr 并非零退出。
package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/Yorha9e/qaq-agent/internal/client"
	"github.com/Yorha9e/qaq-agent/internal/config"
	"github.com/Yorha9e/qaq-agent/internal/feishu"
	"github.com/Yorha9e/qaq-agent/internal/gov"
	"github.com/Yorha9e/qaq-agent/internal/llm"
	"github.com/Yorha9e/qaq-agent/internal/model"
	"github.com/Yorha9e/qaq-agent/internal/pipeline"
	"github.com/Yorha9e/qaq-agent/internal/thread"
	"github.com/Yorha9e/qaq-agent/internal/trace"
)

// globalFlags 是所有子命令共享的连接/配置参数。
type globalFlags struct {
	config      string
	server      string
	token       string
	thread      string
	project     string
	corr        string
	threads     string
	snapshot    string
	traceDir    string
	govManifest string
	govLambda   float64
}

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "用法: qaq <ask|ingest|feedback|regress|export-snapshot|import-snapshot> [flags]")
		os.Exit(2)
	}
	cmd := os.Args[1]
	var err error
	switch cmd {
	case "ask":
		err = cmdAsk(os.Args[2:])
	case "ingest":
		err = cmdIngest(os.Args[2:])
	case "feedback":
		err = cmdFeedback(os.Args[2:])
	case "regress":
		err = cmdRegress(os.Args[2:])
	case "export-snapshot":
		err = cmdExport(os.Args[2:])
	case "import-snapshot":
		err = cmdImport(os.Args[2:])
	default:
		fmt.Fprintf(os.Stderr, "未知子命令: %s\n", cmd)
		os.Exit(2)
	}
	if err != nil {
		emitErr(err)
		os.Exit(1)
	}
}

func addGlobal(fs *flag.FlagSet, g *globalFlags) {
	fs.StringVar(&g.config, "config", "config.toml", "配置文件")
	fs.StringVar(&g.server, "server", "http://127.0.0.1:8080", "服务端 base URL")
	fs.StringVar(&g.token, "token", "dev-token-alpha", "Bearer token")
	fs.StringVar(&g.thread, "thread", "", "线程 ID（历史/归属继承）")
	fs.StringVar(&g.project, "project", "", "显式项目域（P0 归属）")
	fs.StringVar(&g.corr, "corr", "", "correlation_id（跨端互引）")
	fs.StringVar(&g.threads, "threads", "", "本地线程库路径（空=用户数据目录，按 config+server 隔离）")
	fs.StringVar(&g.snapshot, "snapshots", "snapshots", "本地快照目录")
	fs.StringVar(&g.traceDir, "trace-dir", "", "本地 trace 目录（空=取 config [storage].trace_dir）")
	fs.StringVar(&g.govManifest, "gov-manifest", "", "[beta] fuse_v0=true 时的 gov manifest JSONL")
	fs.Float64Var(&g.govLambda, "gov-lambda", 0, "[beta] fuse_v0=true 时显式指定 0.1/0.2/0.4/0.8")
}

func loadConfig(path string) (*config.Config, error) { return config.Load(path) }

// defaultThreadsPath 线程库默认路径：用户数据目录（非仓库/语料目录），并按
// config+server 派生隔离键——既不污染仓库与 demo-corpus，也避免不同项目的
// 线程历史互相串扰（同名线程 ID 跨项目共用一份历史）。
func defaultThreadsPath(configPath, server string) string {
	base, err := os.UserConfigDir()
	if err != nil || base == "" {
		base = os.TempDir()
	}
	absCfg, err := filepath.Abs(configPath)
	if err != nil {
		absCfg = configPath
	}
	sum := sha256.Sum256([]byte(absCfg + "\x1f" + server))
	return filepath.Join(base, "qaq", hex.EncodeToString(sum[:])[:12], "threads.db")
}

// buildPipeline 组装客户端 harness 全部依赖。
func buildPipeline(g *globalFlags) (*pipeline.Pipeline, *client.ToolClient, error) {
	cfg, err := loadConfig(g.config)
	if err != nil {
		return nil, nil, err
	}
	lm := llm.NewFromConfig(cfg.LLM)
	lm.Stream = cfg.LLM.Stream
	tools := client.NewToolClient(g.server, g.token, g.snapshot)
	tools.SnapshotTTL = time.Duration(cfg.Storage.SnapshotTTLMinutes) * time.Minute
	traceDir := cfg.Storage.TraceDir
	if g.traceDir != "" {
		traceDir = g.traceDir
	}
	sink, err := trace.NewSink(traceDir)
	if err != nil {
		return nil, nil, err
	}
	threadsPath := g.threads
	if threadsPath == "" {
		threadsPath = defaultThreadsPath(g.config, g.server)
	}
	tstore, err := thread.Open(threadsPath)
	if err != nil {
		return nil, nil, err
	}
	_ = tstore // pipeline 持有；进程退出即关闭
	p := pipeline.New(cfg, lm, tools, sink, tstore)
	if cfg.Beta.FuseV0 {
		if g.govManifest == "" {
			return nil, nil, fmt.Errorf("[beta] fuse_v0=true requires -gov-manifest")
		}
		manifests, err := gov.LoadManifestJSONL(g.govManifest)
		if err != nil {
			return nil, nil, err
		}
		if err := p.SetGovFuse(manifests, g.govLambda); err != nil {
			return nil, nil, err
		}
	}
	return p, tools, nil
}

func cmdAsk(args []string) error {
	g := &globalFlags{}
	fs := flag.NewFlagSet("ask", flag.ContinueOnError)
	addGlobal(fs, g)
	q := fs.String("q", "", "问题文本")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *q == "" {
		return fmt.Errorf("ask: 需 -q 问题")
	}
	p, _, err := buildPipeline(g)
	if err != nil {
		return err
	}
	res, err := p.Turn(context.Background(), pipeline.TurnInput{
		ThreadID: g.thread, Question: *q, ExplicitProject: g.project, CorrelationID: g.corr,
	})
	if err != nil {
		return err
	}
	emit(res)
	return nil
}

func cmdIngest(args []string) error {
	g := &globalFlags{}
	fs := flag.NewFlagSet("ingest", flag.ContinueOnError)
	addGlobal(fs, g)
	file := fs.String("file", "", "源文件路径")
	format := fs.String("format", "md", "md|text|structured")
	scope := fs.String("scope", "", "global|org:x|project:x（空则按 project 推）")
	srcType := fs.String("source_type", "project_doc", "formal|project_doc|meeting|chat")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *file == "" {
		return fmt.Errorf("ingest: 需 -file")
	}
	content, err := os.ReadFile(*file)
	if err != nil {
		return err
	}
	_, tools, err := buildPipeline(g)
	if err != nil {
		return err
	}
	resp, err := tools.Ingest(context.Background(), model.IngestRequest{
		Path: *file, Format: *format, Content: string(content),
		Scope: *scope, ProjectID: g.project, SourceType: *srcType,
	})
	if err != nil {
		return err
	}
	// 通知面（可选）：本次 ingest 触发 supersede（旧版降级为历史结论）时发知识更新通知。
	if len(resp.Superseded) > 0 {
		notifyFeishu(context.Background(), g.config, feishu.NotifyUpdate, "知识更新",
			fmt.Sprintf("ingest %s：%d 条旧版本降级为历史结论。", *file, len(resp.Superseded)))
	}
	emit(resp)
	return nil
}

func cmdFeedback(args []string) error {
	g := &globalFlags{}
	fs := flag.NewFlagSet("feedback", flag.ContinueOnError)
	addGlobal(fs, g)
	traceID := fs.String("trace", "", "trace_id")
	typ := fs.String("type", "", "up|down|correction|gap|confirm")
	content := fs.String("content", "", "反馈内容")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *traceID == "" || *typ == "" {
		return fmt.Errorf("feedback: 需 -trace 与 -type")
	}
	_, tools, err := buildPipeline(g)
	if err != nil {
		return err
	}
	resp, err := tools.Feedback(context.Background(), model.FeedbackRequest{
		TraceID: *traceID, Type: *typ, Content: *content, CorrelationID: g.corr,
	})
	if err != nil {
		return err
	}
	// 通知面（可选）：GAP 登记发缺口通知。
	if *typ == "gap" {
		notifyFeishu(context.Background(), g.config, feishu.NotifyGap, "GAP 登记",
			fmt.Sprintf("trace=%s %s", *traceID, *content))
	}
	emit(resp)
	return nil
}

// SmokeQ 是回归题集的一条。
type SmokeQ struct {
	ID            string   `json:"id"`
	Question      string   `json:"question"`
	ProjectDomain string   `json:"project_domain"`
	ExpectAction  string   `json:"expect_action"`
	ExpectRefs    []string `json:"expect_refs"`
	Notes         string   `json:"notes"`
}

// RegressRow 是回归输出的一条。
type RegressRow struct {
	ID            string   `json:"id"`
	Question      string   `json:"question"`
	ProjectDomain string   `json:"project_domain"`
	Action        string   `json:"action"`
	Answer        string   `json:"answer"`
	AnswerCredit  float64  `json:"answer_credit"`
	Refs          []string `json:"refs"`
	Changed       *bool    `json:"changed,omitempty"`
	BeforeAction  string   `json:"before_action,omitempty"`
	BeforeAnswer  string   `json:"before_answer,omitempty"`
}

func cmdRegress(args []string) error {
	g := &globalFlags{}
	fs := flag.NewFlagSet("regress", flag.ContinueOnError)
	addGlobal(fs, g)
	set := fs.String("set", "smoke-questions.jsonl", "题集 JSONL")
	baseline := fs.String("baseline", "", "基线结果 JSONL（提供则输出前后对比）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	questions, err := readSmoke(*set)
	if err != nil {
		return err
	}
	base := map[string]RegressRow{}
	if *baseline != "" {
		base, err = readBaseline(*baseline)
		if err != nil {
			return err
		}
	}
	p, _, err := buildPipeline(g)
	if err != nil {
		return err
	}
	w := bufio.NewWriter(os.Stdout)
	defer func() { _ = w.Flush() }()
	for _, sq := range questions {
		// 每题独立线程，显式带项目域（隔离回归，避免历史串扰）
		res, err := p.Turn(context.Background(), pipeline.TurnInput{
			ThreadID: "regress-" + sq.ID, Question: sq.Question, ExplicitProject: sq.ProjectDomain,
		})
		if err != nil {
			return err
		}
		refs := []string{}
		for _, e := range res.Evidence {
			refs = append(refs, e.SourceRef)
		}
		row := RegressRow{
			ID: sq.ID, Question: sq.Question, ProjectDomain: sq.ProjectDomain,
			Action: res.Action, Answer: res.Answer, AnswerCredit: res.AnswerCredit, Refs: refs,
		}
		if b, ok := base[sq.ID]; ok {
			changed := (b.Action != row.Action) || (b.Answer != row.Answer)
			row.Changed = &changed
			row.BeforeAction = b.Action
			row.BeforeAnswer = b.Answer
		}
		bb, _ := json.Marshal(row)
		_, _ = w.Write(bb)
		_ = w.WriteByte('\n')
	}
	// 通知面（可选）：回归结果经 app bot 发群（[feishu].notify=true 且有 chat_bindings 时）。
	notifyFeishu(context.Background(), g.config, feishu.NotifyRegression, "回归完成",
		fmt.Sprintf("回归 %d 题完成（详见命令输出）。", len(questions)))
	return nil
}

func cmdExport(args []string) error {
	g := &globalFlags{}
	fs := flag.NewFlagSet("export-snapshot", flag.ContinueOnError)
	addGlobal(fs, g)
	out := fs.String("out", "snapshot-export.json", "输出文件")
	if err := fs.Parse(args); err != nil {
		return err
	}
	_, tools, err := buildPipeline(g)
	if err != nil {
		return err
	}
	resp, err := tools.Entries(context.Background(), model.EntriesRequest{Op: "search"})
	if err != nil {
		return err
	}
	b, _ := json.MarshalIndent(resp.Entries, "", "  ")
	if err := os.WriteFile(*out, b, 0o644); err != nil {
		return err
	}
	emit(map[string]any{"exported": len(resp.Entries), "out": *out})
	return nil
}

func cmdImport(args []string) error {
	g := &globalFlags{}
	fs := flag.NewFlagSet("import-snapshot", flag.ContinueOnError)
	addGlobal(fs, g)
	in := fs.String("in", "snapshot-export.json", "输入文件")
	if err := fs.Parse(args); err != nil {
		return err
	}
	raw, err := os.ReadFile(*in)
	if err != nil {
		return err
	}
	var entries []model.EntryView
	if err := json.Unmarshal(raw, &entries); err != nil {
		return err
	}
	_, tools, err := buildPipeline(g)
	if err != nil {
		return err
	}
	imported := 0
	for i := range entries {
		e := entries[i]
		if _, err := tools.Entries(context.Background(), model.EntriesRequest{Op: "upsert", Entry: &e}); err != nil {
			return err
		}
		imported++
	}
	emit(map[string]any{"imported": imported})
	return nil
}

// ---- 飞书通知（可选接线） ----

// feishuNotifyTimeout 通知调用的超时（与 internal/feishu 的布防一致，双层保险）。
const feishuNotifyTimeout = 10 * time.Second

// notifyFeishu 可选飞书通知（契约修订后走 **app bot 发群**，与答案卡同一通道）。
//
// 触发条件（缺一即静默跳过、不影响主流程）：
//   - [feishu].notify = true（通知面总开关）
//   - 配置了 [feishu].chat_bindings（通知目标群；群即项目域）
//   - 应用已发版且具备 im:message:send_as_bot 权限
//
// 结果只写 stderr（stdout 是命令的 JSON 输出面，不混入通知日志）。
func notifyFeishu(ctx context.Context, configPath string, kind feishu.NotificationKind, title, body string) {
	settings, err := feishu.LoadSettings(configPath)
	if err != nil || !settings.NotifyEnabled() {
		return
	}
	targets := settings.NotifyTargets()
	if len(targets) == 0 {
		return
	}
	// 超时布防：通知调用有界（网络黑洞时按时返回，不拖住主流程）。
	ctx, cancel := context.WithTimeout(ctx, feishuNotifyTimeout)
	defer cancel()
	results, err := feishu.NotifyBotOnce(ctx, settings.AppID, settings.AppSecret, targets, kind, title, body)
	for _, r := range results {
		fmt.Fprintln(os.Stderr, fmt.Sprintf("feishu 通知：chat=%s ok=%v code=%d msg=%s", r.ChatID, r.OK, r.Code, r.Msg))
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, fmt.Sprintf("feishu 通知失败（不影响主流程）：%v", err))
	}
}

// ---- IO 辅助 ----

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
	if e, ok := err.(*client.APIError); ok {
		code = e.Code
	}
	b, _ := json.Marshal(model.ErrorBody{Error: model.ErrorDetail{Code: code, Message: err.Error()}})
	fmt.Fprintf(os.Stderr, "%s\n", string(b))
}

func readSmoke(path string) ([]SmokeQ, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	var out []SmokeQ
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		line := trimBOM(sc.Text())
		if line == "" {
			continue
		}
		var q SmokeQ
		if err := json.Unmarshal([]byte(line), &q); err != nil {
			return nil, fmt.Errorf("解析题集行失败: %w", err)
		}
		out = append(out, q)
	}
	return out, sc.Err()
}

func readBaseline(path string) (map[string]RegressRow, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	out := map[string]RegressRow{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			continue
		}
		var r RegressRow
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			return nil, err
		}
		out[r.ID] = r
	}
	return out, sc.Err()
}

func trimBOM(s string) string {
	if len(s) >= 3 && s[0] == 0xEF && s[1] == 0xBB && s[2] == 0xBF {
		return s[3:]
	}
	return s
}
