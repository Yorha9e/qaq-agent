package feishu

import (
	"context"
	"fmt"
	"strings"
	"time"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
)

// 契约修订（2026-11-28，建造期间）：自定义机器人 webhook **已注销** →
// **通知面移除 webhook 通道**，回归结果 / 知识更新 / GAP 登记三类通知统一走
// **app bot 发群**（im:message:send_as_bot，与答案卡同一通道：
// Im.Message.Create + ReceiveIdType=chat_id）。
//
// 目标群取自 [feishu].chat_bindings（群即项目域：chat_id → project_id），
// 未绑定任何群时通知无处可发 → 明确报错，不静默丢弃。

// 通知路径的超时布防（两层）：
//
//  1. SDK/HTTP 层：lark.WithReqTimeout → http.Client.Timeout（覆盖建连+读写）。
//  2. ctx 层：context.WithTimeout（覆盖「取 token + 发消息」全过程）。
//
// 没有这两层时，网络黑洞会让通知调用阻塞到 OS 级 TCP 超时（分钟级），
// 「通知失败不影响主流程」就失效了（主流程被拖住）。
var (
	// botRequestTimeout app bot REST 单请求超时（SDK http.Client.Timeout）。
	// 变量而非常量：单测需缩短（生产恒为 10s）。
	botRequestTimeout = 10 * time.Second
	// botNotifyTimeout 单次通知调用的总超时（ctx deadline）。
	botNotifyTimeout = 10 * time.Second
)

// newLarkClient 构造飞书 REST client（**已布防请求超时**）。
// 变量而非函数：单测可替换/注入假端点与假传输。
var newLarkClient = func(appID, appSecret string, extra ...lark.ClientOptionFunc) *lark.Client {
	opts := append([]lark.ClientOptionFunc{lark.WithReqTimeout(botRequestTimeout)}, extra...)
	return lark.NewClient(appID, appSecret, opts...)
}

// BotNotifyResult 一次 app bot 通知的发送结果（留证；不含任何密钥）。
type BotNotifyResult struct {
	OK        bool   `json:"ok"`
	ChatID    string `json:"chat_id"`
	MessageID string `json:"message_id,omitempty"`
	Code      int    `json:"code"` // 飞书业务码（0=成功）
	Msg       string `json:"msg"`  // 飞书返回信息
	ElapsedMs int64  `json:"elapsed_ms"`
}

