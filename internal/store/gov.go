package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/Yorha9e/qaq-agent/internal/gov"
)

func govManifestKey(projectID, docID, head string) string {
	return projectID + "\x00" + docID + "\x00" + head
}

// UpsertGovManifest 幂等写入治理 manifest。原始信号与派生分数统一保存在 gov-v1 JSON body 中，
// 既有表语义不变；同 project/doc/head 重复 collect 不产生重复记录。
func (s *Store) UpsertGovManifest(m gov.Manifest) error {
	if err := m.Normalize(); err != nil {
		return err
	}
	body, err := json.Marshal(&m)
	if err != nil {
		return fmt.Errorf("store: marshal gov manifest: %w", err)
	}
	key := govManifestKey(m.ProjectID, m.DocID, m.HeadCommit)
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err = s.db.Exec(`INSERT INTO gov_manifest(manifest_key,project_id,doc_id,head_commit,schema_version,body,updated_at)
		VALUES(?,?,?,?,?,?,?)
		ON CONFLICT(manifest_key) DO UPDATE SET schema_version=excluded.schema_version,
		body=excluded.body,updated_at=excluded.updated_at`,
		key, m.ProjectID, m.DocID, m.HeadCommit, m.SchemaVersion, string(body), time.Now().UnixMilli())
	if err != nil {
		return fmt.Errorf("store: upsert gov manifest: %w", err)
	}
	return nil
}

// GetGovManifest 读取指定版本的 manifest；不存在返回 nil。
func (s *Store) GetGovManifest(projectID, docID, headCommit string) (*gov.Manifest, error) {
	var body string
	err := s.db.Get(&body, `SELECT body FROM gov_manifest WHERE manifest_key=?`, govManifestKey(projectID, docID, headCommit))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return decodeGovManifest(body)
}

// ListGovManifests 读取项目下全部 manifest，按 doc_id/head_commit 稳定排序。
func (s *Store) ListGovManifests(projectID string) ([]gov.Manifest, error) {
	var bodies []string
	if err := s.db.Select(&bodies, `SELECT body FROM gov_manifest WHERE project_id=? ORDER BY doc_id,head_commit`, projectID); err != nil {
		return nil, err
	}
	out := make([]gov.Manifest, 0, len(bodies))
	for _, body := range bodies {
		m, err := decodeGovManifest(body)
		if err != nil {
			return nil, err
		}
		out = append(out, *m)
	}
	return out, nil
}

// AllGovManifests 读取全部治理记录（shadow 报告用）。
func (s *Store) AllGovManifests() ([]gov.Manifest, error) {
	var bodies []string
	if err := s.db.Select(&bodies, `SELECT body FROM gov_manifest ORDER BY project_id,doc_id,head_commit`); err != nil {
		return nil, err
	}
	out := make([]gov.Manifest, 0, len(bodies))
	for _, body := range bodies {
		m, err := decodeGovManifest(body)
		if err != nil {
			return nil, err
		}
		out = append(out, *m)
	}
	return out, nil
}

func decodeGovManifest(body string) (*gov.Manifest, error) {
	var m gov.Manifest
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		return nil, fmt.Errorf("store: corrupt gov manifest: %w", err)
	}
	if err := m.Normalize(); err != nil {
		return nil, fmt.Errorf("store: invalid gov manifest: %w", err)
	}
	return &m, nil
}
