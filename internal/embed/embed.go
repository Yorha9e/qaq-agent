// Package embed 是 embedding 的 OpenAI 兼容客户端（对应硬约束 1）：
// 向量只由 provider 调用产生，换模型只改 config，检索调用点不动。
// 索引期与查询期都用同一客户端、同一模型（保证可比）。
package embed

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

// Client 调 OpenAI 兼容 /v1/embeddings。
type Client struct {
	BaseURL string // 例如 http://localhost:11434/v1
	Model   string
	APIKey  string
	Dim     int
	HTTP    *http.Client
}

// Embedder 是向量提供者抽象（索引期/查询期都用它；换模型只改 config）。
// 测试可注入桩实现，无需真实端点。
type Embedder interface {
	Embed(ctx context.Context, text string) ([]float32, error)
	EmbedBatch(ctx context.Context, texts []string) ([][]float32, error)
}

// 保证 *Client 实现 Embedder。
var _ Embedder = (*Client)(nil)

// New 建客户端。
func New(baseURL, model, apiKey string, dim int) *Client {
	return &Client{
		BaseURL: baseURL, Model: model, APIKey: apiKey, Dim: dim,
		HTTP: &http.Client{Timeout: 120 * time.Second},
	}
}

type embReq struct {
	Model string   `json:"model"`
	Input []string `json:"input"`
}

type embResp struct {
	Data []struct {
		Embedding []float32 `json:"embedding"`
		Index     int       `json:"index"`
	} `json:"data"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func (c *Client) endpoint() string {
	return c.BaseURL + "/embeddings"
}

// Embed 调一次 embedding，返回向量；维度与配置不符即报错（fail-closed）。
func (c *Client) Embed(ctx context.Context, text string) ([]float32, error) {
	vecs, err := c.EmbedBatch(ctx, []string{text})
	if err != nil {
		return nil, err
	}
	return vecs[0], nil
}

// EmbedBatch 批量 embedding（按 index 排序返回）。
func (c *Client) EmbedBatch(ctx context.Context, texts []string) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, fmt.Errorf("embed: 空输入")
	}
	body, _ := json.Marshal(embReq{Model: c.Model, Input: texts})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.APIKey)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("embed: 请求失败: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("embed: HTTP %d: %s", resp.StatusCode, truncate(string(raw), 300))
	}
	var er embResp
	if err := json.Unmarshal(raw, &er); err != nil {
		return nil, fmt.Errorf("embed: 解析响应: %w", err)
	}
	if er.Error != nil {
		return nil, fmt.Errorf("embed: provider 错误: %s", er.Error.Message)
	}
	if len(er.Data) != len(texts) {
		return nil, fmt.Errorf("embed: 返回条数 %d != 输入 %d", len(er.Data), len(texts))
	}
	out := make([][]float32, len(texts))
	for _, d := range er.Data {
		idx := d.Index
		if idx < 0 || idx >= len(out) {
			idx = len(out) - 1
		}
		if c.Dim > 0 && len(d.Embedding) != c.Dim {
			return nil, fmt.Errorf("embed: 维度 %d != 配置 %d（换模型需同步 config）", len(d.Embedding), c.Dim)
		}
		out[idx] = d.Embedding
	}
	return out, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
