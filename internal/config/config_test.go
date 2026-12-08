package config

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestBetaDefaultsAndFuseNamespaceGuard(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	base := `[llm]
base_url="http://llm"
model="m"
[embedding]
base_url="http://embed"
model="e"
dimension=8
`
	if err := os.WriteFile(path, []byte(base), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Beta.Enable || cfg.Beta.FuseV0 || cfg.Beta.FeedbackShadow || cfg.Beta.Namespace != "project:beta-gov" || cfg.Beta.SchemaVersion != "gov-v2" {
		t.Fatalf("beta defaults wrong: %+v", cfg.Beta)
	}

	bad := base + `[beta]
enable=true
fuse_v0=true
namespace="project:production"
schema_version="gov-v2"
`
	if err := os.WriteFile(path, []byte(bad), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil {
		t.Fatal("fuse must reject non-beta namespace")
	}
}

// TestQualificationModeDefaultsToLegacy 固化 §8 兼容决策与 §R8 作用域：
// bench runner 的资格门默认 legacy（冻结归档口径）；gov 探针默认 beta（与生产管道同口径）。
// 两个键都在 [bench] 段，**不**影响生产管道。
func TestQualificationModeDefaultsToLegacy(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	base := `[llm]
base_url="http://llm"
model="m"
[embedding]
base_url="http://embed"
model="e"
dimension=8
`
	if err := os.WriteFile(path, []byte(base), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Bench.QualificationMode != "legacy" {
		t.Fatalf("bench runner 资格门默认必须是 legacy（冻结面优先）：%q", cfg.Bench.QualificationMode)
	}
	if cfg.Bench.GovProbeQualificationMode != "beta" {
		t.Fatalf("gov 探针资格门默认必须是 beta（与生产管道同口径）：%q", cfg.Bench.GovProbeQualificationMode)
	}
	beta := base + `[bench]
qualification_mode="beta"
gov_probe_qualification_mode="legacy"
`
	if err := os.WriteFile(path, []byte(beta), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err = Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Bench.QualificationMode != "beta" || cfg.Bench.GovProbeQualificationMode != "legacy" {
		t.Fatalf("显式 [bench] 配置未生效：%+v", cfg.Bench)
	}
	bad := base + `[bench]
qualification_mode="weird"
`
	if err := os.WriteFile(path, []byte(bad), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil {
		t.Fatal("非法 qualification_mode 必须报错")
	}
}

// TestPromptGenVersionDefaultAndValidation 固化 gen-v2 缺省、gen-v3/gen-v4 显式启用与非法值 fail-closed。
func TestPromptGenVersionDefaultAndValidation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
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
	write("")
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Prompt.GenVersion != "gen-v2" {
		t.Fatalf("gen_version 缺省必须为 gen-v2，得 %q", cfg.Prompt.GenVersion)
	}
	for _, version := range []string{"gen-v2", "gen-v3", "gen-v4"} {
		write("[prompt]\ngen_version=\"" + version + "\"\n")
		cfg, err = Load(path)
		if err != nil {
			t.Fatalf("合法版本 %q 被拒绝: %v", version, err)
		}
		if cfg.Prompt.GenVersion != version {
			t.Fatalf("显式版本未生效: want %q got %q", version, cfg.Prompt.GenVersion)
		}
	}
	for _, version := range []string{"gen-v1", "gen-v5", "GEN-V3", " gen-v3 ", ""} {
		write("[prompt]\ngen_version=\"" + version + "\"\n")
		if _, err := Load(path); err == nil {
			t.Fatalf("非法 gen_version %q 必须 fail-closed", version)
		}
	}
}

// TestGenV4CandidateConfigMatchesSSEBase 锁定 G1 候选配置只改变 prompt 版本。
func TestGenV4CandidateConfigMatchesSSEBase(t *testing.T) {
	base, err := Load("../../config-step-128k-sse.toml")
	if err != nil {
		t.Fatalf("加载 SSE baseline 配置失败: %v", err)
	}
	candidate, err := Load("../../config-gen-v4-g1.toml")
	if err != nil {
		t.Fatalf("加载 gen-v4 候选配置失败: %v", err)
	}
	if candidate.Prompt.GenVersion != "gen-v4" {
		t.Fatalf("候选 gen_version: want gen-v4 got %q", candidate.Prompt.GenVersion)
	}
	base.Prompt.GenVersion = candidate.Prompt.GenVersion
	if !reflect.DeepEqual(base, candidate) {
		t.Fatalf("gen-v4 候选配置必须与 SSE baseline 仅差 [prompt].gen_version\n=== baseline ===\n%+v\n=== candidate ===\n%+v", base, candidate)
	}
}

// TestBetaSchemaVersionMustBeGovV2 固化 §R4：
// gov-v1 缺 trust.registration，加载会被显式降级 → 配置只允许 gov-v2。
func TestBetaSchemaVersionMustBeGovV2(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	base := `[llm]
base_url="http://llm"
model="m"
[embedding]
base_url="http://embed"
model="e"
dimension=8
[beta]
schema_version="gov-v1"
`
	if err := os.WriteFile(path, []byte(base), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil {
		t.Fatal("gov-v1 配置必须报错（要求 gov-v2）")
	}
	v2 := `[llm]
base_url="http://llm"
model="m"
[embedding]
base_url="http://embed"
model="e"
dimension=8
[beta]
schema_version="gov-v2"
`
	if err := os.WriteFile(path, []byte(v2), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Beta.SchemaVersion != "gov-v2" {
		t.Fatalf("schema_version 应为 gov-v2：%q", cfg.Beta.SchemaVersion)
	}
}

func TestCreditSelectionDefaultAndValidation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	base := `[llm]
base_url="http://llm"
model="m"
[embedding]
base_url="http://embed"
model="e"
dimension=8
`
	if err := os.WriteFile(path, []byte(base), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Credit.Selection != CreditSelectionFuseDesc {
		t.Fatalf("selection default=%q want %q", cfg.Credit.Selection, CreditSelectionFuseDesc)
	}
	for _, strategy := range []string{CreditSelectionFuseDesc, CreditSelectionDocumentDiverse} {
		if err := os.WriteFile(path, []byte(base+"[credit]\nselection=\""+strategy+"\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg, err = Load(path)
		if err != nil {
			t.Fatalf("valid selection %q rejected: %v", strategy, err)
		}
		if cfg.Credit.Selection != strategy {
			t.Fatalf("selection=%q want %q", cfg.Credit.Selection, strategy)
		}
	}
	if err := os.WriteFile(path, []byte(base+"[credit]\nselection=\"random\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil {
		t.Fatal("invalid selection must fail closed")
	}
}

func TestRecallBudgetProbeConfigsMatchSSEBase(t *testing.T) {
	base, err := Load("../../config-step-128k-sse.toml")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path     string
		strategy string
	}{
		{"../../config-recall-budget-k12.toml", CreditSelectionFuseDesc},
		{"../../config-recall-budget-k12-diverse.toml", CreditSelectionDocumentDiverse},
	} {
		candidate, err := Load(tc.path)
		if err != nil {
			t.Fatalf("load %s: %v", tc.path, err)
		}
		if candidate.Retrieval.ContextBudget != 12 || candidate.Credit.ContextBudget != 12 || candidate.Credit.Selection != tc.strategy {
			t.Fatalf("candidate probe settings wrong: %s %+v", tc.path, candidate)
		}
		want := *base
		want.Retrieval.ContextBudget = 12
		want.Credit.ContextBudget = 12
		want.Credit.Selection = tc.strategy
		if !reflect.DeepEqual(want, *candidate) {
			t.Fatalf("candidate %s must differ from SSE base only by budget/selection", tc.path)
		}
	}
}
