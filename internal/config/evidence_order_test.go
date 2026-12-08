package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Yorha9e/qaq-agent/internal/prompt"
)

func TestPromptEvidenceOrderDefaultAndValidation(t *testing.T) {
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
	for _, extra := range []string{"", "[prompt]\nevidence_order=\"\"\n"} {
		write(extra)
		cfg, err := Load(path)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Prompt.EvidenceOrder != prompt.EvidenceOrderFuseDesc {
			t.Fatalf("evidence_order 缺省/空值必须为 fuse_desc, got %q", cfg.Prompt.EvidenceOrder)
		}
	}
	for _, order := range []string{prompt.EvidenceOrderFuseDesc, prompt.EvidenceOrderStatusGrouped, prompt.EvidenceOrderDomainGrouped} {
		write("[prompt]\nevidence_order=\"" + order + "\"\n")
		cfg, err := Load(path)
		if err != nil {
			t.Fatalf("合法 evidence_order %q 被拒绝: %v", order, err)
		}
		if cfg.Prompt.EvidenceOrder != order {
			t.Fatalf("显式 evidence_order 未生效: want %q got %q", order, cfg.Prompt.EvidenceOrder)
		}
	}
	for _, order := range []string{"conflict_adjacent", "FUSE_DESC", " fuse_desc "} {
		write("[prompt]\nevidence_order=\"" + order + "\"\n")
		if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "evidence_order") {
			t.Fatalf("非法 evidence_order %q 必须 fail-closed, got err=%v", order, err)
		}
	}
}

func TestG2CandidateConfigsMatchSSEBase(t *testing.T) {
	base, err := Load("../../config-step-128k-sse.toml")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path  string
		order string
	}{
		{path: "../../config-g2-status-grouped.toml", order: prompt.EvidenceOrderStatusGrouped},
		{path: "../../config-g2-domain-grouped.toml", order: prompt.EvidenceOrderDomainGrouped},
	} {
		candidate, err := Load(tc.path)
		if err != nil {
			t.Fatalf("加载 %s 失败: %v", tc.path, err)
		}
		if candidate.Prompt.GenVersion != prompt.VersionGen || candidate.Prompt.EvidenceOrder != tc.order {
			t.Fatalf("%s prompt 配置错误: %+v", tc.path, candidate.Prompt)
		}
		base.Prompt.GenVersion = candidate.Prompt.GenVersion
		base.Prompt.EvidenceOrder = candidate.Prompt.EvidenceOrder
		if !reflect.DeepEqual(base, candidate) {
			t.Fatalf("%s 必须与 SSE baseline 仅差 [prompt].evidence_order", tc.path)
		}
	}
}
