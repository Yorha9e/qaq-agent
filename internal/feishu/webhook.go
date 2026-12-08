package feishu

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// webhookRequest 是飞书自定义机器人 webhook 请求体（契约 §1）。
// 签名版带 timestamp/sign；msg_type=interactive 时 card 为卡片 JSON。
type webhookRequest struct {
	Timestamp string          `json:"timestamp,omitempty"`
	Sign      string          `json:"sign,omitempty"`
	MsgType   string          `json:"msg_type"`
	Card      json.RawMessage `json:"card,omitempty"`
}

// WebhookResult 记录一次 webhook 发送的结果（留证；绝不含 secret/sign 明文）。
type WebhookResult struct {
	OK         bool   `json:"ok"`
	StatusCode int    `json:"status_code"`
	Code       int    `json:"code"`   // 飞书业务码（0=成功）
	Msg        string `json:"msg"`    // 飞书返回信息
	Signed     bool   `json:"signed"` // 本次是否签名
	ElapsedMs  int64  `json:"elapsed_ms"`
	// RequestBody 是**已掩码**的请求体（sign → ***）：sign 由签名密钥派生，
	// 等同凭证，不随日志/证据外传（F10）。
	RequestBody string `json:"request_body"`
}

// MaskSign 把请求体中的 sign 字段掩码为 ***（sign 由签名密钥派生，等同凭证）。
// 解析失败时原样返回（不因掩码失败而丢证据）。
func MaskSign(body string) string {
	var m map[string]any
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		return body
	}
	if _, ok := m["sign"]; ok {
		m["sign"] = "***"
	}
	b, err := json.Marshal(m)
	if err != nil {
		return body
	}
	return string(b)
}

// MaskWebhookURL 把 webhook URL 掩码（URL 本身即凭证片段，不进日志/证据）。
func MaskWebhookURL(u string) string {
	if strings.TrimSpace(u) == "" {
		return ""
	}
	return "***"
}

// Notifier 通过自定义机器人 webhook 发送通知卡（带签名）。
type Notifier struct {
	url    string
	secret string
	http   *http.Client
}

// NewNotifier 建通知器。secret 为空则按未签名机器人发送（不产生 sign 字段）。
func NewNotifier(url, secret string) *Notifier {
	return &Notifier{
		url:    url,
		secret: secret,
		http:   &http.Client{Timeout: 15 * time.Second},
	}
}

// SendCard 发送一张交互卡片到 webhook（msg_type=interactive）。
func (n *Notifier) SendCard(ctx context.Context, c map[string]any) (*WebhookResult, error) {
	cardJSON, err := json.Marshal(c)
	if err != nil {
		return nil, fmt.Errorf("webhook: 序列化卡片: %w", err)
	}
	return n.send(ctx, "interactive", cardJSON)
}

// send 组装签名请求体并 POST。
func (n *Notifier) send(ctx context.Context, msgType string, payload json.RawMessage) (*WebhookResult, error) {
	if n.url == "" {
		return nil, fmt.Errorf("webhook: 未配置 URL")
	}
	req := webhookRequest{MsgType: msgType, Card: payload}
	signed := n.secret != ""
	if signed {
		ts := time.Now().Unix()
		req.Timestamp = strconv.FormatInt(ts, 10)
		req.Sign = WebhookSign(ts, n.secret)
	}
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("webhook: 序列化请求: %w", err)
	}

	start := time.Now()
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, n.url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := n.http.Do(httpReq)
	elapsed := time.Since(start).Milliseconds()
	if err != nil {
		return &WebhookResult{OK: false, Signed: signed, ElapsedMs: elapsed}, fmt.Errorf("webhook: 发送失败: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	var out struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data any    `json:"data"`
	}
	buf := new(bytes.Buffer)
	_, _ = buf.ReadFrom(resp.Body)
	_ = json.Unmarshal(buf.Bytes(), &out)

	res := &WebhookResult{
		OK:          resp.StatusCode == http.StatusOK && out.Code == 0,
		StatusCode:  resp.StatusCode,
		Code:        out.Code,
		Msg:         out.Msg,
		Signed:      signed,
		ElapsedMs:   elapsed,
		RequestBody: MaskSign(string(body)), // 落证用掩码版（sign 不外传）
	}
	if !res.OK {
		return res, fmt.Errorf("webhook: 飞书返回 code=%d msg=%s (http %d)", out.Code, out.Msg, resp.StatusCode)
	}
	return res, nil
}
