package main

import (
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Yorha9e/qaq-agent/internal/gov"
	"github.com/Yorha9e/qaq-agent/internal/model"
	"github.com/Yorha9e/qaq-agent/internal/store"
)

func TestCompareBehaviorResultsIgnoresRunMetadata(t *testing.T) {
	dir := t.TempDir()
	before := filepath.Join(dir, "before.jsonl")
	after := filepath.Join(dir, "after.jsonl")
	base := `{"qid":"q1","baseline":"enhanced","claims_mode":"modeB","action":"A0","answer":"same","evidence_refs":["a.md#x"],"signals":{"answer_credit":0.8},"trace_id":"t1","run_id":"r1","run_at":"2026-01-01T00:00:00Z","latency_ms":1,"tokens":{"total":2},"judge":{"correct":1}}`
	afterRow := `{"qid":"q1","baseline":"enhanced","claims_mode":"modeB","action":"A0","answer":"same","evidence_refs":["a.md#x"],"signals":{"answer_credit":0.8},"trace_id":"t2","run_id":"r2","run_at":"2026-01-01T00:01:00Z","latency_ms":99,"tokens":{"total":999},"judge":{"correct":0}}`
	if err := os.WriteFile(before, []byte(base+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(after, []byte(afterRow+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	diff, err := compareBehaviorResults(before, after)
	if err != nil {
		t.Fatal(err)
	}
	if diff.Compared != 1 || diff.DiffCount != 0 || len(diff.Diff) != 0 {
		t.Fatalf("run metadata must not affect behavior diff: %+v", diff)
	}
}

func TestCompareBehaviorResultsDetectsAnswerChange(t *testing.T) {
	dir := t.TempDir()
	before := filepath.Join(dir, "before.jsonl")
	after := filepath.Join(dir, "after.jsonl")
	if err := os.WriteFile(before, []byte(`{"qid":"q1","baseline":"enhanced","claims_mode":"modeB","action":"A0","answer":"before"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(after, []byte(`{"qid":"q1","baseline":"enhanced","claims_mode":"modeB","action":"A0","answer":"after"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	diff, err := compareBehaviorResults(before, after)
	if err != nil {
		t.Fatal(err)
	}
	if diff.DiffCount != 1 || len(diff.Diff) != 1 {
		t.Fatalf("answer change must be detected: %+v", diff)
	}
}

// TestCompareBehaviorResultsDetectsErrorAndFinishReason 覆盖 §F8：
// error / finish_reason 必须进行为投影——否则「两次都失败」会被误当成「行为一致」。
func TestCompareBehaviorResultsDetectsErrorAndFinishReason(t *testing.T) {
	dir := t.TempDir()
	before := filepath.Join(dir, "before.jsonl")
	after := filepath.Join(dir, "after.jsonl")
	base := `{"qid":"q1","baseline":"enhanced","claims_mode":"modeB","action":"A0","answer":"same"}`
	errRow := `{"qid":"q1","baseline":"enhanced","claims_mode":"modeB","action":"A0","answer":"same","error":"retrieve 失败"}`
	trunc := `{"qid":"q1","baseline":"enhanced","claims_mode":"modeB","action":"A0","answer":"same","finish_reason":"length"}`
	if err := os.WriteFile(before, []byte(base+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(after, []byte(errRow+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	diff, err := compareBehaviorResults(before, after)
	if err != nil {
		t.Fatal(err)
	}
	if diff.DiffCount != 1 {
		t.Fatalf("error 变化必须被检出：%+v", diff)
	}
	if err := os.WriteFile(after, []byte(trunc+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	diff, err = compareBehaviorResults(before, after)
	if err != nil {
		t.Fatal(err)
	}
	if diff.DiffCount != 1 {
		t.Fatalf("finish_reason 变化必须被检出：%+v", diff)
	}
}

// TestCollectFallsBackToBetaRepoPath 覆盖 §F12 与 §R8：
// -repo 缺省时回落到 [beta].repo_path；namespace/schema 取**同一份配置**。
func TestCollectFallsBackToBetaRepoPath(t *testing.T) {
	repo := t.TempDir()
	runGitInit(t, repo)
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	cfgBody := `[llm]
base_url="http://llm"
model="m"
[embedding]
base_url="http://embed"
model="e"
dimension=8
[beta]
enable=true
namespace="project:beta-other"
repo_path="` + filepath.ToSlash(repo) + `"
schema_version="gov-v2"
`
	if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "manifest.jsonl")
	if err := cmdCollect([]string{"-config", cfgPath, "-out", out}); err != nil {
		t.Fatalf("collect 必须回落到 [beta].repo_path：%v", err)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) == 0 {
		t.Fatal("manifest 未落盘")
	}
	if !strings.Contains(string(data), filepath.ToSlash(repo)) {
		t.Fatalf("manifest 应记录回落到的仓库路径：%s", string(data))
	}
	// namespace 必须来自同一份配置（不是硬编码默认值）。
	if !strings.Contains(string(data), `"project:beta-other"`) {
		t.Fatalf("namespace 应取自同一份配置：%s", string(data))
	}
	if !strings.Contains(string(data), `"schema_version":"`+gov.SchemaVersion+`"`) {
		t.Fatalf("schema_version 应为当前契约版本：%s", string(data))
	}
}

// TestCollectRequiresRepoWhenNoFallback 覆盖 §F12 的失败路径：
// 既没有 -repo 也没有 [beta].repo_path → 明确报错。
func TestCollectRequiresRepoWhenNoFallback(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	cfgBody := `[llm]
base_url="http://llm"
model="m"
[embedding]
base_url="http://embed"
model="e"
dimension=8
[beta]
enable=true
namespace="project:beta-gov"
repo_path=""
schema_version="gov-v2"
`
	if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o644); err != nil {
		t.Fatal(err)
	}
	err := cmdCollect([]string{"-config", cfgPath, "-out", filepath.Join(dir, "m.jsonl")})
	if err == nil || !strings.Contains(err.Error(), "-repo") {
		t.Fatalf("缺仓库路径必须报错：%v", err)
	}
}

func TestCollectStoreFallsBackToConfigSQLitePath(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "store.db")
	writeCollectStoreDB(t, dbPath)
	cfgPath := filepath.Join(dir, "config.toml")
	cfgBody := `[llm]
base_url="http://llm"
model="m"
[embedding]
base_url="http://embed"
model="e"
dimension=8
[storage]
sqlite_path="` + filepath.ToSlash(dbPath) + `"
`
	if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "manifest.jsonl")
	stdout, err := captureGovStdout(t, func() error {
		return cmdCollectStore([]string{"-config", cfgPath, "-out", out})
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(strings.TrimSpace(stdout), "\n") != 0 {
		t.Fatalf("collect-store stdout 必须只有一行 JSON: %q", stdout)
	}
	var summary struct {
		Documents        int            `json:"documents"`
		FreshnessCovered int            `json:"freshness_covered"`
		TrustComputable  int            `json:"trust_computable"`
		StateCounts      map[string]int `json:"state_counts"`
		Out              string         `json:"out"`
	}
	if err := json.Unmarshal([]byte(stdout), &summary); err != nil {
		t.Fatal(err)
	}
	if summary.Documents != 1 || summary.FreshnessCovered != 0 || summary.TrustComputable != 1 ||
		summary.StateCounts[gov.StateCurrent] != 1 || summary.Out != out {
		t.Fatalf("collect-store 摘要错: %+v", summary)
	}
	manifests, err := gov.LoadManifestJSONL(out)
	if err != nil || len(manifests) != 1 {
		t.Fatalf("manifest 读取错: len=%d err=%v", len(manifests), err)
	}
	if manifests[0].SourceSystem != gov.StoreSourceSystem || manifests[0].Freshness.FreshnessCoverage != gov.CoverageNotCovered {
		t.Fatalf("store manifest 错: %+v", manifests[0])
	}
}

func TestCollectStoreDBFlagOverridesConfig(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "store.db")
	writeCollectStoreDB(t, dbPath)
	out := filepath.Join(dir, "manifest.jsonl")
	if err := cmdCollectStore([]string{"-config", filepath.Join(dir, "missing.toml"), "-db", dbPath, "-out", out}); err != nil {
		t.Fatalf("显式 -db 不应依赖 config: %v", err)
	}
	manifests, err := gov.LoadManifestJSONL(out)
	if err != nil || len(manifests) != 1 {
		t.Fatalf("显式 -db manifest 错: len=%d err=%v", len(manifests), err)
	}
}

func writeCollectStoreDB(t *testing.T, path string) {
	t.Helper()
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	entry := store.EntryRow{
		ID: "e1", ContentHash: store.ContentHash("project:p", "p", "docs/a.md", "S", 0, "content"),
		Path: "docs/a.md", Section: "S", Text: "content", Scope: "project:p", ProjectID: "p",
		Status: model.StatusActive, SourceType: model.SourceProjectDoc, Version: 1,
	}
	if _, err := st.InsertEntry(entry); err != nil {
		_ = st.Close()
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
}

func captureGovStdout(t *testing.T, fn func() error) (string, error) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = w
	defer func() { os.Stdout = old }()
	callErr := fn()
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(r)
	_ = r.Close()
	if err != nil {
		t.Fatal(err)
	}
	return string(data), callErr
}

func runGitInit(t *testing.T, dir string) {
	t.Helper()
	for _, args := range [][]string{
		{"init", "-b", "main"},
		{"config", "user.name", "Gov Test"},
		{"config", "user.email", "gov@example.invalid"},
	} {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "."}, {"commit", "-m", "base"}} {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
}

// TestLiveBehaviorDiffLoad 覆盖实跑对照的读取与空值处理。
func TestLiveBehaviorDiffLoad(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "live.json")
	body := `{"scope":"local_git","model":"step-5-preview","temperature":0,"rows":15,` +
		`"core_diff_count":0,"full_diff_count":12,` +
		`"full_diff":[{"key":["q1","enhanced","modeB"],"fields":["answer"]}]}`
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	live, err := loadLiveBehaviorDiff(path)
	if err != nil {
		t.Fatal(err)
	}
	if live.Rows != 15 || live.FullDiffCount != 12 || live.CoreDiffCount != 0 {
		t.Fatalf("live diff 解析错：%+v", live)
	}
	if liveCompared(live) != 15 || liveDiffCount(live) != 12 {
		t.Fatalf("live diff 摘要错：%d %d", liveCompared(live), liveDiffCount(live))
	}
	if liveCompared(nil) != 0 || liveDiffCount(nil) != 0 {
		t.Fatal("未提供实跑对照时必须返回 0")
	}
}
