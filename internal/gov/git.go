package gov

import (
	"bufio"
	"bytes"
	"fmt"
	"math/bits"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Yorha9e/qaq-agent/internal/model"
)

// TimelineEvent 是本地 Git 时间线的一条可审计事件。
// Tags 保留所有 tag；Release 只标记符合 release 命名约定的 tag。
type TimelineEvent struct {
	Repo      string   `json:"repo,omitempty"`
	Commit    string   `json:"commit"`
	Parents   []string `json:"parents"`
	Timestamp int64    `json:"timestamp"`
	Merge     bool     `json:"merge"`
	Subject   string   `json:"subject,omitempty"`
	Tags      []string `json:"tags,omitempty"`
	Release   bool     `json:"release,omitempty"`
}

// MergeDiffMode 控制 anchor 扫描时的 merge diff 语义。
//
//	MergeDiffAuto —— 有 `--diff-merges=first-parent`（Git ≥ 2.31）就用它；
//	                  否则回退到 `compat-first-parent`（`-m` + 只取第一份 diff）。
//	MergeDiffFirstParent —— 强制 `--diff-merges=first-parent`。
//	MergeDiffCompatFirstParent —— 强制 `-m` 兼容路径（老 Git 也能得到同样的
//	                  「merge 相对第一父提交」的 diff 语义）。
type MergeDiffMode string

const (
	MergeDiffAuto              MergeDiffMode = "auto"
	MergeDiffFirstParent       MergeDiffMode = "first-parent"
	MergeDiffCompatFirstParent MergeDiffMode = "compat-first-parent"
)

// DefaultAncestorBitsetBudgetBytes 是祖先位集的内存预算上限（默认 512 MiB）。
// 超出预算 → fail-closed 报错，**不做静默近似**（近似会让 commit_distance 失真）。
const DefaultAncestorBitsetBudgetBytes int64 = 512 << 20

// GitCollectOptions 是 collector 的注册信息；调用方不能直接传最终 Trust 分。
type GitCollectOptions struct {
	RepoPath     string
	ProjectID    string
	SourceSystem string
	SourceType   string
	Scope        string
	QueryProject string
	Owner        string
	// MergeDiffMode 覆盖 merge diff 语义（默认 auto）。
	MergeDiffMode MergeDiffMode
	// MaxAncestorBytes 覆盖祖先位集内存预算（0=DefaultAncestorBitsetBudgetBytes）。
	MaxAncestorBytes int64
}

// GitCollection 是一次全量 collect 的产物。Timeline 与 Manifest 分文件保存，
// 避免把 25k 条时间线事件塞进每一份文档记录。
type GitCollection struct {
	Manifests    []Manifest
	Timeline     []TimelineEvent
	Head         string
	Branch       string
	CommitCount  int
	TagCount     int
	MergeCount   int
	ReleaseCount int
	DocCount     int
	CoveredDocs  int
	DurationMS   int64
}

var releaseTagRE = regexp.MustCompile(`(?i)(^v?\d|^release[-_/]?|^rel[-_/]?|[-_/]v?\d+\.\d+)`)

// IsReleaseTag 用保守、可解释的命名约定识别 release；其他 tag 仍保留在 Timeline。
func IsReleaseTag(tag string) bool { return releaseTagRE.MatchString(strings.TrimSpace(tag)) }

// IsDocumentPath 只覆盖文本文档；二进制与代码文件不冒充文档。
func IsDocumentPath(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".md", ".markdown", ".mdx", ".rst", ".txt", ".adoc":
		return true
	default:
		return false
	}
}

