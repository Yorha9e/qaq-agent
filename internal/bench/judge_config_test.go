package bench

import (
	"testing"

	"github.com/Yorha9e/qaq-agent/internal/config"
)

func TestNewJudgeFromConfigUsesUnifiedLLMParameters(t *testing.T) {
	cfg := config.LLMConfig{
		BaseURL: "http://llm", Model: "judge-model", MaxTokens: 8192, MaxOutputTokens: 131072,
		ReasoningEffort: "max", ContextWindow: 1000000, Temperature: 0.7,
	}
	judge := NewJudgeFromConfig(cfg)
	if judge.model != cfg.Model {
		t.Fatalf("judge model = %q, want %q", judge.model, cfg.Model)
	}
	if judge.client.MaxTokens != 131072 || judge.client.MaxOutputTokens != 131072 ||
		judge.client.ReasoningEffort != "max" || judge.client.ContextWindow != 1000000 {
		t.Fatalf("judge client config = %+v", judge.client)
	}
	if judge.client.Temperature != JudgeTemperature {
		t.Fatalf("judge temperature = %v, want %v", judge.client.Temperature, JudgeTemperature)
	}
}

func TestNewJudgeV3FromConfigUsesUnifiedLLMParameters(t *testing.T) {
	cfg := config.LLMConfig{
		BaseURL: "http://llm", Model: "judge-model", MaxTokens: 8192, MaxOutputTokens: 131072,
		ReasoningEffort: "max", ContextWindow: 1000000, Temperature: 0.7,
	}
	judge := NewJudgeV3FromConfig(cfg, 1234)
	if judge.model != cfg.Model || judge.evidenceCharLimit != 1234 {
		t.Fatalf("judge-v3 metadata = model %q, limit %d", judge.model, judge.evidenceCharLimit)
	}
	if judge.client.MaxTokens != 131072 || judge.client.MaxOutputTokens != 131072 ||
		judge.client.ReasoningEffort != "max" || judge.client.ContextWindow != 1000000 {
		t.Fatalf("judge-v3 client config = %+v", judge.client)
	}
	if judge.client.Temperature != JudgeTemperatureV3 {
		t.Fatalf("judge-v3 temperature = %v, want %v", judge.client.Temperature, JudgeTemperatureV3)
	}
}
