package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	fb "github.com/Yorha9e/qaq-agent/internal/feedback"
)

// Default paths of the feedback scenario benchmark.
//
// The defaults point at the CURRENT scenario set (v3) and at a NEW output
// directory: the published v1 (`scenarios/`) and v2 (`scenarios-v2/`) results
// are never overwritten by a default run.
const (
	// FeedbackBenchDefaultScenarios is the default fb-bench-v1 scenario set.
	FeedbackBenchDefaultScenarios = "bench-supplement/feedback-scenarios/scenarios-v3.jsonl"
	// FeedbackBenchDefaultOut is the default JSON report path (v3 directory).
	FeedbackBenchDefaultOut = "bench-results/feedback-shadow-regression/scenarios-v3/feedback-bench.json"
	// FeedbackBenchDefaultOutDir is the default artifact directory.
	FeedbackBenchDefaultOutDir = "bench-results/feedback-shadow-regression/scenarios-v3"
)

// Published feedback benchmark artifact directories (must never be overwritten
// by a default run).
var feedbackBenchPublishedDirs = []string{
	"bench-results/feedback-shadow-regression/scenarios",
	"bench-results/feedback-shadow-regression/scenarios-v2",
}

// cmdFeedbackBench runs the synthetic fb-bench-v1 scenarios entirely in
// memory. It does not open the runtime store, call an LLM, read question truth,
// or mutate retrieval entries/indexes.
func cmdFeedbackBench(args []string) error {
	fs := flag.NewFlagSet("feedback-bench", flag.ContinueOnError)
	scenariosPath := fs.String("scenarios", FeedbackBenchDefaultScenarios, "fb-bench-v1 scenario JSONL")
	out := fs.String("out", FeedbackBenchDefaultOut, "JSON report output")
	outMD := fs.String("out-md", "", "Markdown report output (default <out>.md)")
	generatedAt := fs.String("generated-at", "", "optional fixed RFC3339 timestamp for reproducible tests")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("feedback-bench: unexpected positional arguments: %s", strings.Join(fs.Args(), " "))
	}
	if strings.TrimSpace(*scenariosPath) == "" {
		return fmt.Errorf("feedback-bench: -scenarios required")
	}
	timestamp := strings.TrimSpace(*generatedAt)
	if timestamp == "" {
		timestamp = time.Now().UTC().Format(time.RFC3339Nano)
	} else if _, err := time.Parse(time.RFC3339Nano, timestamp); err != nil {
		return fmt.Errorf("feedback-bench: invalid -generated-at: %w", err)
	}

	scenarios, err := fb.LoadScenariosJSONL(*scenariosPath)
	if err != nil {
		return err
	}
	report := fb.RunScenarios(scenarios)
	report.GeneratedAt = timestamp
	jsonPath, mdPath := feedbackOutputPaths(*out, *outMD)
	// 已发布的 v1/v2 结果不可覆盖：输出路径落在已发布目录里时直接拒绝。
	if dir := feedbackBenchPublishedDir(jsonPath); dir != "" {
		return fmt.Errorf("feedback-bench: refusing to overwrite the published results in %s (write to a new directory)", dir)
	}
	if dir := feedbackBenchPublishedDir(mdPath); dir != "" {
		return fmt.Errorf("feedback-bench: refusing to overwrite the published results in %s (write to a new directory)", dir)
	}
	if err := writeJSONAtomic(jsonPath, report); err != nil {
		return err
	}
	if err := writeTextAtomic(mdPath, fb.RenderBenchmarkMarkdown(report)); err != nil {
		return err
	}
	emit(map[string]any{
		"cmd": "feedback-bench", "scenarios": *scenariosPath, "schema_version": report.SchemaVersion,
		"scenario_count": report.ScenarioCount, "passed": report.Passed, "failed": report.Failed,
		"synthetic": report.Synthetic, "applied_to_runtime": false,
		"out": jsonPath, "out_md": mdPath,
	})
	if report.Failed != 0 {
		return fmt.Errorf("feedback-bench: %d scenario(s) failed", report.Failed)
	}
	return nil
}

// feedbackBenchRepoRoot finds the module root from the compiled source path,
// falling back to CWD. This keeps the published-directory guard stable even
// when the binary is launched from outside the repository.
func feedbackBenchRepoRoot() string {
	dir := ""
	if _, source, _, ok := runtime.Caller(0); ok {
		dir = filepath.Dir(source)
	}
	if dir == "" {
		if wd, err := os.Getwd(); err == nil {
			dir = wd
		}
	}
	for dir != "" {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return ""
}

func feedbackBenchAbs(path string) string {
	if !filepath.IsAbs(path) {
		if root := feedbackBenchRepoRoot(); root != "" {
			path = filepath.Join(root, path)
		}
	}
	abs, err := filepath.Abs(path)
	if err == nil {
		path = abs
	}
	return strings.ToLower(filepath.ToSlash(filepath.Clean(path)))
}

// feedbackBenchPublishedDir returns the published artifact directory that
// contains path ("" when the path is outside every published directory).
// Both sides are normalized to absolute, case-insensitive slash paths so
// Windows case variants and absolute-path aliases cannot bypass the guard.
func feedbackBenchPublishedDir(path string) string {
	clean := feedbackBenchAbs(path)
	for _, dir := range feedbackBenchPublishedDirs {
		published := feedbackBenchAbs(dir)
		if clean == published || strings.HasPrefix(clean, published+"/") {
			return dir
		}
	}
	return ""
}
