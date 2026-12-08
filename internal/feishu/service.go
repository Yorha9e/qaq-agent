package feishu

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
	"github.com/larksuite/oapi-sdk-go/v3/ws"

	"github.com/Yorha9e/qaq-agent/internal/client"
	"github.com/Yorha9e/qaq-agent/internal/config"
	"github.com/Yorha9e/qaq-agent/internal/model"
	"github.com/Yorha9e/qaq-agent/internal/pipeline"
	"github.com/Yorha9e/qaq-agent/internal/thread"
)

// Service 是 cmd/qaq-feishu 长驻服务的本体：长连接问答面 + 卡片交互回调面 + webhook 通知面。
type Service struct {
	cfg         *config.Config
	settings    *Settings
	pipe        *pipeline.Pipeline
	tools       *client.ToolClient
	threads     *thread.Store
	api         *lark.Client // REST：发卡 / patch
	notifier    *Notifier    // webhook 通知面
	dedup       *Dedup       // msg_id 幂等
	bindings    *Bindings    // chat_id → project_id
	logger      *slog.Logger
	baseCtx     context.Context
	wg          sync.WaitGroup // 追踪异步 pipeline/feedback goroutine（优雅退出）
	turnTimeout time.Duration
}

// NewService 组装飞书服务（复用既有 pipeline；不改其行为）。
func NewService(cfg *config.Config, settings *Settings, pipe *pipeline.Pipeline,
	tools *client.ToolClient, threads *thread.Store, logger *slog.Logger) (*Service, error) {

	if err := settings.Validate(); err != nil {
		return nil, err
	}
	dedup, err := NewDedup(8192, dedupDiskPath(settings))
	if err != nil {
		return nil, fmt.Errorf("feishu: 去重器: %w", err)
	}
	bindings := NewBindings(settings.ChatBindings, func(chatID string) {
		logger.Warn("feishu: 首见未绑定 chat_id，待绑定（在 config [feishu.chat_bindings] 增补或由交互确认）", "chat_id", chatID)
	})
	var notifier *Notifier
	if settings.HasWebhook() {
		notifier = NewNotifier(settings.WebhookURL, settings.WebhookSecret)
	}
	return &Service{
		cfg:         cfg,
		settings:    settings,
		pipe:        pipe,
		tools:       tools,
		threads:     threads,
		api:         newLarkClient(settings.AppID, settings.AppSecret), // 已布防请求超时
		notifier:    notifier,
		dedup:       dedup,
		bindings:    bindings,
		logger:      logger,
		turnTimeout: 5 * time.Minute,
	}, nil
}

// SetBaseContext 设置异步任务的基础上下文（优雅退出用）。
func (s *Service) SetBaseContext(ctx context.Context) { s.baseCtx = ctx }

func dedupDiskPath(settings *Settings) string {
	// 去重落盘路径跟随线程库目录（避免污染仓库）；拿不到则仅内存。
	if settings.ThreadsPath == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(settings.ThreadsPath), "feishu-seen.jsonl")
}

// ---- 长连接运行 ----

// Run 启动长连接（阻塞直到 ctx 取消或连接终止；自动重连）。
func (s *Service) Run(ctx context.Context) error {
	disp := dispatcher.NewEventDispatcher("", "") // 长连接模式：事件由 ws 通道解密后直派，无需 verification token
	disp.OnP2MessageReceiveV1(s.onMessageReceive)
	disp.OnP2CardActionTrigger(s.onCardAction)

	cli := ws.NewClient(s.settings.AppID, s.settings.AppSecret,
		ws.WithEventHandler(disp),
		ws.WithLogLevel(larkcore.LogLevelWarn),
		ws.WithAutoReconnect(true),
		ws.WithOnReady(func() { s.logger.Info("feishu: 长连接就绪", "app_id", maskID(s.settings.AppID)) }),
		ws.WithOnError(func(err error) { s.logger.Error("feishu: 长连接错误", "err", err) }),
		ws.WithOnReconnecting(func() { s.logger.Warn("feishu: 长连接重连中") }),
		ws.WithOnReconnected(func() { s.logger.Info("feishu: 长连接已重连") }),
		ws.WithOnDisconnected(func() { s.logger.Warn("feishu: 长连接断开") }),
	)

	s.logger.Info("feishu: 启动长连接服务", "settings", s.settings.Redacted())
	err := cli.Start(ctx)

	// 优雅退出：等待在途 pipeline/feedback 收尾（有上限，防永久阻塞）。
	done := make(chan struct{})
	go func() { s.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		s.logger.Warn("feishu: 退出等待超时，仍有在途任务")
	}
	// 去重落盘是异步的（F7）：退出时 flush，避免最后一批 msg_id 丢失。
	s.dedup.Close()
	return err
}

