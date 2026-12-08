package gov

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestCollectGitDistancesTimelineAndReopen(t *testing.T) {
	repo := newGitRepo(t)
	writeFile(t, repo, "docs/a.md", "a v1\n")
	commitAt(t, repo, "2024-01-01T00:00:00Z", "docs a v1")
	runGit(t, repo, "tag", "v1.0.0")
	writeFile(t, repo, "code.go", "package code\n")
	commitAt(t, repo, "2024-01-02T00:00:00Z", "code 1")
	writeFile(t, repo, "docs/b.md", "b v1\n")
	commitAt(t, repo, "2024-01-03T00:00:00Z", "docs b v1")
	writeFile(t, repo, "docs/a.md", "a v2\n")
	commitAt(t, repo, "2024-01-04T00:00:00Z", "docs a v2")
	runGit(t, repo, "tag", "v1.1.0")
	writeFile(t, repo, "code.go", "package code\n// 2\n")
	commitAt(t, repo, "2024-01-05T00:00:00Z", "code 2")
	runGit(t, repo, "tag", "v1.2.0")

	got, err := CollectGit(GitCollectOptions{RepoPath: repo, ProjectID: "project:beta-gov"})
	if err != nil {
		t.Fatal(err)
	}
	if got.CommitCount != 5 || got.DocCount != 2 || got.CoveredDocs != 2 || got.TagCount != 3 || got.ReleaseCount != 3 {
		t.Fatalf("collection counts wrong: %+v", got)
	}
	if len(got.Timeline) != 5 || got.Timeline[0].Commit != got.Head {
		t.Fatalf("timeline head/order wrong: %+v", got.Timeline)
	}
	byPath := map[string]Manifest{}
	for _, m := range got.Manifests {
		byPath[m.DocPath] = m
	}
	a := byPath["docs/a.md"]
	if a.AnchorCommit == "" || a.Freshness.CommitDistance == nil || *a.Freshness.CommitDistance != 1 {
		t.Fatalf("a commit distance wrong: %+v", a.Freshness)
	}
	if a.Freshness.ReleaseDistance == nil || *a.Freshness.ReleaseDistance != 1 {
		t.Fatalf("a release distance wrong: %+v", a.Freshness)
	}
	b := byPath["docs/b.md"]
	if b.Freshness.CommitDistance == nil || *b.Freshness.CommitDistance != 2 {
		t.Fatalf("b commit distance wrong: %+v", b.Freshness)
	}
	if b.Freshness.ReleaseDistance == nil || *b.Freshness.ReleaseDistance != 2 {
		t.Fatalf("b release distance wrong: %+v", b.Freshness)
	}
	for _, m := range got.Manifests {
		if m.Freshness.ChangedLOCDistance == nil || *m.Freshness.ChangedLOCDistance != 0 {
			t.Fatalf("last-change anchor must have zero subsequent path LOC: %+v", m.Freshness)
		}
		if !m.Trust.Computable() || m.Trust.TrustExplanation == "" || m.Liveness.State == StateNotCovered {
			t.Fatalf("covered manifest incomplete: %+v", m)
		}
	}

	path := filepath.Join(t.TempDir(), "gov.jsonl")
	if err := WriteManifestJSONL(path, got.Manifests); err != nil {
		t.Fatal(err)
	}
	reopened, err := LoadManifestJSONL(path)
	if err != nil || len(reopened) != 2 {
		t.Fatalf("reopen failed: %v %+v", err, reopened)
	}
	if reopened[0].SchemaVersion != SchemaVersion || reopened[0].Freshness.MetricVersion != FreshnessMetricVersion {
		t.Fatalf("reopen shape wrong: %+v", reopened[0])
	}
}

