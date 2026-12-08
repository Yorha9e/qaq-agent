package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Yorha9e/qaq-agent/internal/prompt"
)

func TestPromptL4FormatDefaultAndValidation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	base := `[llm]
base_url="http://llm"
model="m"
[embedding]
base_url="http://embed"
model="e"
dimension=8
`
	write := func(extra string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(base+extra), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, extra := range []string{"", "[prompt]\nl4_format=\"\"\n"} {
		write(extra)
		cfg, err := Load(path)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Prompt.L4Format != prompt.L4FormatBaseline {
			t.Fatalf("l4_format 缺省/空值必须为 baseline, got %q", cfg.Prompt.L4Format)
		}
	}
	for _, format := range []string{prompt.L4FormatBaseline, prompt.L4FormatMetaHeader, prompt.L4FormatMetaRole} {
		write("[prompt]\nl4_format=\"" + format + "\"\n")
		cfg, err := Load(path)
		if err != nil {
			t.Fatalf("合法 l4_format %q 被拒绝: %v", format, err)
		}
		if cfg.Prompt.L4Format != format {
			t.Fatalf("显式 l4_format 未生效: want %q got %q", format, cfg.Prompt.L4Format)
		}
	}
	for _, format := range []string{"meta", "META_HEADER", " meta_header ", "none"} {
		write("[prompt]\nl4_format=\"" + format + "\"\n")
		if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "l4_format") {
			t.Fatalf("非法 l4_format %q 必须 fail-closed, got err=%v", format, err)
		}
	}
}

func TestGenMetaCandidateConfigsMatchSSEBase(t *testing.T) {
	base, err := Load("../../config-step-128k-sse.toml")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path   string
		format string
	}{
		{path: "../../config-gen-meta-header.toml", format: prompt.L4FormatMetaHeader},
		{path: "../../config-gen-meta-role.toml", format: prompt.L4FormatMetaRole},
	} {
		candidate, err := Load(tc.path)
		if err != nil {
			t.Fatalf("加载 %s 失败: %v", tc.path, err)
		}
		if candidate.Prompt.GenVersion != prompt.VersionGen || candidate.Prompt.L4Format != tc.format {
			t.Fatalf("%s prompt 配置错误: %+v", tc.path, candidate.Prompt)
		}
		want := *base
		want.Prompt.L4Format = tc.format
		if !reflect.DeepEqual(want, *candidate) {
			t.Fatalf("%s 必须与 SSE baseline 仅差 [prompt].l4_format", tc.path)
		}
	}
}
