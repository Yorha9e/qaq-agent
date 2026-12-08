// Package client 是客户端对服务端工具 API 的调用面（对应 prompt-suite §4 工具表）。
// 带本地快照缓存：服务端不可达（传输层故障）→降级读快照（答案标「缓存截至 ts」，credit.fresh 降级在 pipeline 处理）；
// 服务端明确拒绝（4xx 权限/参数错误）→原样上抛，绝不拿旧快照顶替。
package client

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Yorha9e/qaq-agent/internal/model"
)

// DefaultSnapshotTTL 快照默认有效期（超期不再降级，避免拿过期证据作答）。
const DefaultSnapshotTTL = 30 * time.Minute

// ToolClient 调服务端工具（Bearer 鉴权）。
type ToolClient struct {
	BaseURL string
	Token   string
	HTTP    *http.Client
	// SnapshotTTL 快照有效期（<=0 表示永不过期）。
	SnapshotTTL time.Duration
	snapshotDir string
}

// NewToolClient 建客户端。snapshotDir 为空则禁用快照。
func NewToolClient(baseURL, token, snapshotDir string) *ToolClient {
	return &ToolClient{
		BaseURL: baseURL, Token: token,
		HTTP:        &http.Client{Timeout: 120 * time.Second},
		SnapshotTTL: DefaultSnapshotTTL,
		snapshotDir: snapshotDir,
	}
}

// APIError 带 HTTP 状态与错误码（供上层识别 401/403/unsupported）。
type APIError struct {
	Status int
	Code   string
	Msg    string
}

func (e *APIError) Error() string { return fmt.Sprintf("服务端 %d %s: %s", e.Status, e.Code, e.Msg) }

// TransportError 是传输层故障（连接失败/超时/网络中断）。
// 只有它允许降级读本地快照；服务端明确返回的 4xx（权限/参数）不在此列。
type TransportError struct{ Err error }

func (e *TransportError) Error() string { return "client: 连接服务端失败: " + e.Err.Error() }
func (e *TransportError) Unwrap() error { return e.Err }

// IsTransportError 判断错误是否为传输层故障（可降级读快照）。
func IsTransportError(err error) bool {
	if err == nil {
		return false
	}
	var te *TransportError
	if errors.As(err, &te) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne)
}

