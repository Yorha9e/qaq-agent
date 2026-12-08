package gov

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/Yorha9e/qaq-agent/internal/model"
)

// CorpusDocument 是 bench-corpus/assembled/corpus.jsonl 的最小读取视图。
type CorpusDocument struct {
	DocID      string `json:"doc_id"`
	SourceType string `json:"source_type"`
	Title      string `json:"title"`
	Content    string `json:"content"`
}

// RegistrySourceType 把语料注册来源映射到 internal/signals 的来源类型。
// 上传方只能提供 source_system，最终 auth 仍由 ComputeTrust/signals 决定。
func RegistrySourceType(sourceSystem string) string {
	switch strings.ToLower(strings.TrimSpace(sourceSystem)) {
	case "confluence", "google_drive":
		return model.SourceFormal
	case "github", "jira", "linear", "hubspot":
		return model.SourceProjectDoc
	case "fireflies":
		return model.SourceMeeting
	case "slack", "gmail":
		return model.SourceChat
	default:
		return "unknown"
	}
}

// CollectCorpusJSONL 为没有本地 Git 覆盖的语料条目生成显式 NOT_COVERED manifest。
// Trust 仍可从注册来源机械计算；Freshness/Liveness 不伪造墙钟或零距离。
func CollectCorpusJSONL(path, projectID string) ([]Manifest, error) {
	if strings.TrimSpace(path) == "" {
		return nil, fmt.Errorf("gov: corpus path required")
	}
	if projectID == "" {
		projectID = "project:beta-gov"
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	var out []Manifest
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	line := 0
	for sc.Scan() {
		line++
		text := strings.TrimSpace(sc.Text())
		if text == "" {
			continue
		}
		var doc CorpusDocument
		if err := json.Unmarshal([]byte(text), &doc); err != nil {
			return nil, fmt.Errorf("gov: parse corpus line %d: %w", line, err)
		}
		if strings.TrimSpace(doc.DocID) == "" || strings.TrimSpace(doc.SourceType) == "" {
			return nil, fmt.Errorf("gov: corpus line %d requires doc_id/source_type", line)
		}
		sourceSystem := strings.ToLower(strings.TrimSpace(doc.SourceType))
		docPath := sourceSystem + "/" + strings.TrimSpace(doc.DocID) + ".md"
		m := NewManifest(projectID, "bench_corpus", "bench-corpus/assembled/corpus.jsonl", docPath)
		m.DocID = strings.TrimSpace(doc.DocID)
		m.Owner = sourceSystem
		m.SourceType = RegistrySourceType(sourceSystem)
		m.Trust = ComputeTrust(TrustInput{
			SourceType: m.SourceType, EntryScope: projectID,
			QueryProject: strings.TrimPrefix(projectID, model.ScopeProjPfx),
			AnchorState:  model.AnchorUnknown,
		})
		m.Provenance.Raw["corpus.doc_id"] = m.DocID
		m.Provenance.Raw["corpus.source_system"] = sourceSystem
		m.Provenance.Raw["corpus.title"] = doc.Title
		m.Provenance.Raw["freshness"] = "NOT_COVERED:non_git_corpus"
		m.Provenance.Derived["trust"] = TrustMappingVersion
		m.Provenance.Derived["trust_basis"] = TrustBasisStaticAudit
		if err := m.Normalize(); err != nil {
			return nil, fmt.Errorf("gov: normalize corpus line %d: %w", line, err)
		}
		out = append(out, m)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return out, nil
}