// CollectGit 全量读取默认分支可达历史。性能关键是：
//   - 所有文档的 anchor 由一次 git log --name-only 流式扫描得到；
//   - commit_distance 由提交 DAG 的祖先位集精确计算（N - ancestors(anchor)）；
//   - release_distance 直接检查 tag commit 是否在 anchor..HEAD。
//
// 因此不会对 5k 文档逐个启动 git log/rev-list。
func CollectGit(opts GitCollectOptions) (GitCollection, error) {
	started := time.Now()
	out := GitCollection{}
	if strings.TrimSpace(opts.RepoPath) == "" {
		return out, fmt.Errorf("gov: repo path required")
	}
	if opts.ProjectID == "" {
		opts.ProjectID = "project:beta-gov"
	}
	if opts.SourceSystem == "" {
		opts.SourceSystem = "local_git"
	}
	if opts.SourceType == "" {
		opts.SourceType = model.SourceProjectDoc
	}
	if opts.Scope == "" {
		opts.Scope = opts.ProjectID
	}
	if opts.QueryProject == "" {
		opts.QueryProject = strings.TrimPrefix(opts.ProjectID, model.ScopeProjPfx)
	}

	inside, err := gitOutput(opts.RepoPath, "rev-parse", "--is-inside-work-tree")
	if err != nil || strings.TrimSpace(string(inside)) != "true" {
		return out, fmt.Errorf("gov: %s is not a Git work tree: %w", opts.RepoPath, err)
	}
	head, err := gitOutput(opts.RepoPath, "rev-parse", "HEAD")
	if err != nil {
		return out, err
	}
	out.Head = strings.TrimSpace(string(head))
	branch, branchErr := gitOutput(opts.RepoPath, "symbolic-ref", "--quiet", "--short", "HEAD")
	if branchErr == nil {
		out.Branch = strings.TrimSpace(string(branch))
	} else {
		out.Branch = "detached"
	}

	// 1) 提交 DAG（topo-order 保证父提交排在子提交之后）。
	logArgs := []string{"log", "--topo-order", "--parents", "--format=%H%x00%P%x00%ct%x00%s", out.Head}
	logData, err := gitOutput(opts.RepoPath, logArgs...)
	if err != nil {
		return out, err
	}
	out.Timeline, err = parseTimeline(logData)
	if err != nil {
		return out, err
	}
	out.CommitCount = len(out.Timeline)
	if out.CommitCount == 0 {
		return out, fmt.Errorf("gov: empty Git timeline")
	}
	for i := range out.Timeline {
		out.Timeline[i].Repo = opts.RepoPath
	}
	commitIndex := make(map[string]int, out.CommitCount)
	for i := range out.Timeline {
		commitIndex[out.Timeline[i].Commit] = i
		if len(out.Timeline[i].Parents) > 1 {
			out.MergeCount++
		}
	}

	// 2) tags / releases：annotated tag 使用 peeled commit。
	tagData, err := gitOutput(opts.RepoPath, "for-each-ref", "--format=%(refname:short)%00%(*objectname)%00%(objectname)%00%(creatordate:unix)", "refs/tags")
	if err != nil {
		return out, err
	}
	tagCommits, err := parseTags(tagData, commitIndex, out.Timeline)
	if err != nil {
		return out, err
	}
	out.TagCount = len(tagCommits)
	for _, tc := range tagCommits {
		if tc.release {
			out.ReleaseCount++
		}
	}

	// 3) HEAD 文档集合。
	docData, err := gitOutput(opts.RepoPath, "ls-tree", "-r", "--name-only", "-z", out.Head)
	if err != nil {
		return out, err
	}
	docSet := make(map[string]struct{})
	for _, raw := range bytes.Split(docData, []byte{0}) {
		p := strings.TrimSpace(strings.ReplaceAll(string(raw), "\\", "/"))
		if p != "" && IsDocumentPath(p) {
			docSet[p] = struct{}{}
		}
	}
	docPaths := make([]string, 0, len(docSet))
	for p := range docSet {
		docPaths = append(docPaths, p)
	}
	sort.Strings(docPaths)
	out.DocCount = len(docPaths)

	// 4) 一次流式 log 找出每份文档最后一次实质变更。
	anchors, diffSemantics, err := collectAnchors(opts.RepoPath, out.Head, docSet, opts.MergeDiffMode)
	if err != nil {
		return out, err
	}

	// 5) 祖先位集：N=25,877 时约 80 MiB，时间远低于逐文档 Git 调用。
	ancestors, ancestorCounts, err := buildAncestorSets(out.Timeline, commitIndex, opts.MaxAncestorBytes)
	if err != nil {
		return out, err
	}

	out.Manifests = make([]Manifest, 0, len(docPaths))
	for _, docPath := range docPaths {
		m := NewManifest(opts.ProjectID, opts.SourceSystem, opts.RepoPath, docPath)
		m.Owner = opts.Owner
		if m.Owner == "" {
			m.Owner = CoverageNotCovered
		}
		m.SourceType = opts.SourceType
		m.HeadCommit = out.Head
		m.DocVersion = CoverageNotCovered
		anchor := anchors[docPath]
		anchorState := model.AnchorUnknown
		if anchor != "" {
			if _, ok := commitIndex[anchor]; ok {
				anchorState = model.AnchorResolved
				m.AnchorCommit = anchor
				m.DocVersion = anchor
			}
		}
		m.Trust = ComputeTrust(TrustInput{
			SourceType: opts.SourceType, EntryScope: opts.Scope,
			QueryProject: opts.QueryProject, AnchorState: anchorState,
		})
		m.Provenance.Raw["repo.head"] = out.Head
		m.Provenance.Raw["repo.branch"] = out.Branch
		m.Provenance.Raw["doc.anchor_commit"] = valueOrNotCovered(anchor)
		m.Provenance.Raw["doc.source_type"] = opts.SourceType
		m.Provenance.Raw["doc.scope"] = opts.Scope
		m.Provenance.Derived["trust"] = TrustMappingVersion
		m.Provenance.Derived["trust_basis"] = TrustBasisStaticAudit
		m.Provenance.Derived["liveness"] = "machine-git-distance-v1"

		if idx, ok := commitIndex[anchor]; ok && anchor != "" {
			commitDistance := out.CommitCount - ancestorCounts[idx]
			changedLOC := 0 // anchor 是该路径最后一次实质变更；anchor..HEAD 的该路径 diff 必为 0。
			// release_distance：到**最近可达 release tag** 的 commit 间隔（只算 release tag）。
			// 口径 = git rev-list --count older..newer 的 commit 数（含新端、不含旧端）。
			releasePtr, releaseDir, releaseNote := releaseDistanceTo(ancestors, ancestorCounts, idx, tagCommits)
			wall := out.Timeline[0].Timestamp - out.Timeline[idx].Timestamp
			m.Freshness = Freshness{
				AnchorCommit: anchor, HeadCommit: out.Head,
				CommitDistance: &commitDistance, ChangedLOCDistance: &changedLOC,
				ReleaseDistance: releasePtr, WallTimeDistance: &wall,
				FreshnessCoverage: CoverageCovered, MetricVersion: FreshnessMetricVersion,
			}
			m.Liveness = EvaluateMachineLiveness(LivenessInput{
				Covered: true, Active: true, AnchorState: anchorState,
				CommitDistance: &commitDistance,
			})
			m.Provenance.Raw["freshness.commit_distance"] = "git-ancestor-set-v1"
			m.Provenance.Raw["freshness.changed_loc_distance"] = "git-diff(anchor,HEAD,path)=0:last-change-anchor"
			m.Provenance.Raw["freshness.release_distance"] = releaseNote
			m.Provenance.Raw["freshness.release_distance_dir"] = releaseDir
			m.Provenance.Raw["freshness.diff_semantics"] = diffSemantics
			out.CoveredDocs++
		} else {
			m.Freshness.AnchorCommit = CoverageNotCovered
			m.Freshness.HeadCommit = out.Head
			m.Liveness = EvaluateMachineLiveness(LivenessInput{})
			m.Provenance.Raw["freshness"] = "NOT_COVERED:no_path_history"
		}
		if err := m.Normalize(); err != nil {
			return out, fmt.Errorf("gov: normalize %s: %w", docPath, err)
		}
		out.Manifests = append(out.Manifests, m)
	}
	out.DurationMS = time.Since(started).Milliseconds()
	return out, nil
}