func TestCollectGitMergeAndNoGitCoverage(t *testing.T) {
	repo := newGitRepo(t)
	writeFile(t, repo, "README.md", "base\n")
	commitAt(t, repo, "2024-02-01T00:00:00Z", "base")
	runGit(t, repo, "checkout", "-b", "feature")
	writeFile(t, repo, "docs/feature.md", "feature\n")
	commitAt(t, repo, "2024-02-02T00:00:00Z", "feature doc")
	runGit(t, repo, "checkout", "-")
	writeFile(t, repo, "code.go", "package code\n")
	commitAt(t, repo, "2024-02-03T00:00:00Z", "main code")
	runGit(t, repo, "merge", "--no-ff", "feature", "-m", "merge feature")
	got, err := CollectGit(GitCollectOptions{RepoPath: repo, ProjectID: "project:beta-gov"})
	if err != nil {
		t.Fatal(err)
	}
	if got.MergeCount != 1 || got.CoveredDocs != 2 {
		t.Fatalf("merge/coverage wrong: %+v", got)
	}

	plain := t.TempDir()
	writeFile(t, plain, "docs/plain.md", "plain\n")
	manifests, err := CollectFilesWithoutGit(plain, "project:beta-gov")
	if err != nil || len(manifests) != 1 {
		t.Fatalf("non-git collect: %v %+v", err, manifests)
	}
	if manifests[0].Freshness.FreshnessCoverage != CoverageNotCovered || manifests[0].Liveness.State != StateNotCovered || manifests[0].Freshness.CommitDistance != nil {
		t.Fatalf("non-git must be explicitly NOT_COVERED: %+v", manifests[0])
	}
}

func TestCollectCorpusAndNormalizeRejectsFinalScore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "corpus.jsonl")
	writeFile(t, path, "", `{"doc_id":"d1","source_type":"confluence","title":"Policy","content":"x"}`+"\n"+`{"doc_id":"d2","source_type":"slack","title":"Chat","content":"y"}`+"\n")
	manifests, err := CollectCorpusJSONL(path, "project:beta-gov")
	if err != nil || len(manifests) != 2 {
		t.Fatalf("corpus: %v %+v", err, manifests)
	}
	if manifests[0].DocPath != "confluence/d1.md" || manifests[0].Trust.Auth != 1 || manifests[1].Trust.Auth != 0.5 {
		t.Fatalf("registry mapping wrong: %+v", manifests)
	}
	if manifests[0].Freshness.FreshnessCoverage != CoverageNotCovered || manifests[0].Liveness.State != StateNotCovered {
		t.Fatalf("corpus freshness must not be faked: %+v", manifests[0])
	}
	manifests[0].Trust.TrustScore = 99
	if err := manifests[0].Normalize(); err != nil {
		t.Fatal(err)
	}
	if manifests[0].Trust.TrustScore > 1 || strings.Contains(manifests[0].Trust.TrustExplanation, "99") {
		t.Fatalf("uploaded final score trusted: %+v", manifests[0].Trust)
	}
}

