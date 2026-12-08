// Command qaq-gov 是 Beta 文档治理聚合 CLI。
//
//	collect       全量采集本机 Git Timeline/Freshness/Trust/Liveness，写 gov manifest
//	collect-store 只读投影 SQLite store 治理元数据，写 gov-v2 manifest
//	shadow        对 Git 仓 + 非 Git 语料 compute+record，写报告与行为不变 diff
//
// 每个成功命令向 stdout 输出一行 JSON；错误向 stderr 输出 JSON 并非零退出。
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Yorha9e/qaq-agent/internal/config"
	"github.com/Yorha9e/qaq-agent/internal/gov"
	"github.com/Yorha9e/qaq-agent/internal/store"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "用法: qaq-gov <collect|collect-store|shadow|live-diff|feedback-replay|feedback-gate|feedback-rollback|feedback-bench> [flags]")
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "collect":
		err = cmdCollect(os.Args[2:])
	case "collect-store":
		err = cmdCollectStore(os.Args[2:])
	case "shadow":
		err = cmdShadow(os.Args[2:])
	case "live-diff":
		err = cmdLiveDiff(os.Args[2:])
	case "feedback-replay":
		err = cmdFeedbackReplay(os.Args[2:])
	case "feedback-gate":
		err = cmdFeedbackGate(os.Args[2:])
	case "feedback-rollback":
		err = cmdFeedbackRollback(os.Args[2:])
	case "feedback-bench":
		err = cmdFeedbackBench(os.Args[2:])
	default:
		fmt.Fprintf(os.Stderr, "未知子命令: %s\n", os.Args[1])
		os.Exit(2)
	}
	if err != nil {
		emitErr(err)
		os.Exit(1)
	}
}

type betaFlags struct {
	configPath string
	project    string
	schema     string
	sourceType string
	scope      string
	query      string
	owner      string
	// cfg 是加载到的配置（用于取 [beta] 默认值与 repo_path 回落）。
	cfg *config.Config
	// cfgPath 是实际加载的配置路径（显式 -config 或默认 config.toml）。
	cfgPath string
}

func addBetaFlags(fs *flag.FlagSet, b *betaFlags) {
	fs.StringVar(&b.configPath, "config", "", "可选 config.toml；读取 [beta] 默认值")
	fs.StringVar(&b.project, "project", "", "beta 命名空间/项目 ID（默认 project:beta-gov）")
	fs.StringVar(&b.schema, "schema-version", "", "gov schema（默认 gov-v2）")
	fs.StringVar(&b.sourceType, "source-type", "project_doc", "注册来源类型：formal|project_doc|meeting|chat")
	fs.StringVar(&b.scope, "scope", "", "条目 scope（默认取 project）")
	fs.StringVar(&b.query, "query-project", "", "Trust scope_fit 的问题项目（默认去 project: 前缀）")
	fs.StringVar(&b.owner, "owner", "", "owner；空=NOT_COVERED")
}

// defaultBetaConfigPath 是未显式给 -config 时尝试读取的默认配置（存在才读）。
const defaultBetaConfigPath = "config.toml"

func (b *betaFlags) resolve() error {
	// 配置来源唯一：-config 优先；否则读当前目录的 config.toml（存在且能加载时）。
	// 显式 -config 加载失败 = 报错；默认 config.toml 加载失败 = 忽略（回落默认值）。
	cfgPath := b.configPath
	explicit := cfgPath != ""
	if !explicit {
		if _, err := os.Stat(defaultBetaConfigPath); err == nil {
			cfgPath = defaultBetaConfigPath
		}
	}
	if cfgPath != "" {
		cfg, err := config.Load(cfgPath)
		if err != nil {
			if explicit {
				return err
			}
		} else {
			b.cfg = cfg
			b.cfgPath = cfgPath
			if b.project == "" {
				b.project = cfg.Beta.Namespace
			}
			if b.schema == "" {
				b.schema = cfg.Beta.SchemaVersion
			}
		}
	}
	if b.project == "" {
		b.project = "project:beta-gov"
	}
	if b.schema == "" {
		b.schema = gov.SchemaVersion
	}
	if b.schema != gov.SchemaVersion {
		return fmt.Errorf("gov: unsupported schema-version %q (当前 %s)", b.schema, gov.SchemaVersion)
	}
	if !strings.HasPrefix(b.project, "project:beta-") {
		return fmt.Errorf("gov: beta namespace must use project:beta-* prefix, got %q", b.project)
	}
	if b.scope == "" {
		b.scope = b.project
	}
	if b.query == "" {
		b.query = strings.TrimPrefix(b.project, "project:")
	}
	return nil
}

// betaRepoFallback 返回 [beta].repo_path。
//
// §F12：repo_path 之前是死配置——现在 -repo 缺省时回落到它。
// 回落用的配置与 namespace/schema **同一份**（resolve() 已加载，见 b.cfg）。
func (b *betaFlags) betaRepoFallback() string {
	if b.cfg == nil {
		return ""
	}
	return strings.TrimSpace(b.cfg.Beta.RepoPath)
}