func (c *ToolClient) do(ctx context.Context, method, path string, reqBody, respBody any) error {
	var body []byte
	if reqBody != nil {
		b, err := json.Marshal(reqBody)
		if err != nil {
			return err
		}
		body = b
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, bytesOrNil(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return &TransportError{Err: err}
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if resp.StatusCode >= 300 {
		var eb model.ErrorBody
		_ = json.Unmarshal(raw, &eb)
		return &APIError{Status: resp.StatusCode, Code: eb.Error.Code, Msg: eb.Error.Message}
	}
	if respBody != nil && len(raw) > 0 {
		return json.Unmarshal(raw, respBody)
	}
	return nil
}

func bytesOrNil(b []byte) *bytes.Reader {
	if len(b) == 0 {
		return bytes.NewReader(nil)
	}
	return bytes.NewReader(b)
}

// Ingest 转调 /v1/ingest。
func (c *ToolClient) Ingest(ctx context.Context, req model.IngestRequest) (model.IngestResponse, error) {
	var resp model.IngestResponse
	err := c.do(ctx, http.MethodPost, "/v1/ingest", req, &resp)
	return resp, err
}

// RetrieveResult 含降级标记。
type RetrieveResult struct {
	Resp       model.RetrieveResponse
	Degraded   bool
	SnapshotTs int64
}

// Retrieve 转调 /v1/retrieve。
//
// 降级判定：仅传输层故障（连接失败/超时）允许降级读本地快照；
// 服务端明确拒绝（4xx 权限/参数错误）原样返回——绝不拿旧证据顶替错误。
func (c *ToolClient) Retrieve(ctx context.Context, req model.RetrieveRequest) (RetrieveResult, error) {
	var resp model.RetrieveResponse
	err := c.do(ctx, http.MethodPost, "/v1/retrieve", req, &resp)
	if err == nil {
		c.saveSnapshot(req, resp)
		return RetrieveResult{Resp: resp}, nil
	}
	if !IsTransportError(err) {
		return RetrieveResult{}, err
	}
	// 传输层故障：尝试读本身份+本问题的快照
	if c.snapshotDir != "" {
		if snap, ts, ok := c.loadSnapshot(req); ok {
			return RetrieveResult{Resp: snap, Degraded: true, SnapshotTs: ts}, nil
		}
	}
	return RetrieveResult{}, fmt.Errorf("retrieve 失败且无可用快照（不拿旧证据顶替）: %w", err)
}

// Resolve 转调 /v1/resolve。
func (c *ToolClient) Resolve(ctx context.Context, req model.ResolveRequest) (model.ResolveResponse, error) {
	var resp model.ResolveResponse
	err := c.do(ctx, http.MethodPost, "/v1/resolve", req, &resp)
	return resp, err
}

// Feedback 转调 /v1/feedback。
func (c *ToolClient) Feedback(ctx context.Context, req model.FeedbackRequest) (model.FeedbackResponse, error) {
	var resp model.FeedbackResponse
	err := c.do(ctx, http.MethodPost, "/v1/feedback", req, &resp)
	return resp, err
}

// Entries 转调 /v1/entries。
func (c *ToolClient) Entries(ctx context.Context, req model.EntriesRequest) (model.EntriesResponse, error) {
	var resp model.EntriesResponse
	err := c.do(ctx, http.MethodPost, "/v1/entries", req, &resp)
	return resp, err
}

// Projects 转调 GET /v1/projects。
func (c *ToolClient) Projects(ctx context.Context) ([]model.ProjectView, error) {
	var resp []model.ProjectView
	err := c.do(ctx, http.MethodGet, "/v1/projects", nil, &resp)
	return resp, err
}

// ---- 快照缓存 ----
//
// 快照按「身份 + 问题」隔离：文件名 = sha256(token)[:12] + sha256(项目域|归一化问题)[:12]。
// A 身份的缓存不会被 B 身份取用，上一问的证据不会被当成本问答案；
// 另设 TTL，过期快照不再用于降级作答。

type snapshot struct {
	ProjectID string      `json:"project_id"`
	TokenHash string      `json:"token_hash"`
	QueryHash string      `json:"query_hash"`
	Ts        int64       `json:"ts"`
	Hits      []model.Hit `json:"hits"`
}

func projectOf(filter json.RawMessage) string {
	var m map[string]string
	_ = json.Unmarshal(filter, &m)
	return m["project_id"]
}

// tokenHash 身份哈希（token 不落盘明文）。
func (c *ToolClient) tokenHash() string {
	sum := sha256.Sum256([]byte(c.Token))
	return hex.EncodeToString(sum[:])[:12]
}

// queryHash 问题指纹（归一化问题 + 项目域）。
func (c *ToolClient) queryHash(req model.RetrieveRequest) string {
	q := strings.Join(strings.Fields(strings.ToLower(strings.TrimSpace(req.Query))), " ")
	sum := sha256.Sum256([]byte(projectOf(req.Filter) + "\x1f" + q))
	return hex.EncodeToString(sum[:])[:12]
}

func (c *ToolClient) snapshotPath(tokenHash, queryHash string) string {
	return filepath.Join(c.snapshotDir, fmt.Sprintf("snap_%s_%s.json", tokenHash, queryHash))
}

func (c *ToolClient) saveSnapshot(req model.RetrieveRequest, resp model.RetrieveResponse) {
	if c.snapshotDir == "" {
		return
	}
	_ = os.MkdirAll(c.snapshotDir, 0o755)
	snap := snapshot{
		ProjectID: projectOf(req.Filter),
		TokenHash: c.tokenHash(),
		QueryHash: c.queryHash(req),
		Ts:        time.Now().UnixMilli(),
		Hits:      resp.Hits,
	}
	b, _ := json.MarshalIndent(snap, "", "  ")
	_ = os.WriteFile(c.snapshotPath(snap.TokenHash, snap.QueryHash), b, 0o644)
}

// loadSnapshot 读本身份+本问题的快照；身份/问题不匹配或已过 TTL → 不可用。
func (c *ToolClient) loadSnapshot(req model.RetrieveRequest) (model.RetrieveResponse, int64, bool) {
	th, qh := c.tokenHash(), c.queryHash(req)
	b, err := os.ReadFile(c.snapshotPath(th, qh))
	if err != nil {
		return model.RetrieveResponse{}, 0, false
	}
	var snap snapshot
	if err := json.Unmarshal(b, &snap); err != nil {
		return model.RetrieveResponse{}, 0, false
	}
	if snap.TokenHash != th || snap.QueryHash != qh {
		return model.RetrieveResponse{}, 0, false // 身份/问题不符：不是这份快照
	}
	if c.SnapshotTTL > 0 && time.Since(time.UnixMilli(snap.Ts)) > c.SnapshotTTL {
		return model.RetrieveResponse{}, 0, false // 过期：不拿旧证据作答
	}
	return model.RetrieveResponse{Hits: snap.Hits}, snap.Ts, true
}
