// Package feishu 实现 QAQ 的飞书 adapter（BUILD-CONTRACT-FEISHU）：
// 长连接（WebSocket）双向问答面 + 卡片交互回调面 + webhook 通知面，复用既有
// internal/pipeline 轮次编排。凭证/签名密钥一律从 config 的 [feishu] 段读取
// （支持环境变量覆盖），绝不入代码常量、绝不进日志输出。
package feishu

import (
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"
)

// Settings 是 config.toml [feishu] 段的飞书专属扩展。
// 与 internal/config.Config.Feishu（仅含 mode）解耦：本包自行解码同一份
// config.toml 的 [feishu] 表，从而不改动既有 internal/config 包即可获得
// webhook / chat_bindings / notify 等扩展键（BurntSushi 对未知键默认忽略，
// 故 internal/config.Load 仍能正常解析含这些新键的 config.toml）。
type Settings struct {
	Mode string `toml:"mode"`

	// 自建应用凭证（亦可用环境变量 QAQ_FEISHU_APP_ID / QAQ_FEISHU_APP_SECRET 覆盖）。
	AppID     string `toml:"QAQ_FEISHU_APP_ID"`
	AppSecret string `toml:"QAQ_FEISHU_APP_SECRET"`

	// webhook 通知面（自定义机器人）。签名密钥同样不入仓，可用环境变量覆盖。
	//
	// 契约修订（2026-11-28）：原自定义机器人 webhook **已注销**，通知面统一走
	// **app bot 发群**（im:message:send_as_bot）。webhook 通道降级为**显式开关**，
	// 默认关闭：webhook_enabled=false（且需 webhook_url 非空）才启用。
	WebhookURL     string `toml:"webhook_url"`
	WebhookSecret  string `toml:"webhook_secret"`
	WebhookEnabled bool   `toml:"webhook_enabled"`

	// 群→项目域绑定（chat_id → project_id）。首见未绑定 chat_id 记日志待绑定。
	ChatBindings map[string]string `toml:"chat_bindings"`

	// Notify 通知面总开关（回归/知识更新/GAP 广播）。**真实生效**：
	// 关闭时任何通知通道（app bot / webhook）都不发送。
	Notify bool `toml:"notify"`

	// pipeline 连接面（缺省回落到 config 的 [server] / [storage]）。
	ServerURL   string `toml:"server"`
	Token       string `toml:"token"`
	TraceDir    string `toml:"trace_dir"`
	ThreadsPath string `toml:"threads_path"`

	// 卡片标题前缀（可空）。
	CardTitle string `toml:"card_title"`
}

// LoadSettings 从 config.toml 解码 [feishu] 段并应用环境变量覆盖。
func LoadSettings(configPath string) (*Settings, error) {
	var wrap struct {
		Feishu Settings `toml:"feishu"`
	}
	if _, err := toml.DecodeFile(configPath, &wrap); err != nil {
		return nil, fmt.Errorf("feishu: decode %s: %w", configPath, err)
	}
	s := wrap.Feishu
	if s.ChatBindings == nil {
		s.ChatBindings = map[string]string{}
	}
	s.applyEnv()
	return &s, nil
}

// applyEnv 环境变量覆盖（敏感项优先走环境变量；空则保留文件值）。
func (s *Settings) applyEnv() {
	if v := os.Getenv("QAQ_FEISHU_APP_ID"); v != "" {
		s.AppID = v
	}
	if v := os.Getenv("QAQ_FEISHU_APP_SECRET"); v != "" {
		s.AppSecret = v
	}
	if v := os.Getenv("QAQ_FEISHU_WEBHOOK_URL"); v != "" {
		s.WebhookURL = v
	}
	if v := os.Getenv("QAQ_FEISHU_WEBHOOK_SECRET"); v != "" {
		s.WebhookSecret = v
	}
}

// Validate 基本校验（缺凭证/连接面时报错，错误信息不回显任何密钥值）。
func (s *Settings) Validate() error {
	if strings.TrimSpace(s.AppID) == "" || strings.TrimSpace(s.AppSecret) == "" {
		return fmt.Errorf("feishu: 缺少应用凭证（[feishu] QAQ_FEISHU_APP_ID/QAQ_FEISHU_APP_SECRET 或同名环境变量）")
	}
	return nil
}

// HasWebhook 是否**启用** webhook 通道：需开关打开（webhook_enabled，默认 false）
// 且配置了 webhook URL。契约修订后 webhook 已注销，默认关闭。
func (s *Settings) HasWebhook() bool {
	return s.WebhookEnabled && strings.TrimSpace(s.WebhookURL) != ""
}

// WebhookURLSet 是否配置了 webhook URL（**不代表启用**；仅用于可安全打印的配置摘要）。
func (s *Settings) WebhookURLSet() bool { return strings.TrimSpace(s.WebhookURL) != "" }

// NotifyEnabled 通知面总开关是否打开（[feishu].notify）。
func (s *Settings) NotifyEnabled() bool { return s.Notify }

// NotifyTargets 通知目标群（chat_id 列表）——取自 [feishu].chat_bindings 的键，
// 即「群即项目域」的绑定群；字典序保证确定性（多群时按序逐个发送）。
func (s *Settings) NotifyTargets() []string {
	out := make([]string, 0, len(s.ChatBindings))
	for chatID, project := range s.ChatBindings {
		if strings.TrimSpace(chatID) == "" || strings.TrimSpace(project) == "" {
			continue
		}
		out = append(out, chatID)
	}
	sort.Strings(out)
	return out
}

// Signed 是否启用 webhook 签名（配置了密钥才签名；否则按未签名机器人发送）。
func (s *Settings) Signed() bool { return strings.TrimSpace(s.WebhookSecret) != "" }

// Redacted 返回可安全打印的配置摘要（绝不含任何 secret 明文）。
//
// F2：webhook URL **只报是否已配置**（webhook_url_set 布尔），不再回显 URL 本身
// （URL 即凭证片段，回显会随日志/证据外泄）。
func (s *Settings) Redacted() map[string]any {
	return map[string]any{
		"mode":            s.Mode,
		"app_id":          maskID(s.AppID),
		"app_secret_set":  strings.TrimSpace(s.AppSecret) != "",
		"webhook_url_set": s.WebhookURLSet(),
		"webhook_enabled": s.WebhookEnabled,
		"webhook_signed":  s.Signed(),
		"notify":          s.Notify,
		"chat_bindings":   len(s.ChatBindings),
	}
}

// maskID 遮蔽 ID 中部（app_id 非密钥，可留首尾以便排查；secret 不走此函数）。
func maskID(id string) string {
	id = strings.TrimSpace(id)
	if len(id) <= 8 {
		return "****"
	}
	return id[:6] + "****" + id[len(id)-2:]
}
