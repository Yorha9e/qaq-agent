package feishu

import (
	"testing"

	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
)

func strp(s string) *string { return &s }

func TestExtractTextStripsMentions(t *testing.T) {
	mentions := []*larkim.MentionEvent{
		{Key: strp("@_user_1"), MentionedType: strp("bot"), Name: strp("QAQBot")},
	}
	got := extractText(`{"text":"@_user_1 报销截止后还能提交吗？"}`, mentions)
	if got != "报销截止后还能提交吗？" {
		t.Errorf("应剥离 @bot 占位符, got %q", got)
	}
}

func TestExtractTextRegexFallback(t *testing.T) {
	// 无 mentions 映射时，正则兜底剥离 @_user_N
	got := extractText(`{"text":"@_user_2 hello world"}`, nil)
	if got != "hello world" {
		t.Errorf("正则应兜底剥离占位符, got %q", got)
	}
}

func TestExtractTextInvalidJSON(t *testing.T) {
	if got := extractText("not-json", nil); got != "" {
		t.Errorf("非法 JSON 应返回空, got %q", got)
	}
}

func TestBotMentioned(t *testing.T) {
	if botMentioned(nil) {
		t.Errorf("无提及不应判定 @bot")
	}
	if botMentioned([]*larkim.MentionEvent{{MentionedType: strp("user")}}) {
		t.Errorf("仅 @用户 不应判定 @bot")
	}
	if !botMentioned([]*larkim.MentionEvent{{MentionedType: strp("bot")}}) {
		t.Errorf("应识别 @bot")
	}
}

func TestThreadKey(t *testing.T) {
	if got := ThreadKey("oc_chat", ""); got != "feishu:oc_chat" {
		t.Errorf("无 thread 键错: %q", got)
	}
	if got := ThreadKey("oc_chat", "th_1"); got != "feishu:oc_chat:th_1" {
		t.Errorf("带 thread 键错: %q", got)
	}
}