func cmdCollect(args []string) error {
	fs := flag.NewFlagSet("collect", flag.ContinueOnError)
	var repo, out, timeline string
	var allowNonGit bool
	b := &betaFlags{}
	addBetaFlags(fs, b)
	fs.StringVar(&repo, "repo", "", "本机 Git 仓库路径")
	fs.StringVar(&out, "out", "bench-results/beta/gov-manifest.jsonl", "manifest JSONL 输出")
	fs.StringVar(&timeline, "timeline", "", "timeline JSONL 输出（默认 <out>.timeline.jsonl）")
	fs.BoolVar(&allowNonGit, "allow-non-git", false, "仓库非 Git 时生成显式 NOT_COVERED 记录")
	if err := fs.Parse(args); err != nil {
		return err
	}
	// 先解析配置（-config），再回落 [beta].repo_path（§F12）。
	if err := b.resolve(); err != nil {
		return err
	}
	if repo == "" {
		// §F12：[beta].repo_path 是有效配置——-repo 缺省时回落。
		repo = b.betaRepoFallback()
	}
	if repo == "" {
		return fmt.Errorf("collect: -repo required（或在 [beta].repo_path 配置仓库路径）")
	}
	if timeline == "" {
		timeline = out + ".timeline.jsonl"
	}
	var manifests []gov.Manifest
	var events []gov.TimelineEvent
	summary := map[string]any{"cmd": "collect", "repo": repo, "project_id": b.project, "schema_version": b.schema}
	if allowNonGit {
		var err error
		manifests, err = gov.CollectFilesWithoutGit(repo, b.project)
		if err != nil {
			return err
		}
		summary["git_covered"] = false
		summary["documents"] = len(manifests)
	} else {
		got, err := gov.CollectGit(gov.GitCollectOptions{
			RepoPath: repo, ProjectID: b.project, SourceType: b.sourceType,
			Scope: b.scope, QueryProject: b.query, Owner: b.owner,
		})
		if err != nil {
			return err
		}
		manifests, events = got.Manifests, got.Timeline
		summary["git_covered"] = true
		summary["head"] = got.Head
		summary["branch"] = got.Branch
		summary["commits"] = got.CommitCount
		summary["merges"] = got.MergeCount
		summary["tags"] = got.TagCount
		summary["releases"] = got.ReleaseCount
		summary["documents"] = got.DocCount
		summary["covered_documents"] = got.CoveredDocs
		summary["duration_ms"] = got.DurationMS
		if err := gov.WriteTimelineJSONL(timeline, events); err != nil {
			return err
		}
		summary["timeline"] = timeline
	}
	if err := gov.WriteManifestJSONL(out, manifests); err != nil {
		return err
	}
	summary["out"] = out
	emit(summary)
	return nil
}

// cmdCollectStore 只读打开 SQLite store，并把条目/关系聚合为文档级 gov-v2 manifest。
// -db 缺省时读取 [storage].sqlite_path；Freshness 由 adapter 固定为 NOT_COVERED。
//
// 快照完整性：只读方在 WAL 模式下若遇到「未 checkpoint 的已提交事务」会**静默少读**。
// 因此本命令**显式**披露快照状态（wal_present/wal_bytes/journal_mode/entries/relations/
// distinct_paths），journal_mode=wal 且 `-wal` **非空**（存在未 checkpoint 的已提交事务）时输出**显式警告**；
// `-strict-snapshot` 时直接 fail-closed（不产出 manifest）。
func cmdCollectStore(args []string) error {
	fs := flag.NewFlagSet("collect-store", flag.ContinueOnError)
	configPath := fs.String("config", "config-bench.toml", "配置文件（-db 为空时读取 [storage].sqlite_path）")
	dbPath := fs.String("db", "", "SQLite 路径；空=沿用 config.Storage.SQLitePath")
	out := fs.String("out", "bench-results/beta/gov-store-manifest.jsonl", "manifest JSONL 输出")
	strict := fs.Bool("strict-snapshot", false, "快照不完整（WAL 非空 = 存在未 checkpoint 的已提交事务）时直接失败，不产出 manifest")
	if err := fs.Parse(args); err != nil {
		return err
	}
	started := time.Now()
	resolvedDB := strings.TrimSpace(*dbPath)
	if resolvedDB == "" {
		cfg, err := config.Load(*configPath)
		if err != nil {
			return err
		}
		resolvedDB = strings.TrimSpace(cfg.Storage.SQLitePath)
	}
	if resolvedDB == "" {
		return fmt.Errorf("collect-store: -db required（或配置 [storage].sqlite_path）")
	}
	st, err := store.OpenReadOnly(resolvedDB)
	if err != nil {
		return err
	}
	// 快照状态：先查，再读（顺序不影响结果，只是把警告放在最前面）。
	snapshot, snapErr := store.InspectSnapshot(st, resolvedDB)
	if snapErr != nil {
		_ = st.Close()
		return snapErr
	}
	warning := snapshot.Warning()
	if warning != "" && *strict {
		_ = st.Close()
		return fmt.Errorf("collect-store: strict snapshot: %s", warning)
	}
	manifests, stats, collectErr := gov.CollectStoreWithStats(st)
	closeErr := st.Close()
	if collectErr != nil {
		return collectErr
	}
	if closeErr != nil {
		return fmt.Errorf("collect-store: close read-only store: %w", closeErr)
	}
	if warning != "" {
		// 快照警告也写进 manifest provenance：产物自带「我是从可能少读的快照上采的」。
		for i := range manifests {
			manifests[i].Provenance.Raw["snapshot_warning"] = warning
		}
	}
	if err := gov.WriteManifestJSONL(*out, manifests); err != nil {
		return err
	}

	stateCounts := gov.SummarizeManifests(manifests, nil).StateCounts
	trustComputable, freshnessCovered, conflictDocs, aliasDocs := 0, 0, 0, 0
	for i := range manifests {
		m := &manifests[i]
		if m.Trust.Computable() {
			trustComputable++
		}
		if m.Freshness.FreshnessCoverage == gov.CoverageCovered {
			freshnessCovered++
		}
		if m.Trust.Conflict {
			conflictDocs++
		}
		if m.Trust.Alias {
			aliasDocs++
		}
	}
	summary := map[string]any{
		"cmd": "collect-store", "db": resolvedDB, "documents": len(manifests),
		"state_counts": stateCounts, "trust_computable": trustComputable,
		"freshness_covered": freshnessCovered, "conflict_docs": conflictDocs,
		"alias_docs": aliasDocs, "duration_ms": time.Since(started).Milliseconds(), "out": *out,
		// 快照规模：读到的条目/关系/文档数（口径透明，便于和库里的实际规模对账）。
		"entries": stats.Entries, "relations": stats.Relations,
		"distinct_paths": stats.DistinctPaths, "conflict_entries": stats.ConflictEntries,
		// 快照完整性信号（WAL sidecar 状态）。
		"journal_mode": snapshot.JournalMode, "wal_present": snapshot.WALPresent,
		"wal_bytes": snapshot.WALBytes, "shm_present": snapshot.SHMPresent,
		"main_bytes": snapshot.MainBytes, "strict_snapshot": *strict,
	}
	if warning != "" {
		summary["snapshot_warning"] = warning
	}
	emit(summary)
	if warning != "" {
		// 警告同时打到 stderr：stdout 是机器可读 JSON，stderr 给人看。
		fmt.Fprintln(os.Stderr, "WARNING: "+warning)
	}
	return nil
}

