package feishu

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTempConfig(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadSettingsParsesFeishuSection(t *testing.T) {
	path := writeTempConfig(t, `
[feishu]
mode = "longconn"
QAQ_FEISHU_APP_ID = "cli_test0001"
QAQ_FEISHU_APP_SECRET = "s3cr3t-value-xyz"
webhook_url = "https://example/hook/abc"
webhook_secret = "wh-secret"
notify = true
chat_bindings = { oc_a = "proj-alpha", oc_b = "proj-beta" }
server = "http://127.0.0.1:8096"
token = "bench-token"
`)
	s, err := LoadSettings(path)
	if err != nil {
		t.Fatal(err)
	}
	if s.Mode != "longconn" {
		t.Errorf("mode 解析错: %q", s.Mode)
	}
	if s.AppID != "cli_test0001" || s.AppSecret != "s3cr3t-value-xyz" {
		t.Errorf("凭证解析错")
	}
	if s.WebhookURL != "https://example/hook/abc" || !s.Signed() {
		t.Errorf("webhook 解析错")
	}
	if !s.Notify {
		t.Errorf("notify 应为 true")
	}
	if len(s.ChatBindings) != 2 || s.ChatBindings["oc_a"] != "proj-alpha" {
		t.Errorf("chat_bindings 解析错: %v", s.ChatBindings)
	}
	if s.ServerURL != "http://127.0.0.1:8096" || s.Token != "bench-token" {
		t.Errorf("连接面解析错")
	}
	if err := s.Validate(); err != nil {
		t.Errorf("完整配置应通过校验: %v", err)
	}
}

func TestSettingsEnvOverride(t *testing.T) {
	path := writeTempConfig(t, `
[feishu]
QAQ_FEISHU_APP_ID = "cli_file"
QAQ_FEISHU_APP_SECRET = "file-secret"
webhook_secret = "file-wh"
`)
	t.Setenv("QAQ_FEISHU_APP_SECRET", "env-secret")
	t.Setenv("QAQ_FEISHU_WEBHOOK_SECRET", "env-wh")
	s, err := LoadSettings(path)
	if err != nil {
		t.Fatal(err)
	}
	if s.AppSecret != "env-secret" {
		t.Errorf("环境变量应覆盖 app_secret")
	}
	if s.WebhookSecret != "env-wh" {
		t.Errorf("环境变量应覆盖 webhook_secret")
	}
	if s.AppID != "cli_file" {
		t.Errorf("未设环境变量的字段应保留文件值")
	}
}

func TestSettingsRedactedNoSecretLeak(t *testing.T) {
	path := writeTempConfig(t, `
[feishu]
QAQ_FEISHU_APP_ID = "cli_abcdef123456"
QAQ_FEISHU_APP_SECRET = "topsecretvalue"
webhook_secret = "wh-topsecret"
`)
	s, _ := LoadSettings(path)
	r := s.Redacted()
	blob, _ := json.Marshal(r)
	for _, secret := range []string{"topsecretvalue", "wh-topsecret"} {
		if strings.Contains(string(blob), secret) {
			t.Errorf("Redacted() 泄漏了 secret: %s", secret)
		}
	}
}

func TestSettingsValidateMissingCreds(t *testing.T) {
	path := writeTempConfig(t, "[feishu]\nmode=\"longconn\"\n")
	s, _ := LoadSettings(path)
	if err := s.Validate(); err == nil {
		t.Errorf("缺凭证应校验失败")
	}
}

// F1：webhook 通道默认关闭（契约修订：webhook 已注销，降级为开关）。
func TestHasWebhookRequiresEnabledSwitch(t *testing.T) {
	cases := []struct {
		name    string
		enabled bool
		url     string
		want    bool
	}{
		{"默认关闭（有 URL 也不启用）", false, "https://example/hook/abc", false},
		{"开关开但无 URL", true, "", false},
		{"开关开且有 URL", true, "https://example/hook/abc", true},
		{"开关关且无 URL", false, "", false},
	}
	for _, c := range cases {
		s := &Settings{WebhookEnabled: c.enabled, WebhookURL: c.url}
		if got := s.HasWebhook(); got != c.want {
			t.Errorf("%s: HasWebhook()=%v want %v", c.name, got, c.want)
		}
	}
}

// F2：Redacted() 不得回显 webhook URL（URL 即凭证片段），只报是否已配置。
func TestSettingsRedactedMasksWebhookURL(t *testing.T) {
	const hookURL = "https://open.feishu.cn/open-apis/bot/v2/hook/secret-id-1234"
	path := writeTempConfig(t, `
[feishu]
QAQ_FEISHU_APP_ID = "cli_abcdef123456"
QAQ_FEISHU_APP_SECRET = "topsecretvalue"
webhook_url = "`+hookURL+`"
webhook_enabled = true
`)
	s, err := LoadSettings(path)
	if err != nil {
		t.Fatal(err)
	}
	r := s.Redacted()
	blob, _ := json.Marshal(r)
	if strings.Contains(string(blob), "secret-id-1234") || strings.Contains(string(blob), hookURL) {
		t.Errorf("Redacted() 泄漏了 webhook URL: %s", blob)
	}
	if _, ok := r["webhook_url"]; ok {
		t.Errorf("Redacted() 不应含 webhook_url 键（只允许 webhook_url_set 布尔）")
	}
	set, ok := r["webhook_url_set"].(bool)
	if !ok || !set {
		t.Errorf("Redacted() 应含 webhook_url_set=true，实际 %v", r["webhook_url_set"])
	}
	if en, ok := r["webhook_enabled"].(bool); !ok || !en {
		t.Errorf("Redacted() 应含 webhook_enabled=true，实际 %v", r["webhook_enabled"])
	}
}

// F1：通知目标群取自 chat_bindings（字典序，确定性）。
func TestNotifyTargetsFromChatBindings(t *testing.T) {
	path := writeTempConfig(t, `
[feishu]
QAQ_FEISHU_APP_ID = "cli_test"
QAQ_FEISHU_APP_SECRET = "s"
chat_bindings = { oc_b = "proj-beta", oc_a = "proj-alpha" }
`)
	s, err := LoadSettings(path)
	if err != nil {
		t.Fatal(err)
	}
	got := s.NotifyTargets()
	if len(got) != 2 || got[0] != "oc_a" || got[1] != "oc_b" {
		t.Errorf("通知目标群应取自 chat_bindings 且字典序: %v", got)
	}
	empty := &Settings{ChatBindings: map[string]string{}}
	if len(empty.NotifyTargets()) != 0 {
		t.Errorf("无绑定时不应有通知目标群")
	}
}

// F3：config 文件里的敏感值为空时，从环境变量取（loader fallback）。
func TestSettingsEnvFallbackWhenFileValueEmpty(t *testing.T) {
	path := writeTempConfig(t, `
[feishu]
QAQ_FEISHU_APP_ID = "cli_file"
QAQ_FEISHU_APP_SECRET = ""
`)
	t.Setenv("QAQ_FEISHU_APP_SECRET", "env-only-secret")
	s, err := LoadSettings(path)
	if err != nil {
		t.Fatal(err)
	}
	if s.AppSecret != "env-only-secret" {
		t.Errorf("文件值为空时应回落到环境变量, got %q", s.AppSecret)
	}
	if err := s.Validate(); err != nil {
		t.Errorf("env 提供凭证时应通过校验: %v", err)
	}
	// 既无文件值也无 env 时应校验失败（见 TestSettingsValidateMissingCreds）
}
