package feishu

import (
	"encoding/json"
	"strings"
	"testing"
)

// F10：落证时请求体的 sign 必须被掩码（sign 由密钥派生，等同凭证）。
func TestMaskSignMasksSignField(t *testing.T) {
	body := `{"timestamp":"1795855098","sign":"TEST_SIGN_VALUE_PLACEHOLDER","msg_type":"interactive","card":{}}`
	masked := MaskSign(body)
	if strings.Contains(masked, "TEST_SIGN_VALUE_PLACEHOLDER") {
		t.Errorf("sign 未被掩码: %s", masked)
	}
	if !strings.Contains(masked, `"sign":"***"`) {
		t.Errorf("sign 应被替换为 ***: %s", masked)
	}
	// 其它字段保持
	var m map[string]any
	if err := json.Unmarshal([]byte(masked), &m); err != nil {
		t.Fatalf("掩码后应为合法 JSON: %v", err)
	}
	if m["timestamp"] != "1795855098" || m["msg_type"] != "interactive" {
		t.Errorf("掩码不应改动其它字段: %v", m)
	}
}

// F2/F10：webhook URL 掩码（URL 即凭证片段）。
func TestMaskWebhookURL(t *testing.T) {
	if got := MaskWebhookURL("https://open.feishu.cn/open-apis/bot/v2/hook/abc"); got != "***" {
		t.Errorf("webhook URL 应掩码为 ***: %q", got)
	}
	if got := MaskWebhookURL(""); got != "" {
		t.Errorf("空 URL 应保持空: %q", got)
	}
}