func TestManifestJSONLConcurrentAtomicReads(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gov.jsonl")
	initial := NewManifest("project:beta-gov", "local_git", "r", "docs/initial.md")
	if err := WriteManifestJSONL(path, []Manifest{initial}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errCh := make(chan error, 2)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			m := NewManifest("project:beta-gov", "local_git", "r", fmt.Sprintf("docs/%02d.md", i))
			if err := WriteManifestJSONL(path, []Manifest{m}); err != nil {
				errCh <- err
				return
			}
		}
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			ms, err := LoadManifestJSONL(path)
			if err != nil || len(ms) != 1 {
				errCh <- fmt.Errorf("atomic read %d: len=%d err=%v", i, len(ms), err)
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
}

func TestCollectGitUnicodePathAndPrefixedReleaseTag(t *testing.T) {
	repo := newGitRepo(t)
	writeFile(t, repo, "docs/说明.txt", "中文文档\n")
	commitAt(t, repo, "2024-03-01T00:00:00Z", "unicode doc")
	runGit(t, repo, "tag", "dsh-v1.0.0")
	got, err := CollectGit(GitCollectOptions{RepoPath: repo, ProjectID: "project:beta-gov"})
	if err != nil {
		t.Fatal(err)
	}
	if got.DocCount != 1 || got.CoveredDocs != 1 || got.ReleaseCount != 1 || got.TagCount != 1 {
		t.Fatalf("unicode/release classification wrong: %+v", got)
	}
	if got.Manifests[0].DocPath != "docs/说明.txt" || got.Manifests[0].Freshness.ReleaseDistance == nil || *got.Manifests[0].Freshness.ReleaseDistance != 0 {
		t.Fatalf("unicode manifest wrong: %+v", got.Manifests[0])
	}
}

func TestIsReleaseTag(t *testing.T) {
	for _, tag := range []string{"v1.2.3", "release-2026-01", "dsh-v0.2.1-rc.1"} {
		if !IsReleaseTag(tag) {
			t.Fatalf("%q should be release", tag)
		}
	}
	if IsReleaseTag("nightly") {
		t.Fatal("nightly must not be release")
	}
}

// TestReleaseDistanceIsIntervalToNearestReleaseTag 覆盖 §F4：
// release_distance 是「到最近可达 release tag 的 commit 间隔」，
// **不是** anchor..HEAD 的 tag 数；且只统计 release tag。
func TestReleaseDistanceIsIntervalToNearestReleaseTag(t *testing.T) {
	repo := newGitRepo(t)
	writeFile(t, repo, "docs/a.md", "a v1\n")
	commitAt(t, repo, "2024-04-01T00:00:00Z", "docs a v1")
	runGit(t, repo, "tag", "v1.0.0") // release
	writeFile(t, repo, "code.go", "package code\n")
	commitAt(t, repo, "2024-04-02T00:00:00Z", "code 1")
	writeFile(t, repo, "code.go", "package code\n// 2\n")
	commitAt(t, repo, "2024-04-03T00:00:00Z", "code 2")
	writeFile(t, repo, "code.go", "package code\n// 3\n")
	commitAt(t, repo, "2024-04-04T00:00:00Z", "code 3")
	runGit(t, repo, "tag", "nightly-2024-04-04") // 非 release：不得计入
	writeFile(t, repo, "docs/b.md", "b v1\n")
	commitAt(t, repo, "2024-04-05T00:00:00Z", "docs b v1")

	got, err := CollectGit(GitCollectOptions{RepoPath: repo, ProjectID: "project:beta-gov"})
	if err != nil {
		t.Fatal(err)
	}
	if got.ReleaseCount != 1 || got.TagCount != 2 {
		t.Fatalf("release/tag 分类错：%+v", got)
	}
	byPath := map[string]Manifest{}
	for _, m := range got.Manifests {
		byPath[m.DocPath] = m
	}
	// docs/a.md 的 anchor 是第 1 个 commit；最近 release tag 也在那里 → 间隔 0。
	a := byPath["docs/a.md"]
	if a.Freshness.ReleaseDistance == nil || *a.Freshness.ReleaseDistance != 0 {
		t.Fatalf("a release distance 应为 0（anchor 就是 release）：%+v", a.Freshness)
	}
	// docs/b.md 的 anchor 是最后一个 commit；距最近 release 有 4 个 commit。
	b := byPath["docs/b.md"]
	if b.Freshness.ReleaseDistance == nil || *b.Freshness.ReleaseDistance != 4 {
		t.Fatalf("b release distance 应为 4（commit 间隔，不是 tag 数）：%+v", b.Freshness)
	}
	if b.Provenance.Raw["freshness.release_distance_dir"] != "anchor_after_release" {
		t.Fatalf("release 方向没记进 provenance：%+v", b.Provenance.Raw)
	}
	if b.Freshness.MetricVersion != FreshnessMetricVersion {
		t.Fatalf("metric_version 必须是当前口径：%+v", b.Freshness)
	}
}

// TestMergeDiffFallbackMatchesFirstParent 覆盖 §F5：
// 老 Git（无 --diff-merges=first-parent）走 `-m` 兼容路径时，
// anchor/commit_distance 必须与 first-parent 语义**逐字一致**。
func TestMergeDiffFallbackMatchesFirstParent(t *testing.T) {
	repo := newGitRepo(t)
	writeFile(t, repo, "README.md", "base\n")
	commitAt(t, repo, "2024-05-01T00:00:00Z", "base")
	runGit(t, repo, "checkout", "-b", "feature")
	writeFile(t, repo, "docs/feature.md", "feature\n")
	commitAt(t, repo, "2024-05-02T00:00:00Z", "feature doc")
	runGit(t, repo, "checkout", "-")
	writeFile(t, repo, "code.go", "package code\n")
	commitAt(t, repo, "2024-05-03T00:00:00Z", "main code")
	runGit(t, repo, "merge", "--no-ff", "feature", "-m", "merge feature")

	fp, err := CollectGit(GitCollectOptions{RepoPath: repo, ProjectID: "project:beta-gov", MergeDiffMode: MergeDiffFirstParent})
	if err != nil {
		t.Fatal(err)
	}
	compat, err := CollectGit(GitCollectOptions{RepoPath: repo, ProjectID: "project:beta-gov", MergeDiffMode: MergeDiffCompatFirstParent})
	if err != nil {
		t.Fatal(err)
	}
	if len(fp.Manifests) != len(compat.Manifests) {
		t.Fatalf("两种 merge 语义产出条数不同：%d vs %d", len(fp.Manifests), len(compat.Manifests))
	}
	for i := range fp.Manifests {
		a, b := fp.Manifests[i], compat.Manifests[i]
		if a.DocPath != b.DocPath {
			t.Fatalf("doc 顺序不同：%s vs %s", a.DocPath, b.DocPath)
		}
		if a.AnchorCommit != b.AnchorCommit {
			t.Fatalf("%s anchor 不一致：%s vs %s", a.DocPath, a.AnchorCommit, b.AnchorCommit)
		}
		if a.Freshness.CommitDistance == nil || b.Freshness.CommitDistance == nil ||
			*a.Freshness.CommitDistance != *b.Freshness.CommitDistance {
			t.Fatalf("%s commit_distance 不一致：%+v vs %+v", a.DocPath, a.Freshness, b.Freshness)
		}
	}
	// merge 带进来的文档必须归到 merge commit（first-parent 语义）。
	byPath := map[string]Manifest{}
	for _, m := range fp.Manifests {
		byPath[m.DocPath] = m
	}
	doc := byPath["docs/feature.md"]
	if doc.AnchorCommit != fp.Head {
		t.Fatalf("merge 引入的文档 anchor 应是 merge commit：%+v", doc)
	}
	if doc.Provenance.Raw["freshness.diff_semantics"] == "" {
		t.Fatalf("provenance 必须记录实际 diff 语义：%+v", doc.Provenance.Raw)
	}
	if compat.Manifests[0].Provenance.Raw["freshness.diff_semantics"] == "" {
		t.Fatalf("兼容路径也必须记录 diff 语义")
	}
}

// TestAncestorBitsetMemoryBudgetFailClosed 覆盖 §F13：
// 祖先位集是 O(N²)；超出内存预算必须 fail-closed 报错，不得静默近似。
func TestAncestorBitsetMemoryBudgetFailClosed(t *testing.T) {
	// 时间线是 topo-order（最新在前）：父提交的索引必须更大。
	timeline := []TimelineEvent{
		{Commit: "c1", Parents: []string{"c0"}},
		{Commit: "c0"},
	}
	index := map[string]int{"c0": 1, "c1": 0}
	if _, _, err := buildAncestorSets(timeline, index, 8); err == nil {
		t.Fatal("超出内存预算必须报错（fail-closed）")
	} else if !strings.Contains(err.Error(), "budget") {
		t.Fatalf("错误信息必须说明预算：%v", err)
	}
	if _, _, err := buildAncestorSets(timeline, index, 1<<20); err != nil {
		t.Fatalf("预算内必须成功：%v", err)
	}
}

func newGitRepo(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()
	runGit(t, repo, "init", "-b", "main")
	runGit(t, repo, "config", "user.name", "Gov Test")
	runGit(t, repo, "config", "user.email", "gov@example.invalid")
	return repo
}

func writeFile(t *testing.T, root, rel, content string) {
	t.Helper()
	path := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func commitAt(t *testing.T, repo, at, message string) {
	t.Helper()
	runGit(t, repo, "add", ".")
	cmd := exec.Command("git", "-C", repo, "commit", "-m", message)
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_DATE="+at, "GIT_COMMITTER_DATE="+at)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("commit: %v\n%s", err, out)
	}
}

func runGit(t *testing.T, repo string, args ...string) string {
	t.Helper()
	all := append([]string{"-C", repo}, args...)
	out, err := exec.Command("git", all...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}
