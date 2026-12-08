package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/Yorha9e/qaq-agent/internal/bench/gateexport"
	"github.com/Yorha9e/qaq-agent/internal/feedback"
)

// cmdExportGateMetrics exports an archived benchmark arm without rerunning the
// model. The output is deliberately create-only: a published result or report
// must never be silently replaced by a later export.
//
// The exported file IS the feedback-gate input: the gate metric fields live at
// the top level, so `qaq-gov feedback-gate` can read the file directly.
func cmdExportGateMetrics(args []string) error {
	fs := flag.NewFlagSet("export-gate-metrics", flag.ContinueOnError)
	var (
		resultsPath   = fs.String("results", "", "真实 benchmark 结果 JSONL（205 或 gov-bench-v2）")
		questionsPath = fs.String("questions", "", "题集 JSONL（期望动作/引用/current 真值来源）")
		familyDB      = fs.String("family-db", "", "可选家族映射 SQLite；空=严格 path/anchor 匹配")
		arm           = fs.String("arm", "", "实验臂标识，例如 baseline-modeA-run3")
		promptVersion = fs.String("prompt-version", "", "生成 prompt 版本，例如 gen-v2（bare-llm/naive-rag 臂写 none）")
		promptCheck   = fs.String("prompt-version-check", gateexport.PromptVersionCheckDisclose,
			"结果行 prompt_version 校验模式：strict（每行都必须有且一致）/ disclose（旧归档无该字段时接受并披露）")
		configPath  = fs.String("config", "", "当前配置 TOML；给出时由文件计算 config_hash（口径=current）")
		configHash  = fs.String("config-hash", "", "配置哈希；与 -config 同时给出时必须一致")
		out         = fs.String("out", "", "输出 JSON；已存在时拒绝覆盖")
		synthetic   = fs.Bool("synthetic", false, "标记为 synthetic 负对照")
		derivedFrom = fs.String("derived-from", "", "synthetic 的来源结果/metrics 路径")
		mutation    = fs.String("mutation", "", "synthetic 的变更说明")
	)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("export-gate-metrics: unexpected positional arguments: %s", strings.Join(fs.Args(), " "))
	}
	for name, value := range map[string]string{
		"results": *resultsPath, "questions": *questionsPath, "arm": *arm,
		"prompt-version": *promptVersion, "out": *out,
	} {
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("export-gate-metrics: -%s required", name)
		}
	}
	if strings.TrimSpace(*configPath) == "" && strings.TrimSpace(*configHash) == "" {
		return fmt.Errorf("export-gate-metrics: -config or -config-hash required")
	}
	if *synthetic && (strings.TrimSpace(*derivedFrom) == "" || strings.TrimSpace(*mutation) == "") {
		return fmt.Errorf("export-gate-metrics: -synthetic requires -derived-from and -mutation")
	}
	if err := ensureGateOutputDistinct(*out, *resultsPath, *questionsPath, *familyDB, *configPath); err != nil {
		return err
	}
	if _, err := os.Stat(*out); err == nil {
		return fmt.Errorf("export-gate-metrics: refusing to overwrite existing output %s", *out)
	} else if !os.IsNotExist(err) {
		return err
	}

	meta := gateexport.RunMeta{
		SourcePath: *resultsPath, PromptVersion: *promptVersion, ConfigHash: *configHash,
		ConfigPath: *configPath, PromptVersionCheck: *promptCheck,
		Synthetic: *synthetic, DerivedFrom: *derivedFrom, Mutation: *mutation, Arm: *arm,
	}
	report, err := gateexport.ExportFile(*resultsPath, *questionsPath, *familyDB, meta)
	if err != nil {
		return err
	}
	// The exported file IS the gate input: validate it against the strict gate
	// contract before it is written. A file the gate would reject must never
	// be published as a gate arm.
	if err := validateGateReport(report); err != nil {
		return err
	}
	if err := writeGateReportExclusive(*out, report); err != nil {
		return err
	}
	emit(report)
	return nil
}

// validateGateReport checks that the exported document is a valid gate input
// (explicit contract marker, every metric field present, questions > 0, sane
// counts) — the same contract the gate enforces when it reads the file.
func validateGateReport(report gateexport.Report) error {
	data, err := json.Marshal(report)
	if err != nil {
		return fmt.Errorf("export-gate-metrics: marshal report: %w", err)
	}
	if _, err := feedback.ParseGateMetrics(data); err != nil {
		return fmt.Errorf("export-gate-metrics: the exported file is not a valid gate input: %w", err)
	}
	return nil
}

func ensureGateOutputDistinct(out string, inputs ...string) error {
	outAbs, err := filepath.Abs(out)
	if err != nil {
		return err
	}
	for _, input := range inputs {
		if strings.TrimSpace(input) == "" {
			continue
		}
		inputAbs, err := filepath.Abs(input)
		if err != nil {
			return err
		}
		if filepath.Clean(outAbs) == filepath.Clean(inputAbs) {
			return fmt.Errorf("export-gate-metrics: -out must differ from input %s", input)
		}
	}
	return nil
}

func writeGateReportExclusive(path string, report gateexport.Report) (err error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		if os.IsExist(err) {
			return fmt.Errorf("export-gate-metrics: refusing to overwrite existing output %s", path)
		}
		return err
	}
	complete := false
	defer func() {
		_ = f.Close()
		if !complete {
			_ = os.Remove(path)
		}
	}()
	enc := json.NewEncoder(f)
	enc.SetIndent("", "  ")
	if err := enc.Encode(report); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	complete = true
	return nil
}