// CollectFilesWithoutGit 对非 Git 目录生成显式 NOT_COVERED 记录；绝不伪造距离。
func CollectFilesWithoutGit(root, projectID string) ([]Manifest, error) {
	if strings.TrimSpace(root) == "" {
		return nil, fmt.Errorf("gov: repo path required")
	}
	if projectID == "" {
		projectID = "project:beta-gov"
	}
	var manifests []Manifest
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		if !IsDocumentPath(d.Name()) {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = strings.ReplaceAll(rel, "\\", "/")
		m := NewManifest(projectID, "local_files", root, rel)
		m.SourceType = model.SourceProjectDoc
		m.DocVersion = CoverageNotCovered
		m.Trust = ComputeTrust(TrustInput{SourceType: m.SourceType, EntryScope: projectID, QueryProject: strings.TrimPrefix(projectID, "project:"), AnchorState: model.AnchorUnknown})
		m.Provenance.Raw["repo.head"] = "NOT_COVERED:not_a_git_worktree"
		m.Provenance.Raw["freshness"] = "NOT_COVERED:not_a_git_worktree"
		m.Provenance.Derived["trust"] = TrustMappingVersion
		if err := m.Normalize(); err != nil {
			return err
		}
		manifests = append(manifests, m)
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(manifests, func(i, j int) bool { return manifests[i].DocPath < manifests[j].DocPath })
	return manifests, nil
}

func parseTimeline(data []byte) ([]TimelineEvent, error) {
	lines := bytes.Split(data, []byte{'\n'})
	out := make([]TimelineEvent, 0, len(lines))
	for i, raw := range lines {
		line := strings.TrimSuffix(string(raw), "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		parts := strings.SplitN(line, "\x00", 4)
		if len(parts) != 4 || len(parts[0]) != 40 {
			return nil, fmt.Errorf("gov: parse timeline line %d", i+1)
		}
		ts, err := strconv.ParseInt(parts[2], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("gov: parse timeline timestamp line %d: %w", i+1, err)
		}
		var parents []string
		if p := strings.TrimSpace(parts[1]); p != "" {
			parents = strings.Fields(p)
		}
		out = append(out, TimelineEvent{Commit: parts[0], Parents: parents, Timestamp: ts, Merge: len(parents) > 1, Subject: parts[3]})
	}
	return out, nil
}

type tagCommit struct {
	commitIndex int
	release     bool
}

func parseTags(data []byte, index map[string]int, timeline []TimelineEvent) ([]tagCommit, error) {
	var out []tagCommit
	for i, raw := range bytes.Split(data, []byte{'\n'}) {
		line := strings.TrimSuffix(string(raw), "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		parts := strings.SplitN(line, "\x00", 4)
		if len(parts) != 4 {
			return nil, fmt.Errorf("gov: parse tag line %d", i+1)
		}
		commit := parts[1]
		if commit == "" {
			commit = parts[2]
		}
		idx, ok := index[commit]
		if !ok {
			continue // tag 不在 HEAD 可达历史，不进入 Freshness 分母。
		}
		release := IsReleaseTag(parts[0])
		timeline[idx].Tags = append(timeline[idx].Tags, parts[0])
		if release {
			timeline[idx].Release = true
		}
		out = append(out, tagCommit{commitIndex: idx, release: release})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].commitIndex < out[j].commitIndex })
	return out, nil
}

// releaseDistanceTo 计算 anchor 到**最近可达 release tag** 的 commit 间隔。
//
// 口径（metric_version=git-distance-v2）：
//   - 只统计 release tag（普通 tag 不计入）；
//   - “最近”= 时间线上最接近 HEAD 的那个 release tag；
//   - 间隔 = git rev-list --count older..newer 的 commit 数（含新端、不含旧端）；
//   - 没有可达 release tag、或 anchor 与该 tag 在 DAG 上不可比 → NOT_COVERED（nil）。
//
// 返回 (距离指针, 方向, 口径说明)。
func releaseDistanceTo(ancestors []uint64, counts []int, anchorIdx int, tags []tagCommit) (*int, string, string) {
	words := 0
	if len(counts) > 0 {
		words = (len(counts) + 63) / 64
	}
	nearest := -1
	for _, tc := range tags {
		if !tc.release || tc.commitIndex < 0 {
			continue
		}
		// 时间线是 topo-order（最新在前，索引最小）→ 索引最小者才是「最近」的 release。
		if nearest < 0 || tc.commitIndex < nearest {
			nearest = tc.commitIndex
		}
	}
	if nearest < 0 {
		return nil, CoverageNotCovered, "NOT_COVERED:no_reachable_release_tag"
	}
	switch {
	case ancestorContainsInLine(ancestors, words, anchorIdx, nearest):
		// release tag 在 anchor 之前：距上次 release 有多少个 commit。
		d := counts[anchorIdx] - counts[nearest]
		return &d, "anchor_after_release", "git-rev-list-count(nearest_release_tag..anchor)-v2"
	case ancestorContainsInLine(ancestors, words, nearest, anchorIdx):
		// anchor 在 release tag 之前：文档改动早于最近一次 release。
		d := counts[nearest] - counts[anchorIdx]
		return &d, "anchor_before_release", "git-rev-list-count(anchor..nearest_release_tag)-v2"
	default:
		return nil, CoverageNotCovered, "NOT_COVERED:release_tag_not_comparable_with_anchor"
	}
}

// collectAnchors 一次流式 log 找出每份文档最后一次实质变更（anchor）。
//
// merge diff 语义（§F5）：
//   - Git ≥ 2.31：`--diff-merges=first-parent` —— merge 的 diff 相对**第一父提交**，
//     被合并进来的改动会正确归到 merge commit。
//   - 老 Git 回退：`-m`（merge 对每个父提交各出一份 diff）+ **只取第一份**，
//     与 `--diff-merges=first-parent` 语义等价（否则 merge 的改动不可见，
//     anchor/commit_distance/changed_loc 会失真）。
//
// 返回 (anchor 表, 实际使用的 diff 语义说明)。
func collectAnchors(repo, head string, docs map[string]struct{}, mode MergeDiffMode) (map[string]string, string, error) {
	anchors := make(map[string]string, len(docs))
	compat := false
	switch mode {
	case MergeDiffFirstParent:
		// 强制：Git 不支持会在下面报错。
	case MergeDiffCompatFirstParent:
		compat = true
	default: // auto
		if !gitSupportsDiffMerges(repo, head) {
			compat = true
		}
	}
	base := []string{"log", "--topo-order", "--format=%x00%H%x00", "--name-only",
		"--diff-filter=ACDMRTUXB", "-M"}
	semantics := "git-log:--diff-merges=first-parent"
	if compat {
		base = append(base, "-m")
		semantics = "git-log:-m(first-diff-block-only)=first-parent-compatible"
	} else {
		base = append(base, "--diff-merges=first-parent")
	}
	base = append(base, head, "--", ".")

	current := ""
	block := 0
	err := streamGitLines(repo, base, func(line string) error {
		line = strings.TrimSuffix(line, "\r")
		if strings.HasPrefix(line, "\x00") {
			parts := strings.SplitN(strings.TrimPrefix(line, "\x00"), "\x00", 2)
			hash := ""
			if len(parts) > 0 {
				hash = parts[0]
			}
			if hash == current {
				block++ // `-m` 下同一 merge 会按父提交重复出 diff：只认第一份。
			} else {
				current, block = hash, 0
			}
			return nil
		}
		if current == "" || line == "" || block > 0 {
			return nil
		}
		if _, ok := docs[line]; ok {
			if _, exists := anchors[line]; !exists {
				anchors[line] = current
			}
		}
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	return anchors, semantics, nil
}

// gitSupportsDiffMerges 探测当前 Git 是否支持 `--diff-merges=first-parent`（Git ≥ 2.31）。
func gitSupportsDiffMerges(repo, head string) bool {
	_, err := gitOutput(repo, "log", "-1", "--diff-merges=first-parent", "--format=%H", head)
	return err == nil
}

// buildAncestorSets 计算每个 commit 的祖先位集与祖先数。
//
// 内存预算（§F13）：位集大小 = N * ceil(N/64) * 8 字节（O(N²)）。
// 超过 maxBytes → **fail-closed 报错**，不做静默近似（近似会让 commit_distance 失真）。
func buildAncestorSets(timeline []TimelineEvent, index map[string]int, maxBytes int64) ([]uint64, []int, error) {
	n := len(timeline)
	if n == 0 {
		return nil, nil, fmt.Errorf("gov: empty timeline")
	}
	words := (n + 63) / 64
	if words <= 0 || n > int(^uint(0)>>1)/words {
		return nil, nil, fmt.Errorf("gov: timeline too large")
	}
	if maxBytes <= 0 {
		maxBytes = DefaultAncestorBitsetBudgetBytes
	}
	need := int64(n) * int64(words) * 8
	if need > maxBytes {
		return nil, nil, fmt.Errorf("gov: ancestor bitset needs %d bytes for %d commits, budget is %d bytes: "+
			"超出内存预算，fail-closed（不静默近似；请拆分仓库或调大 MaxAncestorBytes）", need, n, maxBytes)
	}
	set := make([]uint64, n*words)
	counts := make([]int, n)
	for i := n - 1; i >= 0; i-- {
		off := i * words
		for _, parent := range timeline[i].Parents {
			p, ok := index[parent]
			if !ok {
				return nil, nil, fmt.Errorf("gov: parent %s missing from timeline", parent)
			}
			if p <= i {
				return nil, nil, fmt.Errorf("gov: timeline is not child-before-parent at %s", timeline[i].Commit)
			}
			poff := p * words
			for w := 0; w < words; w++ {
				set[off+w] |= set[poff+w]
			}
		}
		set[off+i/64] |= uint64(1) << uint(i%64)
		count := 0
		for w := 0; w < words; w++ {
			count += bits.OnesCount64(set[off+w])
		}
		counts[i] = count
	}
	return set, counts, nil
}

func ancestorContainsInLine(set []uint64, words, ancestor, commit int) bool {
	return set[ancestor*words+commit/64]&(uint64(1)<<uint(commit%64)) != 0
}

func valueOrNotCovered(v string) string {
	if strings.TrimSpace(v) == "" {
		return CoverageNotCovered
	}
	return v
}

func gitOutput(repo string, args ...string) ([]byte, error) {
	all := append([]string{"-C", repo, "-c", "core.quotepath=false"}, args...)
	cmd := exec.Command("git", all...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return nil, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, msg)
		}
		return nil, fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return out, nil
}

func streamGitLines(repo string, args []string, fn func(string) error) error {
	all := append([]string{"-C", repo, "-c", "core.quotepath=false"}, args...)
	cmd := exec.Command("git", all...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	scanErr := error(nil)
	for sc.Scan() {
		if err := fn(sc.Text()); err != nil {
			scanErr = err
			break
		}
	}
	if scanErr == nil {
		scanErr = sc.Err()
	}
	waitErr := cmd.Wait()
	if scanErr != nil {
		return scanErr
	}
	if waitErr != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), waitErr, msg)
		}
		return fmt.Errorf("git %s: %w", strings.Join(args, " "), waitErr)
	}
	return nil
}
