package gov

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// LoadManifestJSONL 读取 manifest；损坏行 fail-closed，不静默跳过。
func LoadManifestJSONL(path string) ([]Manifest, error) {
	var out []Manifest
	err := withJSONLLock(path, func() error {
		var err error
		out, err = loadManifestJSONLUnlocked(path)
		return err
	})
	return out, err
}

func loadManifestJSONLUnlocked(path string) ([]Manifest, error) {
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
		t := strings.TrimSpace(sc.Text())
		if t == "" {
			continue
		}
		var m Manifest
		if err := json.Unmarshal([]byte(t), &m); err != nil {
			return nil, fmt.Errorf("gov: parse manifest line %d: %w", line, err)
		}
		if err := m.Normalize(); err != nil {
			return nil, fmt.Errorf("gov: normalize manifest line %d: %w", line, err)
		}
		out = append(out, m)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// WriteManifestJSONL 以跨进程锁 + 临时文件 + fsync + rename 原子落盘。
func WriteManifestJSONL(path string, manifests []Manifest) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return withJSONLLock(path, func() error { return writeManifestJSONLUnlocked(path, manifests) })
}

func writeManifestJSONLUnlocked(path string, manifests []Manifest) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".gov-manifest-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer func() { _ = tmp.Close(); _ = os.Remove(tmpPath) }()
	w := bufio.NewWriter(tmp)
	for i := range manifests {
		m := manifests[i]
		if err := m.Normalize(); err != nil {
			return err
		}
		b, err := json.Marshal(&m)
		if err != nil {
			return err
		}
		if _, err := w.Write(b); err != nil {
			return err
		}
		if err := w.WriteByte('\n'); err != nil {
			return err
		}
	}
	if err := w.Flush(); err != nil {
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

// WriteTimelineJSONL 以与 manifest 相同的锁、临时文件、fsync、rename 语义落盘。
func WriteTimelineJSONL(path string, events []TimelineEvent) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return withJSONLLock(path, func() error { return writeTimelineJSONLUnlocked(path, events) })
}

func writeTimelineJSONLUnlocked(path string, events []TimelineEvent) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".gov-timeline-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer func() { _ = tmp.Close(); _ = os.Remove(tmpPath) }()
	w := bufio.NewWriter(tmp)
	enc := json.NewEncoder(w)
	for i := range events {
		if err := enc.Encode(&events[i]); err != nil {
			return err
		}
	}
	if err := w.Flush(); err != nil {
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

// ManifestNotices 汇总 manifest 里的显式提示（去重、按出现顺序）。
// 加载旧 schema 文件时用它把降级提示**显式**报出来，不静默。
func ManifestNotices(manifests []Manifest) []string {
	seen := map[string]bool{}
	var out []string
	for i := range manifests {
		for _, n := range manifests[i].Notices {
			if seen[n] {
				continue
			}
			seen[n] = true
			out = append(out, n)
		}
	}
	return out
}

// CountNotices 返回带提示的 manifest 条数。
func CountNotices(manifests []Manifest) int {
	n := 0
	for i := range manifests {
		if len(manifests[i].Notices) > 0 {
			n++
		}
	}
	return n
}

// LoadLabelsJSONL 读取人工标签；损坏行 fail-closed。
func LoadLabelsJSONL(path string) ([]HumanLabel, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	var out []HumanLabel
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 4<<20)
	line := 0
	for sc.Scan() {
		line++
		t := strings.TrimSpace(sc.Text())
		if t == "" {
			continue
		}
		var l HumanLabel
		if err := json.Unmarshal([]byte(t), &l); err != nil {
			return nil, fmt.Errorf("gov: parse label line %d: %w", line, err)
		}
		if l.HumanLabel != StateStable && l.HumanLabel != StateStale {
			return nil, fmt.Errorf("gov: label line %d must be STABLE or STALE", line)
		}
		if strings.TrimSpace(l.ProjectID) == "" || strings.TrimSpace(l.DocPath) == "" ||
			strings.TrimSpace(l.LabeledBy) == "" || strings.TrimSpace(l.ValidatedAtCommit) == "" || len(l.EvidenceRefs) == 0 {
			return nil, fmt.Errorf("gov: label line %d requires project_id/doc_path/labeled_by/validated_at_commit/evidence_refs", line)
		}
		if _, err := time.Parse(time.RFC3339, l.LabeledAt); err != nil {
			return nil, fmt.Errorf("gov: label line %d labeled_at must be RFC3339: %w", line, err)
		}
		out = append(out, l)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// LabelMergeResult 是人工标签合并结果。
// Matched/Total 是分母透明度：未匹配标签**不静默消失**（否则会抬高指标分母的说服力）。
type LabelMergeResult struct {
	StableApplied int          `json:"stable_applied"`
	StaleApplied  int          `json:"stale_applied"`
	Matched       int          `json:"matched"`
	Total         int          `json:"total"`
	Unmatched     []HumanLabel `json:"unmatched"`
}

// MergeLabels 把人工标签应用到 manifest，返回命中数与**未匹配标签列表**。
// 未匹配标签不报错（标签可能指向别的项目/别的仓），但必须显式披露。
func MergeLabels(manifests []Manifest, labels []HumanLabel) (LabelMergeResult, error) {
	res := LabelMergeResult{Total: len(labels), Unmatched: []HumanLabel{}}
	byKey := make(map[string]int, len(manifests))
	for i := range manifests {
		byKey[labelKey(manifests[i].ProjectID, manifests[i].DocPath)] = i
	}
	for _, label := range labels {
		i, ok := byKey[labelKey(label.ProjectID, label.DocPath)]
		if !ok {
			res.Unmatched = append(res.Unmatched, label)
			continue
		}
		if err := manifests[i].ApplyHumanLabel(label); err != nil {
			return res, fmt.Errorf("gov: apply label %s/%s: %w", label.ProjectID, label.DocPath, err)
		}
		res.Matched++
		if label.HumanLabel == StateStable {
			res.StableApplied++
		} else {
			res.StaleApplied++
		}
	}
	return res, nil
}

func labelKey(project, doc string) string { return project + "\x00" + doc }