// NotifyBot 通过 app bot 往目标群发一张通知卡（契约修订后的通知面主通道）。
//
// 目标群 = [feishu].chat_bindings 的全部 chat_id（字典序，逐个发送）。
// 前置：① [feishu].notify 总开关打开；② 至少一个绑定群；③ 应用已发版且具备
// im:message:send_as_bot 权限。
func (s *Service) NotifyBot(ctx context.Context, kind NotificationKind, title, body string) ([]BotNotifyResult, error) {
	// ctx 超时布防：通知失败不得拖住主流程（网络黑洞时最多等 botNotifyTimeout）。
	ctx, cancel := context.WithTimeout(ctx, botNotifyTimeout)
	defer cancel()
	if !s.settings.NotifyEnabled() {
		return nil, fmt.Errorf("feishu: 通知面总开关关闭（[feishu].notify=false）")
	}
	targets := s.settings.NotifyTargets()
	if len(targets) == 0 {
		return nil, fmt.Errorf("feishu: 无通知目标群（[feishu].chat_bindings 为空）")
	}
	card := NotificationCard(kind, title, body)
	results := make([]BotNotifyResult, 0, len(targets))
	var firstErr error
	for _, chatID := range targets {
		res, err := s.sendBotCard(ctx, chatID, card)
		results = append(results, res)
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return results, firstErr
}

// sendBotCard app bot 发一张交互卡到指定群（Im.Message.Create，ReceiveIdType=chat_id）。
func (s *Service) sendBotCard(ctx context.Context, chatID string, c map[string]any) (BotNotifyResult, error) {
	return sendBotCardWith(ctx, s.api, chatID, c)
}

// NotifyBotOnce 通过 app bot 往指定群发通知卡（**无需长连接**；供 cmd 层接线：
// 回归/知识更新/GAP 三个触发点）。凭证缺失或无目标群时报错，由调用方决定是否降级。
func NotifyBotOnce(ctx context.Context, appID, appSecret string, chatIDs []string,
	kind NotificationKind, title, body string) ([]BotNotifyResult, error) {

	if strings.TrimSpace(appID) == "" || strings.TrimSpace(appSecret) == "" {
		return nil, fmt.Errorf("feishu: 缺应用凭证，无法发 app bot 通知")
	}
	if len(chatIDs) == 0 {
		return nil, fmt.Errorf("feishu: 无通知目标群")
	}
	// ctx 超时布防：取 token + 发消息全过程有界（网络黑洞时按时返回）。
	ctx, cancel := context.WithTimeout(ctx, botNotifyTimeout)
	defer cancel()
	api := newLarkClient(appID, appSecret)
	card := NotificationCard(kind, title, body)
	results := make([]BotNotifyResult, 0, len(chatIDs))
	var firstErr error
	for _, chatID := range chatIDs {
		res, err := sendBotCardWith(ctx, api, chatID, card)
		results = append(results, res)
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return results, firstErr
}

// sendBotCardWith 用给定 REST client 发一张交互卡到指定群。
func sendBotCardWith(ctx context.Context, api *lark.Client, chatID string, c map[string]any) (BotNotifyResult, error) {
	res := BotNotifyResult{ChatID: chatID}
	content, err := MarshalCard(c)
	if err != nil {
		return res, err
	}
	req := larkim.NewCreateMessageReqBuilder().
		ReceiveIdType("chat_id").
		Body(larkim.NewCreateMessageReqBodyBuilder().
			ReceiveId(chatID).MsgType("interactive").Content(content).Build()).
		Build()
	start := time.Now()
	resp, err := api.Im.Message.Create(ctx, req)
	res.ElapsedMs = time.Since(start).Milliseconds()
	if err != nil {
		return res, fmt.Errorf("im.create: %w", err)
	}
	res.Code = resp.Code
	res.Msg = resp.Msg
	res.OK = resp.Success()
	if resp.Data != nil && resp.Data.MessageId != nil {
		res.MessageID = *resp.Data.MessageId
	}
	if !res.OK {
		return res, fmt.Errorf("im.create code=%d msg=%s", resp.Code, resp.Msg)
	}
	return res, nil
}

// patchCardWith 用给定 REST client patch 一张已发出的交互卡
// （生产路径：思考中卡 → 最终卡；2.0 卡片同样走这条 patch 接口）。
func patchCardWith(ctx context.Context, api *lark.Client, messageID string, c map[string]any) (BotNotifyResult, error) {
	res := BotNotifyResult{}
	content, err := MarshalCard(c)
	if err != nil {
		return res, err
	}
	req := larkim.NewPatchMessageReqBuilder().
		MessageId(messageID).
		Body(larkim.NewPatchMessageReqBodyBuilder().Content(content).Build()).
		Build()
	start := time.Now()
	resp, err := api.Im.Message.Patch(ctx, req)
	res.ElapsedMs = time.Since(start).Milliseconds()
	if err != nil {
		return res, fmt.Errorf("im.patch: %w", err)
	}
	res.Code = resp.Code
	res.Msg = resp.Msg
	res.OK = resp.Success()
	if !res.OK {
		return res, fmt.Errorf("im.patch code=%d msg=%s", resp.Code, resp.Msg)
	}
	return res, nil
}

// SendCardOnce 通过 app bot 向指定群发一张**已渲染**的卡片（2.0 样张真发验证用）。
// 与 NotifyBotOnce 同通道（im:message:send_as_bot）；凭证缺失或 chat_id 为空时报错。
func SendCardOnce(ctx context.Context, appID, appSecret, chatID string, c map[string]any) (BotNotifyResult, error) {
	if strings.TrimSpace(appID) == "" || strings.TrimSpace(appSecret) == "" {
		return BotNotifyResult{}, fmt.Errorf("feishu: 缺应用凭证，无法发卡")
	}
	if strings.TrimSpace(chatID) == "" {
		return BotNotifyResult{}, fmt.Errorf("feishu: 缺 chat_id，无法发卡")
	}
	ctx, cancel := context.WithTimeout(ctx, botNotifyTimeout)
	defer cancel()
	return sendBotCardWith(ctx, newLarkClient(appID, appSecret), chatID, c)
}

// PatchCardOnce patch 一张已发出的卡片（思考中卡 → 最终卡的 2.0 更新路径）。
func PatchCardOnce(ctx context.Context, appID, appSecret, messageID string, c map[string]any) (BotNotifyResult, error) {
	if strings.TrimSpace(appID) == "" || strings.TrimSpace(appSecret) == "" {
		return BotNotifyResult{}, fmt.Errorf("feishu: 缺应用凭证，无法 patch 卡片")
	}
	if strings.TrimSpace(messageID) == "" {
		return BotNotifyResult{}, fmt.Errorf("feishu: 缺 message_id，无法 patch 卡片")
	}
	ctx, cancel := context.WithTimeout(ctx, botNotifyTimeout)
	defer cancel()
	return patchCardWith(ctx, newLarkClient(appID, appSecret), messageID, c)
}