// ---- 事件：im.message.receive_v1 ----

type questionTask struct {
	msgID     string
	chatID    string
	threadKey string
	text      string
	corr      string
}

// onMessageReceive 收到即 ACK（返回 nil=200），异步跑 pipeline。
func (s *Service) onMessageReceive(_ context.Context, ev *larkim.P2MessageReceiveV1) error {
	if ev.Event == nil || ev.Event.Message == nil {
		return nil
	}
	m := ev.Event.Message
	msgID := deref(m.MessageId)
	chatID := deref(m.ChatId)
	chatType := deref(m.ChatType)
	threadID := deref(m.ThreadId)
	msgType := deref(m.MessageType)

	if s.dedup.Seen(msgID) {
		s.logger.Info("feishu: 重复 msg_id，跳过（幂等）", "msg_id", msgID)
		return nil
	}
	if msgType != "text" {
		s.logger.Info("feishu: 忽略非文本消息", "msg_id", msgID, "msg_type", msgType)
		return nil
	}
	text := extractText(deref(m.Content), m.Mentions)
	if strings.TrimSpace(text) == "" {
		s.logger.Info("feishu: 空问题，忽略", "msg_id", msgID)
		return nil
	}
	// 群聊仅响应 @bot；私聊全响应。
	if chatType == "group" && !botMentioned(m.Mentions) {
		return nil
	}

	threadKey := ThreadKey(chatID, threadID)
	s.logger.Info("feishu: 收到问题，ACK 后异步处理", "msg_id", msgID, "chat_type", chatType,
		"thread_key", threadKey, "q_len", len([]rune(text)))

	base := s.baseCtx
	if base == nil {
		base = context.Background()
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.processQuestion(base, questionTask{msgID: msgID, chatID: chatID, threadKey: threadKey, text: text, corr: msgID})
	}()
	return nil
}

// processQuestion 异步：思考中卡 → pipeline → patch 最终卡。
func (s *Service) processQuestion(ctx context.Context, q questionTask) {
	ctx, cancel := context.WithTimeout(ctx, s.turnTimeout)
	defer cancel()

	project := s.bindings.Resolve(q.chatID) // P0 归属：群绑定；首见未绑定记日志

	mid, err := s.sendCard(ctx, q.chatID, ThinkingCard(s.settings.CardTitle))
	if err != nil {
		s.logger.Error("feishu: 发送思考中卡失败", "msg_id", q.msgID, "err", err)
		return
	}
	opts := CardOpts{
		ChatID: q.chatID, ThreadKey: q.threadKey, PatchMessageID: mid,
		Project: project, Question: q.text, Projects: s.projectList(ctx),
		TitlePrefix: s.settings.CardTitle, CorrelationID: q.corr,
	}
	res, err := s.pipe.Turn(ctx, pipeline.TurnInput{
		ThreadID: q.threadKey, Question: q.text, ExplicitProject: project, CorrelationID: q.corr,
	})
	if err != nil {
		s.logger.Error("feishu: pipeline 失败", "msg_id", q.msgID, "err", err)
		_ = s.patchCard(ctx, mid, ErrorCard(err))
		return
	}
	opts.TraceID = res.TraceID
	opts.CorrelationID = res.CorrelationID
	if err := s.patchCard(ctx, mid, RenderTurnCard(res, opts)); err != nil {
		s.logger.Error("feishu: patch 最终卡失败", "msg_id", q.msgID, "trace_id", res.TraceID, "err", err)
		return
	}
	s.logger.Info("feishu: 已回答", "msg_id", q.msgID, "trace_id", res.TraceID,
		"action", res.Action, "project", res.Project, "answer_credit", res.AnswerCredit, "degraded", res.Degraded)
}

// ---- 事件：card.action.trigger ----