// live-diff 的两套投影：core = 检索/路由/信用/证据（应逐字相同）；
// full = core + 自由文本答案/引用/派生 metrics（受采样影响）。
var (
	liveCoreProjection = []string{
		"action", "a2_subtype", "answer_credit", "evidence_refs", "signals", "double_sided",
	}
	liveFullProjection = []string{
		"action", "a2_subtype", "answer_credit", "evidence_refs", "signals", "double_sided",
		"answer", "citations", "metrics",
	}
)

// cmdLiveDiff 对比两份结果 JSONL，产出「实跑（真实模型）行为对照」JSON。
//
// 用途（§F8）：确定性 replay 的 diff=空不能代表真实模型；实跑的采样差异必须
// 单独披露，而不是笼统写一句「diff=空」。
func cmdLiveDiff(args []string) error {
	fs := flag.NewFlagSet("live-diff", flag.ContinueOnError)
	var before, after, out, modelName string
	var temperature float64
	fs.StringVar(&before, "before", "", "对照前结果 JSONL")
	fs.StringVar(&after, "after", "", "对照后结果 JSONL")
	fs.StringVar(&out, "out", "bench-results/beta/gov-shadow-live-diff.json", "输出 JSON")
	fs.StringVar(&modelName, "model", "", "模型标识（仅记录）")
	fs.Float64Var(&temperature, "temperature", 0, "温度（仅记录）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if before == "" || after == "" {
		return fmt.Errorf("live-diff: -before 与 -after 必填")
	}
	diff, err := computeLiveDiff(before, after)
	if err != nil {
		return err
	}
	diff.Model = modelName
	diff.Temperature = temperature
	if err := writeJSONAtomic(out, diff); err != nil {
		return err
	}
	emit(map[string]any{
		"cmd": "live-diff", "rows": diff.Rows,
		"core_diff_count": diff.CoreDiffCount, "full_diff_count": diff.FullDiffCount, "out": out,
	})
	return nil
}

// computeLiveDiff 计算 core/full 两套投影的逐题差异。
func computeLiveDiff(beforePath, afterPath string) (*liveBehaviorDiff, error) {
	before, err := loadResultRows(beforePath)
	if err != nil {
		return nil, err
	}
	after, err := loadResultRows(afterPath)
	if err != nil {
		return nil, err
	}
	keys := map[string]struct{}{}
	for k := range before {
		keys[k] = struct{}{}
	}
	for k := range after {
		keys[k] = struct{}{}
	}
	ordered := make([]string, 0, len(keys))
	for k := range keys {
		ordered = append(ordered, k)
	}
	sort.Strings(ordered)
	out := &liveBehaviorDiff{
		Scope: "local_git", Rows: len(ordered),
		CoreProjection: append([]string{"qid", "baseline", "claims_mode"}, liveCoreProjection...),
		FullProjection: append([]string{"qid", "baseline", "claims_mode"}, liveFullProjection...),
		CoreDiff:       []liveDiffRow{}, FullDiff: []liveDiffRow{},
		Note: "Live free-form answers/citations are sampler-dependent; core 投影若有差异，来源是模型采样" +
			"（例如 P1 路由的 intent/project 推断），不是 gov 层——gov 只写 manifest 与结果扩展块，不参与检索/排序/答案。",
	}
	for _, k := range ordered {
		b, a := before[k], after[k]
		coreFields := diffFields(b, a, liveCoreProjection)
		if len(coreFields) > 0 {
			out.CoreDiff = append(out.CoreDiff, liveDiffRow{Key: splitKey(k), Fields: coreFields})
		}
		fullFields := diffFields(b, a, liveFullProjection)
		if len(fullFields) > 0 {
			out.FullDiff = append(out.FullDiff, liveDiffRow{Key: splitKey(k), Fields: fullFields})
		}
	}
	out.CoreDiffCount = len(out.CoreDiff)
	out.FullDiffCount = len(out.FullDiff)
	return out, nil
}

