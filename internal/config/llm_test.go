package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func loadLLMConfigForTest(t *testing.T, extra string) *Config {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	text := `[llm]
base_url = "http://llm"
model = "m"
` + extra + `[embedding]
base_url = "http://embed"
model = "e"
dimension = 8
`
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestLLMConfigDefaultsAndExplicitValues(t *testing.T) {
	tests := []struct {
		name               string
		extra              string
		maxTokens          int
		maxOutputTokens    int
		reasoningEffort    string
		contextWindow      int
		effectiveMaxTokens int
	}{
		{
			name: "defaults", maxTokens: DefaultLLMMaxTokens, maxOutputTokens: DefaultLLMMaxTokens,
			reasoningEffort: DefaultLLMReasoningEffort, contextWindow: DefaultLLMContextWindow,
			effectiveMaxTokens: DefaultLLMMaxTokens,
		},
		{
			name: "legacy max_tokens alias", extra: "max_tokens = 64000\n",
			maxTokens: 64000, maxOutputTokens: 64000, reasoningEffort: DefaultLLMReasoningEffort,
			contextWindow: DefaultLLMContextWindow, effectiveMaxTokens: 64000,
		},
		{
			name:      "preferred max_output_tokens and explicit optional fields",
			extra:     "max_tokens = 64000\nmax_output_tokens = 131072\nreasoning_effort = \"high\"\ncontext_window = 2048\n",
			maxTokens: 64000, maxOutputTokens: 131072, reasoningEffort: "high",
			contextWindow: 2048, effectiveMaxTokens: 131072,
		},
		{
			name: "max_output_tokens only", extra: "max_output_tokens = 32000\n",
			maxTokens: DefaultLLMMaxTokens, maxOutputTokens: 32000, reasoningEffort: DefaultLLMReasoningEffort,
			contextWindow: DefaultLLMContextWindow, effectiveMaxTokens: 32000,
		},
		{
			name:      "nonpositive values use defaults",
			extra:     "max_tokens = 0\nmax_output_tokens = -1\nreasoning_effort = \"   \"\ncontext_window = 0\n",
			maxTokens: DefaultLLMMaxTokens, maxOutputTokens: DefaultLLMMaxTokens,
			reasoningEffort: DefaultLLMReasoningEffort, contextWindow: DefaultLLMContextWindow,
			effectiveMaxTokens: DefaultLLMMaxTokens,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := loadLLMConfigForTest(t, tc.extra)
			if cfg.LLM.MaxTokens != tc.maxTokens || cfg.LLM.MaxOutputTokens != tc.maxOutputTokens ||
				cfg.LLM.ReasoningEffort != tc.reasoningEffort || cfg.LLM.ContextWindow != tc.contextWindow {
				t.Fatalf("llm config = %+v", cfg.LLM)
			}
			if got := cfg.LLM.EffectiveMaxTokens(); got != tc.effectiveMaxTokens {
				t.Fatalf("EffectiveMaxTokens() = %d, want %d", got, tc.effectiveMaxTokens)
			}
		})
	}
}

func TestLLMConfigValidationRejectsInvalidResolvedValues(t *testing.T) {
	base := loadLLMConfigForTest(t, "")
	tests := []struct {
		name   string
		mutate func(*LLMConfig)
		want   string
	}{
		{name: "max_tokens zero", mutate: func(c *LLMConfig) { c.MaxTokens = 0 }, want: "max_tokens"},
		{name: "max_tokens negative", mutate: func(c *LLMConfig) { c.MaxTokens = -1 }, want: "max_tokens"},
		{name: "max_output_tokens zero", mutate: func(c *LLMConfig) { c.MaxOutputTokens = 0 }, want: "max_output_tokens"},
		{name: "max_output_tokens negative", mutate: func(c *LLMConfig) { c.MaxOutputTokens = -1 }, want: "max_output_tokens"},
		{name: "context_window zero", mutate: func(c *LLMConfig) { c.ContextWindow = 0 }, want: "context_window"},
		{name: "context_window negative", mutate: func(c *LLMConfig) { c.ContextWindow = -1 }, want: "context_window"},
		{name: "reasoning_effort empty", mutate: func(c *LLMConfig) { c.ReasoningEffort = "" }, want: "reasoning_effort"},
		{name: "reasoning_effort whitespace", mutate: func(c *LLMConfig) { c.ReasoningEffort = " \t" }, want: "reasoning_effort"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := *base
			tc.mutate(&cfg.LLM)
			err := cfg.validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("validate() error = %v, want field %q", err, tc.want)
			}
		})
	}
}

func TestEffectiveMaxTokensPriority(t *testing.T) {
	tests := []struct {
		name string
		cfg  LLMConfig
		want int
	}{
		{name: "max output wins", cfg: LLMConfig{MaxTokens: 8192, MaxOutputTokens: 131072}, want: 131072},
		{name: "legacy alias fallback", cfg: LLMConfig{MaxTokens: 64000}, want: 64000},
		{name: "default fallback", cfg: LLMConfig{}, want: DefaultLLMMaxTokens},
		{name: "nonpositive values fall back", cfg: LLMConfig{MaxTokens: -1, MaxOutputTokens: 0}, want: DefaultLLMMaxTokens},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.cfg.EffectiveMaxTokens(); got != tc.want {
				t.Fatalf("EffectiveMaxTokens() = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestActiveConfigsUseUnifiedLLMParameters(t *testing.T) {
	paths := []string{
		"../../config.toml",
		"../../config-bench.toml",
		"../../config.example.toml",
		"../../config-step-128k-sse.toml",
		"../../config-step-128k-sse-judge-v3.toml",
	}
	for _, path := range paths {
		t.Run(path, func(t *testing.T) {
			cfg, err := Load(path)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.LLM.MaxOutputTokens != DefaultLLMMaxTokens || cfg.LLM.ReasoningEffort != DefaultLLMReasoningEffort ||
				cfg.LLM.ContextWindow != DefaultLLMContextWindow || cfg.LLM.EffectiveMaxTokens() != DefaultLLMMaxTokens {
				t.Fatalf("unified llm config not active in %s: %+v", path, cfg.LLM)
			}
		})
	}
}