func (s *Service) onCardAction(_ context.Context, ev *callback.CardActionTriggerEvent) (*callback.CardActionTriggerResponse, error) {
	if ev.Event == nil || ev.Event.Action == nil {
		return toastResp("已接收"), nil
	}
	val := ev.Event.Action.Value
	act, _ := val["act"].(string)
	base := s.baseCtx
	if base == nil {
		base = context.Background()
	}
	switch act {
	case "fb_up", "fb_down":
		typ := "up"
		if act == "fb_down" {
			typ = "down"
		}
		s.goFeedback(base, str(val["trace_id"]), typ, "feishu:"+act, str(val["corr"]))
		return toastResp("已记录反馈，谢谢！"), nil
	case "a3_pick":
		side := str(val["side"])
		typ, content := "confirm", "A3选择:"+SideLabel(side)
		if side == "neither" {
			typ, content = "correction", "A3选择:都不对，用户补充"
		}
		s.goFeedback(base, str(val["trace_id"]), typ, content, str(val["corr"]))
		return toastResp("已记录你的选择"), nil
	case "noop":
		// 「换个问法」：落 correction 反馈（内容含原问题），便于后续按新问法重答/补背景。
		s.goFeedback(base, str(val["trace_id"]), "correction", NoopFeedbackContent(str(val["q"])), str(val["corr"]))
		return toastResp("已记录，请补充背景后重问"), nil
	case "a2_other":
		// 「其他项目」：候选项目过多被折叠（或本就不在候选里）→ 回落**手工澄清**：
		// 由用户在群里直接说明所属项目，下一轮 @bot 时按新归属作答。
		return toastResp("请直接回复所属项目名（如 proj-xxx），我按该项目重新作答"), nil
	case "a2_pick":
		project := str(val["project"])
		chatID := str(val["chat_id"])
		threadKey := str(val["thread_key"])
		mid := str(val["mid"])
		q := str(val["q"])
		if project != "" && chatID != "" {
			s.bindings.Set(chatID, project) // 交互显式选择 → 沉淀群绑定
			if s.threads != nil && threadKey != "" {
				_ = s.threads.SetProject(threadKey, project)
			}
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.repick(base, chatID, threadKey, mid, q, project)
		}()
		return toastResp("正在按「" + project + "」重新作答…"), nil
	default:
		return toastResp("已接收"), nil
	}
}

// repick A2 选项回调：按所选项目重跑一轮并 patch 原卡。
func (s *Service) repick(ctx context.Context, chatID, threadKey, mid, q, project string) {
	ctx, cancel := context.WithTimeout(ctx, s.turnTimeout)
	defer cancel()
	if mid != "" {
		_ = s.patchCard(ctx, mid, ThinkingCard(s.settings.CardTitle))
	}
	opts := CardOpts{
		ChatID: chatID, ThreadKey: threadKey, PatchMessageID: mid,
		Project: project, Question: q, Projects: s.projectList(ctx),
		TitlePrefix: s.settings.CardTitle,
	}
	res, err := s.pipe.Turn(ctx, pipeline.TurnInput{ThreadID: threadKey, Question: q, ExplicitProject: project})
	if err != nil {
		if mid != "" {
			_ = s.patchCard(ctx, mid, ErrorCard(err))
		}
		return
	}
	opts.TraceID = res.TraceID
	opts.CorrelationID = res.CorrelationID
	if mid != "" {
		_ = s.patchCard(ctx, mid, RenderTurnCard(res, opts))
	}
	s.logger.Info("feishu: A2 选项已重答", "trace_id", res.TraceID, "project", project, "action", res.Action)
}

func (s *Service) goFeedback(ctx context.Context, traceID, typ, content, corr string) {
	if traceID == "" {
		return
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		fctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if _, err := s.tools.Feedback(fctx, model.FeedbackRequest{
			TraceID: traceID, Type: typ, Content: content, CorrelationID: corr,
		}); err != nil {
			s.logger.Error("feishu: feedback 失败", "trace_id", traceID, "type", typ, "err", err)
			return
		}
		s.logger.Info("feishu: feedback 已记录", "trace_id", traceID, "type", typ)
	}()
}

// ---- 发卡 / patch ----