func splitKey(k string) []string {
	return strings.Split(k, "\x00")
}

// diffFields 返回两份行在给定字段上的差异列表。
func diffFields(b, a map[string]json.RawMessage, fields []string) []string {
	var out []string
	for _, f := range fields {
		bs, bsOK := b[f]
		as, asOK := a[f]
		if bsOK != asOK {
			out = append(out, f)
			continue
		}
		if !bsOK {
			continue
		}
		if !jsonEqual(bs, as) {
			out = append(out, f)
		}
	}
	return out
}

// jsonEqual 比较两个 JSON 值的语义（忽略对象键序与空白）。
func jsonEqual(a, b json.RawMessage) bool {
	var av, bv any
	if err := json.Unmarshal(a, &av); err != nil {
		return string(a) == string(b)
	}
	if err := json.Unmarshal(b, &bv); err != nil {
		return string(a) == string(b)
	}
	ab, err1 := json.Marshal(av)
	bb, err2 := json.Marshal(bv)
	if err1 != nil || err2 != nil {
		return string(a) == string(b)
	}
	return string(ab) == string(bb)
}

// loadResultRows 读结果 JSONL → key(qid\x00baseline\x00claims) → 逐字段原始 JSON。
func loadResultRows(path string) (map[string]map[string]json.RawMessage, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	out := map[string]map[string]json.RawMessage{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	line := 0
	for sc.Scan() {
		line++
		text := bytes.TrimSpace(sc.Bytes())
		if len(text) == 0 {
			continue
		}
		var row map[string]json.RawMessage
		if err := json.Unmarshal(text, &row); err != nil {
			return nil, fmt.Errorf("gov: parse result line %d: %w", line, err)
		}
		key := rawString(row["qid"]) + "\x00" + rawString(row["baseline"]) + "\x00" + rawString(row["claims_mode"])
		if _, exists := out[key]; exists {
			return nil, fmt.Errorf("gov: duplicate result key %q", key)
		}
		out[key] = row
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

type repoSummary struct {
	Repo       string `json:"repo"`
	Head       string `json:"head"`
	Branch     string `json:"branch"`
	Commits    int    `json:"commits"`
	Merges     int    `json:"merges"`
	Tags       int    `json:"tags"`
	Releases   int    `json:"releases"`
	Documents  int    `json:"documents"`
	Covered    int    `json:"covered_documents"`
	DurationMS int64  `json:"duration_ms"`
	Timeline   string `json:"timeline"`
}

func cmdShadow(args []string) error {
	fs := flag.NewFlagSet("shadow", flag.ContinueOnError)
	var repo, smokeRepo, corpus, labels, outDir, before, after, proofNote, liveDiffPath string
	var reuseManifest bool
	b := &betaFlags{}
	addBetaFlags(fs, b)
	fs.StringVar(&repo, "repo", "", "主 Git 仓（dsh）")
	fs.StringVar(&smokeRepo, "smoke-repo", "", "可选小 Git 仓（alasol-gui）")
	fs.StringVar(&corpus, "corpus", "bench-corpus/assembled/corpus.jsonl", "非 Git 语料 JSONL")
	fs.StringVar(&labels, "labels", "bench-corpus/beta/gov-labels.jsonl", "人工标签 JSONL")
	fs.StringVar(&outDir, "out-dir", "bench-results/beta", "输出目录")
	fs.StringVar(&before, "before", "", "shadow 前 15 题结果 JSONL")
	fs.StringVar(&after, "after", "", "shadow 后同组 15 题结果 JSONL")
	fs.BoolVar(&reuseManifest, "reuse-manifest", false, "复用 out-dir/gov-manifest.jsonl，仅重算标签/报告/diff")
	fs.StringVar(&proofNote, "proof-note", "", "写入报告的行为不变证明说明")
	fs.StringVar(&liveDiffPath, "live-diff", "", "可选实跑（真实模型）对照 JSON；提供则在报告里如实披露采样差异")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if repo == "" && !reuseManifest {
		return fmt.Errorf("shadow: -repo required (or use -reuse-manifest)")
	}
	if err := b.resolve(); err != nil {
		return err
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return err
	}

	manifestPath := filepath.Join(outDir, "gov-manifest.jsonl")
	var manifests []gov.Manifest
	var repos []repoSummary
	corpusCount := 0
	if reuseManifest {
		var prior struct {
			Repos           []repoSummary `json:"repos"`
			CorpusDocuments int           `json:"corpus_documents"`
		}
		data, err := os.ReadFile(filepath.Join(outDir, "gov-metrics.json"))
		if err != nil {
			return fmt.Errorf("gov: reuse manifest requires prior gov-metrics.json: %w", err)
		}
		if err := json.Unmarshal(data, &prior); err != nil {
			return err
		}
		manifests, err = gov.LoadManifestJSONL(manifestPath)
		if err != nil {
			return err
		}
		repos, corpusCount = prior.Repos, prior.CorpusDocuments
	} else {
		collectOne := func(path, projectID string) error {
			scope, query := b.scope, b.query
			if projectID != b.project {
				scope, query = projectID, strings.TrimPrefix(projectID, "project:")
			}
			got, err := gov.CollectGit(gov.GitCollectOptions{
				RepoPath: path, ProjectID: projectID, SourceType: b.sourceType,
				Scope: scope, QueryProject: query, Owner: b.owner,
			})
			if err != nil {
				return err
			}
			repoManifestPath := filepath.Join(outDir, safeBase(path)+"-manifest.jsonl")
			timelinePath := filepath.Join(outDir, safeBase(path)+"-timeline.jsonl")
			if err := gov.WriteManifestJSONL(repoManifestPath, got.Manifests); err != nil {
				return err
			}
			if err := gov.WriteTimelineJSONL(timelinePath, got.Timeline); err != nil {
				return err
			}
			manifests = append(manifests, got.Manifests...)
			repos = append(repos, repoSummary{
				Repo: path, Head: got.Head, Branch: got.Branch, Commits: got.CommitCount,
				Merges: got.MergeCount, Tags: got.TagCount, Releases: got.ReleaseCount,
				Documents: got.DocCount, Covered: got.CoveredDocs, DurationMS: got.DurationMS,
				Timeline: timelinePath,
			})
			return nil
		}
		if err := collectOne(repo, b.project); err != nil {
			return err
		}
		if smokeRepo != "" {
			if err := collectOne(smokeRepo, b.project+"-"+safeBase(smokeRepo)); err != nil {
				return err
			}
		}
		if corpus != "" {
			corpusManifests, err := gov.CollectCorpusJSONL(corpus, b.project)
			if err != nil {
				return err
			}
			corpusCount = len(corpusManifests)
			manifests = append(manifests, corpusManifests...)
		}
	}
	if err := gov.WriteManifestJSONL(manifestPath, manifests); err != nil {
		return err
	}

	humanLabels := []gov.HumanLabel{}
	if labels != "" {
		var err error
		humanLabels, err = gov.LoadLabelsJSONL(labels)
		if err != nil {
			return err
		}
	}
	summary := gov.SummarizeManifests(manifests, humanLabels)
	labeled := append([]gov.Manifest(nil), manifests...)
	var labelMerge gov.LabelMergeResult
	if len(humanLabels) > 0 {
		var err error
		labelMerge, err = gov.MergeLabels(labeled, humanLabels)
		if err != nil {
			return err
		}
		labeledPath := filepath.Join(outDir, "gov-manifest-labeled.jsonl")
		if err := gov.WriteManifestJSONL(labeledPath, labeled); err != nil {
			return err
		}
	} else {
		labelMerge = gov.LabelMergeResult{Unmatched: []gov.HumanLabel{}}
	}

	diff := behaviorDiff{SchemaVersion: "gov-shadow-diff-v1", Status: "not_run"}
	if before != "" || after != "" {
		if before == "" || after == "" {
			return fmt.Errorf("shadow: -before and -after must be provided together")
		}
		var err error
		diff, err = compareBehaviorResults(before, after)
		if err != nil {
			return err
		}
	}
	diffPath := filepath.Join(outDir, "gov-shadow-diff.json")
	if err := writeJSONAtomic(diffPath, diff); err != nil {
		return err
	}

	// 实跑（真实模型）对照：如实披露采样差异，不能只报「replay diff=空」。
	var live *liveBehaviorDiff
	if liveDiffPath != "" {
		loaded, err := loadLiveBehaviorDiff(liveDiffPath)
		if err != nil {
			return err
		}
		live = loaded
	}

	metricsPayload := map[string]any{
		"schema_version":        gov.SchemaVersion,
		"scope":                 "local_git",
		"generated_at":          time.Now().UTC().Format(time.RFC3339),
		"project_id":            b.project,
		"repos":                 repos,
		"corpus_documents":      corpusCount,
		"summary":               summary,
		"labels_applied":        map[string]int{"stable": labelMerge.StableApplied, "stale": labelMerge.StaleApplied},
		"labels_matched":        labelMerge.Matched,
		"labels_total":          labelMerge.Total,
		"labels_unmatched":      labelMerge.Unmatched,
		"manifest_notices":      gov.ManifestNotices(manifests),
		"manifest_notice_count": gov.CountNotices(manifests),
		"behavior_diff":         diff,
		"live_behavior_diff":    live,
		"proof_note":            proofNote,
	}
	metricsPath := filepath.Join(outDir, "gov-metrics.json")
	if err := writeJSONAtomic(metricsPath, metricsPayload); err != nil {
		return err
	}
	reportPath := filepath.Join(outDir, "gov-shadow-report.md")
	if err := writeTextAtomic(reportPath, renderShadowReport(metricsPayload, summary, repos, corpusCount, humanLabels, diff, labelMerge, live)); err != nil {
		return err
	}
	emit(map[string]any{
		"cmd": "shadow", "scope": "local_git", "project_id": b.project,
		"repos": len(repos), "corpus_documents": corpusCount,
		"documents": summary.TotalDocuments, "covered_documents": summary.FreshnessComputableRate.N,
		"labels": len(humanLabels), "labels_matched": labelMerge.Matched, "labels_total": labelMerge.Total,
		"labels_unmatched":      len(labelMerge.Unmatched),
		"manifest_notice_count": gov.CountNotices(manifests),
		"behavior_compared":     diff.Compared, "behavior_diff_count": diff.DiffCount,
		"live_diff_compared": liveCompared(live), "live_diff_count": liveDiffCount(live),
		"manifest": manifestPath, "metrics": metricsPath, "report": reportPath, "diff": diffPath,
	})
	return nil
}

func safeBase(path string) string {
	base := filepath.Base(filepath.Clean(path))
	if base == "." || base == string(filepath.Separator) || base == "" {
		return "repo"
	}
	return strings.NewReplacer(" ", "-", ":", "-", "\\", "-", "/", "-").Replace(base)
}

type behaviorDiff struct {
	SchemaVersion string           `json:"schema_version"`
	Status        string           `json:"status"`
	Compared      int              `json:"compared"`
	DiffCount     int              `json:"diff_count"`
	Diff          []behaviorChange `json:"diff"`
	Projection    []string         `json:"projection,omitempty"`
}

type behaviorChange struct {
	Key    string `json:"key"`
	Before string `json:"before,omitempty"`
	After  string `json:"after,omitempty"`
}

var behaviorFields = []string{
	"qid", "baseline", "claims_mode", "action", "a2_subtype", "answer",
	"answer_credit", "citations", "evidence_refs", "signals", "metrics", "double_sided",
	// §F8：失败与截断也是「行为」的一部分——error/finish_reason 必须进投影，
	// 否则「diff=空」会把「两次都失败」误当成「行为一致」。
	"error", "finish_reason",
}

// liveBehaviorDiff 是实跑（真实模型）前后对照的机器可读结果。
// core 投影 = 检索/路由/信用/证据（应逐字相同）；full 投影 = 追加自由文本答案、
// 引用与派生 metrics（受采样影响，可能有差异）。
type liveBehaviorDiff struct {
	Scope          string        `json:"scope"`
	Model          string        `json:"model"`
	Temperature    float64       `json:"temperature"`
	Rows           int           `json:"rows"`
	CoreProjection []string      `json:"core_projection"`
	CoreDiffCount  int           `json:"core_diff_count"`
	CoreDiff       []liveDiffRow `json:"core_diff"`
	FullProjection []string      `json:"full_projection"`
	FullDiffCount  int           `json:"full_diff_count"`
	FullDiff       []liveDiffRow `json:"full_diff"`
	Note           string        `json:"note"`
}

type liveDiffRow struct {
	Key    []string `json:"key"`
	Fields []string `json:"fields"`
}

func loadLiveBehaviorDiff(path string) (*liveBehaviorDiff, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("gov: read live diff: %w", err)
	}
	var out liveBehaviorDiff
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("gov: parse live diff: %w", err)
	}
	return &out, nil
}

func liveCompared(l *liveBehaviorDiff) int {
	if l == nil {
		return 0
	}
	return l.Rows
}

func liveDiffCount(l *liveBehaviorDiff) int {
	if l == nil {
		return 0
	}
	return l.FullDiffCount
}

func compareBehaviorResults(beforePath, afterPath string) (behaviorDiff, error) {
	before, err := loadBehaviorRows(beforePath)
	if err != nil {
		return behaviorDiff{}, err
	}
	after, err := loadBehaviorRows(afterPath)
	if err != nil {
		return behaviorDiff{}, err
	}
	keys := make(map[string]struct{}, len(before)+len(after))
	for k := range before {
		keys[k] = struct{}{}
	}
	for k := range after {
		keys[k] = struct{}{}
	}
	ordered := make([]string, 0, len(keys))
	for k := range keys {
		ordered = append(ordered, k)
	}
	sort.Strings(ordered)
	out := behaviorDiff{SchemaVersion: "gov-shadow-diff-v1", Status: "ok", Compared: len(ordered), Diff: []behaviorChange{}, Projection: behaviorFields}
	for _, k := range ordered {
		b, bok := before[k]
		a, aok := after[k]
		if bok && aok && b == a {
			continue
		}
		out.Diff = append(out.Diff, behaviorChange{Key: k, Before: b, After: a})
	}
	out.DiffCount = len(out.Diff)
	return out, nil
}

func loadBehaviorRows(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	out := map[string]string{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	line := 0
	for sc.Scan() {
		line++
		text := bytes.TrimSpace(sc.Bytes())
		if len(text) == 0 {
			continue
		}
		var row map[string]json.RawMessage
		if err := json.Unmarshal(text, &row); err != nil {
			return nil, fmt.Errorf("gov: parse result line %d: %w", line, err)
		}
		projection := make(map[string]json.RawMessage, len(behaviorFields))
		for _, field := range behaviorFields {
			if raw, ok := row[field]; ok {
				projection[field] = raw
			}
		}
		canonical, err := json.Marshal(projection)
		if err != nil {
			return nil, err
		}
		qid, baseline, claims := rawString(row["qid"]), rawString(row["baseline"]), rawString(row["claims_mode"])
		key := qid + "\x00" + baseline + "\x00" + claims
		if _, exists := out[key]; exists {
			return nil, fmt.Errorf("gov: duplicate result key %q", key)
		}
		out[key] = string(canonical)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func rawString(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return ""
}

func renderShadowReport(payload map[string]any, s gov.GovSummary, repos []repoSummary, corpusCount int, labels []gov.HumanLabel, diff behaviorDiff, labelMerge gov.LabelMergeResult, live *liveBehaviorDiff) string {
	var b strings.Builder
	fmt.Fprintln(&b, "# Beta Gov Shadow Report")
	fmt.Fprintln(&b)
	fmt.Fprintf(&b, "- generated_at: %s\n- scope: **local_git**\n- schema_version: %s\n", payload["generated_at"], gov.SchemaVersion)
	fmt.Fprintln(&b, "- 结论边界：本机 Git/本地语料机制验证，不代表企业 GitLab 权限、审批或生产覆盖。")
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "## 1. 仓库与性能")
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "| repo | HEAD | branch | commits | merges | tags/releases | docs | covered | duration_ms |")
	fmt.Fprintln(&b, "|---|---|---|---:|---:|---:|---:|---:|---:|")
	for _, r := range repos {
		fmt.Fprintf(&b, "| `%s` | `%s` | %s | %d | %d | %d/%d | %d | %d | %d |\n", r.Repo, r.Head, r.Branch, r.Commits, r.Merges, r.Tags, r.Releases, r.Documents, r.Covered, r.DurationMS)
	}
	fmt.Fprintf(&b, "- 非 Git 语料文档：%d（Freshness/Liveness 显式 `NOT_COVERED`）。\n", corpusCount)
	if n, _ := payload["manifest_notice_count"].(int); n > 0 {
		notices, _ := payload["manifest_notices"].([]string)
		fmt.Fprintf(&b, "- **manifest 显式提示**（%d 条 manifest 带 notice，不静默）：\n", n)
		for _, notice := range notices {
			fmt.Fprintf(&b, "  - %s\n", notice)
		}
	}
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "## 2. 覆盖类指标（n/N）")
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "| metric | n/N | rate |")
	fmt.Fprintln(&b, "|---|---:|---:|")
	writeRateRow(&b, "Timeline 项目覆盖率", s.TimelineProjectCoverage)
	writeRateRow(&b, "anchor_commit 绑定率", s.AnchorBindingRate)
	writeRateRow(&b, "Trust 可计算率", s.TrustComputableRate)
	writeRateRow(&b, "Freshness 可计算率", s.FreshnessComputableRate)
	writeRateRow(&b, "Liveness 已检查率", s.LivenessComputableRate)
	writeRateRow(&b, "NOT_COVERED 占比", s.NotCoveredRate)
	writeRateRow(&b, "UNKNOWN 占比", s.UnknownRate)
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "## 3. Liveness 状态分布")
	fmt.Fprintln(&b)
	for _, state := range []string{gov.StateNotCovered, gov.StateUnknown, gov.StateCurrent, gov.StateStable, gov.StateSuspect, gov.StateStale, gov.StateConflict} {
		fmt.Fprintf(&b, "- %s: %d\n", state, s.StateCounts[state])
	}
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "## 4. 人工标签对照")
	fmt.Fprintln(&b)
	fmt.Fprintf(&b, "- 标签数：%d（STABLE=%d，STALE=%d）\n", len(labels), s.Labels.StableTotal, s.Labels.StaleTotal)
	fmt.Fprintf(&b, "- 匹配结果：matched=%d / total=%d（未匹配 %d 条——不静默丢弃，否则会抬高分母的说服力）\n",
		labelMerge.Matched, labelMerge.Total, len(labelMerge.Unmatched))
	for _, u := range labelMerge.Unmatched {
		fmt.Fprintf(&b, "  - 未匹配：`%s` / `%s`（%s）\n", u.ProjectID, u.DocPath, u.HumanLabel)
	}
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "| metric | n/N | rate |")
	fmt.Fprintln(&b, "|---|---:|---:|")
	writeRateRow(&b, "known-stable 命中（机器 CURRENT/STABLE）", s.Labels.KnownStableHits)
	writeRateRow(&b, "known-stale 命中（机器 STALE）", s.Labels.KnownStaleHits)
	writeRateRow(&b, "STABLE 误标率（人工 STABLE 且机器 STALE/CONFLICT）", s.Labels.StableMislabelRate)
	writeRateRow(&b, "STALE 漏判率（人工 STALE 且机器非 STALE）", s.Labels.StaleMissRate)
	writeRateRow(&b, "SUSPECT 精确率（预测 SUSPECT 且人工 STALE）", s.Labels.SuspectPrecision)
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "| project | doc | human | machine | hit |")
	fmt.Fprintln(&b, "|---|---|---|---|---|")
	for _, d := range s.Labels.Details {
		fmt.Fprintf(&b, "| `%s` | `%s` | %s | %s | %t |\n", d.ProjectID, d.DocPath, d.HumanLabel, d.MachineState, d.Hit)
	}
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "## 5. Shadow 行为不变自证")
	fmt.Fprintln(&b)
	fmt.Fprintf(&b, "- 确定性 replay 前后对照：status=%s，compared=%d，diff_count=%d\n", diff.Status, diff.Compared, diff.DiffCount)
	fmt.Fprintf(&b, "- projection: `%s`\n", strings.Join(behaviorFields, ", "))
	fmt.Fprintln(&b, "- 排除字段：trace_id/run_id/run_at/latency_ms/tokens/judge（运行元数据与评判开销，不作为检索/答案行为投影）。")
	if note, _ := payload["proof_note"].(string); note != "" {
		fmt.Fprintf(&b, "- proof_note: %s\n", note)
	}
	if diff.DiffCount == 0 && diff.Status == "ok" {
		fmt.Fprintln(&b, "- 确定性 replay 逐题 diff = **空**。")
	}
	fmt.Fprintln(&b, "- **对照口径声明**：before/after 两份结果都由**当前代码**产出（WP 之前的二进制未留存）。")
	fmt.Fprintln(&b, "  因此该对照证明的是「开启 gov 后行为零变化」，**不能**证明「与 WP 之前的代码逐字一致」；")
	fmt.Fprintln(&b, "  「旧口径未被破坏」另由 §8 兼容决策保证（benchmark runner 默认 legacy 资格门，冻结归档口径）。")
	fmt.Fprintln(&b, "- **实跑（真实模型）对照单独披露**：确定性 replay 不能代表真实模型的采样噪声，两者必须分开看。")
	if live == nil {
		fmt.Fprintln(&b, "  - 本次未提供实跑对照（`-live-diff`）——报告只覆盖确定性 replay，不代表真实模型逐字一致。")
	} else {
		fmt.Fprintf(&b, "  - 实跑对照：model=%s，temperature=%.2f，rows=%d\n", live.Model, live.Temperature, live.Rows)
		fmt.Fprintf(&b, "  - core 投影（action/answer_credit/evidence_refs/signals/double_sided）：diff=%d/%d\n", live.CoreDiffCount, live.Rows)
		fmt.Fprintf(&b, "  - full 投影（core + 自由文本 answer/citations/metrics）：diff=%d/%d —— 采样差异如实列出，不冒充逐字一致\n",
			live.FullDiffCount, live.Rows)
		counts := map[string]int{}
		for _, r := range live.FullDiff {
			for _, f := range r.Fields {
				counts[f]++
			}
		}
		if len(counts) > 0 {
			parts := make([]string, 0, len(counts))
			for _, f := range []string{"answer", "citations", "metrics", "error", "finish_reason"} {
				if n, ok := counts[f]; ok {
					parts = append(parts, fmt.Sprintf("%s=%d", f, n))
				}
			}
			fmt.Fprintf(&b, "  - 差异字段分布：%s\n", strings.Join(parts, ", "))
		}
		if live.Note != "" {
			fmt.Fprintf(&b, "  - note: %s\n", live.Note)
		}
	}
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "## 6. Fuse V0 与遗留边界")
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "- `[beta] fuse_v0=false` 保持默认关；shadow 只写 manifest，不参与检索/排序/答案。")
	fmt.Fprintln(&b, "- λ 离线扫描由 `qaq-bench gov-metrics -server ...` 产出；Freshness 不进 Fuse，UNKNOWN/NOT_COVERED 中性。")
	fmt.Fprintln(&b, "- 距离是 Git 版本间隔，不是代码依赖图；changed_loc_distance 在“anchor=最后实质变更”定义下为 0。")
	fmt.Fprintln(&b, "- `release_distance` = 到**最近可达 release tag** 的 commit 间隔（只算 release tag，方向记 provenance）；`metric_version=git-distance-v2`。")
	fmt.Fprintln(&b, "- 人工标签为本地人工复核样本，不是企业审批或永久 STABLE 授权；V0 不做自动 GC。")
	return b.String()
}

func writeRateRow(b *strings.Builder, name string, m gov.RateMetric) {
	rateText := "null"
	if m.Rate != nil {
		rateText = fmt.Sprintf("%.4f", *m.Rate)
	}
	fmt.Fprintf(b, "| %s | %d/%d | %s |\n", name, m.N, m.Total, rateText)
}

func writeJSONAtomic(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return writeTextAtomic(path, string(data)+"\n")
}

func writeTextAtomic(path, text string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".qaq-gov-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer func() { _ = tmp.Close(); _ = os.Remove(tmpPath) }()
	if _, err := tmp.WriteString(text); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, path)
}

func emit(v any) {
	data, _ := json.Marshal(v)
	fmt.Println(string(data))
}

func emitErr(err error) {
	data, _ := json.Marshal(map[string]any{"error": map[string]any{"code": "error", "message": err.Error()}})
	fmt.Fprintln(os.Stderr, string(data))
}
