package server

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/Yorha9e/qaq-agent/internal/model"
	"github.com/Yorha9e/qaq-agent/internal/store"
)

// CorpusManifest 描述演示语料的接入清单与显式关系。
// 关系策展原则（对应设计 §3.4）：duplicate/supersede 由 ingest 机械派生；
// conflict 需语义判断 → 人策展（人工确认队列），故在此显式声明。
type CorpusManifest struct {
	Projects []struct {
		ID    string `toml:"id"`
		Name  string `toml:"name"`
		Scope string `toml:"scope"`
	} `toml:"projects"`
	Files []struct {
		Path       string `toml:"path"`
		Format     string `toml:"format"`
		Scope      string `toml:"scope"`
		ProjectID  string `toml:"project_id"`
		SourceType string `toml:"source_type"`
	} `toml:"files"`
	Relations []struct {
		Relation     string `toml:"relation"`
		FromPath     string `toml:"from_path"`
		FromContains string `toml:"from_contains"`
		ToPath       string `toml:"to_path"`
		ToContains   string `toml:"to_contains"`
	} `toml:"relations"`
}

// SeedResult 汇总一次 seed。
type SeedResult struct {
	FilesIngested int
	Entries       int
	Relations     int
	Idempotent    bool
}

// Seed 读取 corpusDir/corpus.toml，接入全部文件并应用显式关系。
// seed 是服务端内部维护路径：用全权 claims（SystemClaims）接入，不经 token 鉴权。
func (svc *Service) Seed(ctx context.Context, actor, corpusDir string) (SeedResult, error) {
	var res SeedResult
	base, err := filepath.Abs(corpusDir)
	if err != nil {
		return res, fmt.Errorf("seed: 解析语料目录 %s: %w", corpusDir, err)
	}
	manPath := filepath.Join(base, "corpus.toml")
	var man CorpusManifest
	if _, err := toml.DecodeFile(manPath, &man); err != nil {
		return res, fmt.Errorf("seed: 解析 %s: %w", manPath, err)
	}
	for _, p := range man.Projects {
		if err := svc.store.UpsertProject(store.ProjectRow{ID: p.ID, Name: p.Name, Scope: p.Scope}); err != nil {
			return res, err
		}
	}
	cl := SystemClaims()
	cl.Identity = actor
	for _, f := range man.Files {
		// 目录逃逸校验：清单里的相对路径必须落在语料目录内
		src, err := safeJoin(base, f.Path)
		if err != nil {
			return res, fmt.Errorf("seed: 语料路径 %q 非法: %w", f.Path, err)
		}
		content, err := os.ReadFile(src)
		if err != nil {
			return res, fmt.Errorf("seed: 读 %s: %w", f.Path, err)
		}
		out, err := svc.Ingest(ctx, cl, model.IngestRequest{
			Path: f.Path, Format: f.Format, Content: string(content),
			Scope: f.Scope, ProjectID: f.ProjectID, SourceType: f.SourceType,
		})
		if err != nil {
			return res, fmt.Errorf("seed: ingest %s: %w", f.Path, err)
		}
		res.FilesIngested++
		res.Entries += len(out.EntryIDs)
		if out.Idempotent {
			res.Idempotent = true
		}
	}
	for _, rel := range man.Relations {
		fromID, err := svc.findEntryByContains(rel.FromPath, rel.FromContains)
		if err != nil {
			return res, err
		}
		toID, err := svc.findEntryByContains(rel.ToPath, rel.ToContains)
		if err != nil {
			return res, err
		}
		if fromID == "" || toID == "" {
			return res, fmt.Errorf("seed: 关系 %s 定位失败（from=%q to=%q）", rel.Relation, rel.FromContains, rel.ToContains)
		}
		if err := svc.store.AddRelation(fromID, rel.Relation, toID); err != nil {
			return res, err
		}
		res.Relations++
	}
	return res, nil
}

// safeJoin 把清单里的相对路径拼到语料根目录，并做目录逃逸校验：
// 绝对路径、越出根目录的相对路径（../）一律拒绝。
func safeJoin(base, rel string) (string, error) {
	if rel == "" {
		return "", fmt.Errorf("空路径")
	}
	if filepath.IsAbs(rel) {
		return "", fmt.Errorf("绝对路径不允许")
	}
	p := filepath.Clean(filepath.Join(base, rel))
	if p != base && !strings.HasPrefix(p, base+string(os.PathSeparator)) {
		return "", fmt.Errorf("路径越出语料目录")
	}
	return p, nil
}

// findEntryByContains 在路径下找正文包含子串的生效条目 ID。
func (svc *Service) findEntryByContains(path, sub string) (string, error) {
	rows, err := svc.store.AllEntriesByPath(path)
	if err != nil {
		return "", err
	}
	// 优先生效版本
	for _, e := range rows {
		if e.Status == model.StatusActive && strings.Contains(e.Text, sub) {
			return e.ID, nil
		}
	}
	for _, e := range rows {
		if strings.Contains(e.Text, sub) {
			return e.ID, nil
		}
	}
	return "", nil
}