func (s *Service) sendCard(ctx context.Context, chatID string, c map[string]any) (string, error) {
	content, err := MarshalCard(c)
	if err != nil {
		return "", err
	}
	req := larkim.NewCreateMessageReqBuilder().
		ReceiveIdType("chat_id").
		Body(larkim.NewCreateMessageReqBodyBuilder().
			ReceiveId(chatID).MsgType("interactive").Content(content).Build()).
		Build()
	resp, err := s.api.Im.Message.Create(ctx, req)
	if err != nil {
		return "", fmt.Errorf("im.create: %w", err)
	}
	if !resp.Success() {
		return "", fmt.Errorf("im.create code=%d msg=%s", resp.Code, resp.Msg)
	}
	if resp.Data == nil || resp.Data.MessageId == nil {
		return "", fmt.Errorf("im.create 无 message_id")
	}
	return *resp.Data.MessageId, nil
}

func (s *Service) patchCard(ctx context.Context, messageID string, c map[string]any) error {
	content, err := MarshalCard(c)
	if err != nil {
		return err
	}
	req := larkim.NewPatchMessageReqBuilder().
		MessageId(messageID).
		Body(larkim.NewPatchMessageReqBodyBuilder().Content(content).Build()).
		Build()
	resp, err := s.api.Im.Message.Patch(ctx, req)
	if err != nil {
		return fmt.Errorf("im.patch: %w", err)
	}
	if !resp.Success() {
		return fmt.Errorf("im.patch code=%d msg=%s", resp.Code, resp.Msg)
	}
	return nil
}

func (s *Service) projectList(ctx context.Context) []string {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	projects, err := s.tools.Projects(ctx)
	if err != nil {
		s.logger.Warn("feishu: 拉取项目列表失败（A2 选项将不可用）", "err", err)
		return nil
	}
	ids := make([]string, 0, len(projects))
	for _, p := range projects {
		ids = append(ids, p.ID)
	}
	return ids
}

// ---- 通知面 ----

// Notify 发送一张 **webhook** 通知卡（回归/更新/GAP）。返回留证结果。
//
// 契约修订后 webhook 通道**默认关闭**（需 [feishu].webhook_enabled=true 且 URL 非空）；
// 通知面主通道是 NotifyBot（app bot 发群）。
func (s *Service) Notify(ctx context.Context, kind NotificationKind, title, body string) (*WebhookResult, error) {
	if !s.settings.NotifyEnabled() {
		return nil, fmt.Errorf("feishu: 通知面总开关关闭（[feishu].notify=false）")
	}
	if s.notifier == nil {
		return nil, fmt.Errorf("feishu: webhook 通道未启用（需 [feishu].webhook_enabled=true 且 webhook_url 非空）")
	}
	return s.notifier.SendCard(ctx, NotificationCard(kind, title, body))
}

// NotifyEnabled 通知面是否可用（总开关打开）。
func (s *Service) NotifyEnabled() bool { return s.settings.NotifyEnabled() }

// NotifyTargets 通知目标群列表（取自 chat_bindings）。
func (s *Service) NotifyTargets() []string { return s.settings.NotifyTargets() }

// ---- 辅助 ----

// ThreadKey 线程键：feishu:<chat_id>[:<thread>]（供 internal/thread 分线程 + L5 注入）。
func ThreadKey(chatID, threadID string) string {
	if threadID != "" {
		return "feishu:" + chatID + ":" + threadID
	}
	return "feishu:" + chatID
}

var mentionRe = regexp.MustCompile(`@_user_\d+`)

// extractText 从消息 content JSON 取 text，并剥离 @提及占位符。
func extractText(contentJSON string, mentions []*larkim.MentionEvent) string {
	var c struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal([]byte(contentJSON), &c); err != nil {
		return ""
	}
	text := c.Text
	for _, m := range mentions {
		if m != nil && m.Key != nil && *m.Key != "" {
			text = strings.ReplaceAll(text, *m.Key, "")
		}
	}
	text = mentionRe.ReplaceAllString(text, "")
	return strings.TrimSpace(text)
}

// botMentioned 是否存在 @机器人 的提及（群聊触发判据）。
func botMentioned(mentions []*larkim.MentionEvent) bool {
	for _, m := range mentions {
		if m != nil && deref(m.MentionedType) == "bot" {
			return true
		}
	}
	return false
}

func toastResp(content string) *callback.CardActionTriggerResponse {
	return &callback.CardActionTriggerResponse{
		Toast: &callback.Toast{Type: "success", Content: content},
	}
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func str(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}
