// Package llm 是 LLM 的 OpenAI 兼容客户端（BYO-LLM）。
// LLM 流量不进服务端（各客户端带自己的端点）；评测 pin config 的 model。
package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Yorha9e/qaq-agent/internal/config"
)

const (
	defaultHTTPTimeout = 300 * time.Second
	sseDrainTimeout    = 2 * time.Second
)

// sharedTransport 只负责连接复用，不用 MaxConnsPerHost 做应用并发闸门：
// HTTP/2 会绕过该限制。Clone 保留 DefaultTransport 的 IdleConnTimeout/
// TLSHandshakeTimeout/ExpectContinueTimeout，MaxIdleConnsPerHost=1 仅限制空闲连接缓存。
var sharedTransport = func() *http.Transport {
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		panic("llm: http.DefaultTransport is not *http.Transport")
	}
	transport := base.Clone()
	transport.MaxConnsPerHost = 0
	transport.MaxIdleConnsPerHost = 1
	return transport
}()

// hostGates 是包级 per-host 应用层信号量，容量 1，按 req.URL.Host 共享。
// question concurrency 与 LLM host connection concurrency 解耦：题目仍可并发编排，
// 但当前每 host 只允许 1 个 in-flight LLM 请求，HTTP/1.1 与 HTTP/2 均生效。
var hostGates = struct {
	sync.Mutex
	byHost map[string]chan struct{}
}{byHost: make(map[string]chan struct{})}

func acquireHost(ctx context.Context, host string) (func(), error) {
	hostGates.Lock()
	gate := hostGates.byHost[host]
	if gate == nil {
		gate = make(chan struct{}, 1)
		hostGates.byHost[host] = gate
	}
	hostGates.Unlock()

	select {
	case gate <- struct{}{}:
		return func() { <-gate }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Client 调 OpenAI 兼容 /chat/completions。
type Client struct {
	BaseURL         string
	Model           string
	APIKey          string
	MaxTokens       int // 实际发送到 wire 的 OpenAI max_tokens。
	MaxOutputTokens int // 配置别名；不再重复发送 max_output_tokens。
	ReasoningEffort string
	ContextWindow   int
	Temperature     float64
	// Stream 启用 OpenAI 兼容 SSE；默认关闭，保持既有非流式行为。
	Stream bool
	HTTP   *http.Client
}

// New 建兼容测试与旧调用方的客户端；不发送 reasoning_effort/context_window 等可选字段。
// 所有默认客户端共享 sharedTransport，但各自持有独立的 http.Client；
// 每个 client 仍有独立的 300s Timeout。per-host 排队发生在 Do 之前，不计入该 Timeout。
func New(baseURL, model, apiKey string, maxTokens int, temp float64) *Client {
	return &Client{
		BaseURL: baseURL, Model: model, APIKey: apiKey, MaxTokens: maxTokens, Temperature: temp,
		HTTP: &http.Client{Transport: sharedTransport, Timeout: defaultHTTPTimeout},
	}
}

// NewFromConfig 从统一 [llm] 配置建客户端；Planner、Generator 与 Judge 共用同一套参数。
func NewFromConfig(cfg config.LLMConfig) *Client {
	if cfg.MaxTokens <= 0 {
		cfg.MaxTokens = config.DefaultLLMMaxTokens
	}
	if cfg.MaxOutputTokens <= 0 {
		cfg.MaxOutputTokens = cfg.MaxTokens
	}
	if strings.TrimSpace(cfg.ReasoningEffort) == "" {
		cfg.ReasoningEffort = config.DefaultLLMReasoningEffort
	}
	if cfg.ContextWindow <= 0 {
		cfg.ContextWindow = config.DefaultLLMContextWindow
	}
	client := New(cfg.BaseURL, cfg.Model, cfg.APIKey, cfg.EffectiveMaxTokens(), cfg.Temperature)
	client.MaxOutputTokens = cfg.MaxOutputTokens
	client.ReasoningEffort = cfg.ReasoningEffort
	client.ContextWindow = cfg.ContextWindow
	return client
}

// Message 是一条对话消息。
type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

const (
	closeReasonNonStream            = "non_stream"
	closeReasonDoneEOF              = "done_eof"
	closeReasonDoneThenDrainTimeout = "done_then_drain_timeout"
	closeReasonDoneThenDrainError   = "done_then_drain_error"
	closeReasonEOFWithoutDone       = "eof_without_done"
	closeReasonReadError            = "read_error"
	closeReasonParseError           = "parse_error"
	closeReasonProviderError        = "provider_error"
)

// Result 含正文与 token 用量（进 trace）。
type Result struct {
	Content          string
	Reasoning        string
	PromptTokens     int
	CompletionTokens int
	TotalTokens      int
	// FinishReason 是 provider 返回的结束原因（stop/length/…）。
	// 仅作信息透传（调用方按需判断「输出是否被长度上限截断」）；不改变本包的任何行为。
	FinishReason string
	// CachedTokens 是 prompt 中命中 provider 缓存的 token 数（网关不上报时为 0）。
	// 仅作信息透传（顺序轴对照据此量化缓存复用）；不改变本包的任何行为。
	CachedTokens int
	// 诊断字段进入 trace/JSONL；incomplete close_reason 同时参与调用方 fail-closed 判定。
	SawDone        bool   // SSE 是否收到 data: [DONE]。
	ContentChars   int    // 正文字符数（Unicode rune）。
	ReasoningChars int    // 推理文本字符数（Unicode rune）。
	CloseReason    string // non_stream / done_* / eof_without_done / read_error / parse_error / provider_error。
}

// IncompleteCloseReason 判断流式结果是否在确认 [DONE] 前失败。
// done_then_drain_* 已由 [DONE] 确认答案完整，不属于 incomplete。
func IncompleteCloseReason(reason string) bool {
	switch reason {
	case closeReasonEOFWithoutDone, closeReasonReadError, closeReasonParseError, closeReasonProviderError:
		return true
	default:
		return false
	}
}

type chatReq struct {
	Model           string    `json:"model"`
	Messages        []Message `json:"messages"`
	MaxTokens       int       `json:"max_tokens,omitempty"`
	ReasoningEffort string    `json:"reasoning_effort,omitempty"`
	ContextWindow   int       `json:"context_window,omitempty"`
	Temperature     float64   `json:"temperature"`
	Stream          bool      `json:"stream,omitempty"`
}

type chatResp struct {
	Choices []struct {
		Message struct {
			Content          string `json:"content"`
			Reasoning        string `json:"reasoning_content"`
			ReasoningContent string `json:"reasoning"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage struct {
		PromptTokens        int `json:"prompt_tokens"`
		CompletionTokens    int `json:"completion_tokens"`
		TotalTokens         int `json:"total_tokens"`
		PromptTokensDetails struct {
			CachedTokens int `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
	} `json:"usage"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

type streamUsageDetails struct {
	CachedTokens *int `json:"cached_tokens"`
}

type streamUsage struct {
	PromptTokens        *int                `json:"prompt_tokens"`
	CompletionTokens    *int                `json:"completion_tokens"`
	TotalTokens         *int                `json:"total_tokens"`
	PromptTokensDetails *streamUsageDetails `json:"prompt_tokens_details"`
}

type usagePatch struct {
	promptTokens, completionTokens, totalTokens, cachedTokens             int
	hasPromptTokens, hasCompletionTokens, hasTotalTokens, hasCachedTokens bool
}

func (p *usagePatch) merge(usage streamUsage) {
	if usage.PromptTokens != nil {
		p.promptTokens = *usage.PromptTokens
		p.hasPromptTokens = true
	}
	if usage.CompletionTokens != nil {
		p.completionTokens = *usage.CompletionTokens
		p.hasCompletionTokens = true
	}
	if usage.TotalTokens != nil {
		p.totalTokens = *usage.TotalTokens
		p.hasTotalTokens = true
	}
	if usage.PromptTokensDetails != nil && usage.PromptTokensDetails.CachedTokens != nil {
		p.cachedTokens = *usage.PromptTokensDetails.CachedTokens
		p.hasCachedTokens = true
	}
}

func (p usagePatch) applyTo(out *Result) {
	if p.hasPromptTokens {
		out.PromptTokens = p.promptTokens
	}
	if p.hasCompletionTokens {
		out.CompletionTokens = p.completionTokens
	}
	if p.hasTotalTokens {
		out.TotalTokens = p.totalTokens
	}
	if p.hasCachedTokens {
		out.CachedTokens = p.cachedTokens
	}
}

type streamResp struct {
	Choices []struct {
		Delta struct {
			Content          string `json:"content"`
			Reasoning        string `json:"reasoning_content"`
			ReasoningContent string `json:"reasoning"`
		} `json:"delta"`
		Message struct {
			Content          string `json:"content"`
			Reasoning        string `json:"reasoning_content"`
			ReasoningContent string `json:"reasoning"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage streamUsage `json:"usage"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func (c *Client) endpoint() string { return c.BaseURL + "/chat/completions" }

// Chat 调一次对话补全。
func (c *Client) Chat(ctx context.Context, messages []Message) (Result, error) {
	body, _ := json.Marshal(chatReq{
		Model: c.Model, Messages: messages, MaxTokens: c.MaxTokens,
		ReasoningEffort: c.ReasoningEffort, ContextWindow: c.ContextWindow,
		Temperature: c.Temperature, Stream: c.Stream,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint(), bytes.NewReader(body))
	if err != nil {
		return Result{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.Stream {
		req.Header.Set("Accept", "text/event-stream")
	}
	if c.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.APIKey)
	}
	// 应用层 per-host 闸门必须在 Do 之前 acquire：排队只受调用方 ctx 约束，
	// 不进入 http.Client.Timeout；拿到槽位后的请求才独立计算 300s 预算。
	release, err := acquireHost(ctx, req.URL.Host)
	if err != nil {
		return Result{}, fmt.Errorf("llm: 等待 host 请求槽位失败: %w", err)
	}
	defer release()
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return Result{}, fmt.Errorf("llm: 请求失败: %w", err)
	}
	// defer 顺序确保 body 先关闭/读完，再释放 per-host 槽位。
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return Result{}, fmt.Errorf("llm: HTTP %d: %s", resp.StatusCode, truncate(string(raw), 300))
	}
	if c.Stream {
		return c.chatStream(resp.Body)
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return Result{}, fmt.Errorf("llm: 读取响应: %w", err)
	}
	var cr chatResp
	if err := json.Unmarshal(raw, &cr); err != nil {
		return Result{}, fmt.Errorf("llm: 解析响应: %w", err)
	}
	if cr.Error != nil {
		return Result{}, fmt.Errorf("llm: provider 错误: %s", cr.Error.Message)
	}
	if len(cr.Choices) == 0 {
		return Result{}, fmt.Errorf("llm: 空 choices")
	}
	m := cr.Choices[0].Message
	reasoning := m.Reasoning
	if reasoning == "" {
		reasoning = m.ReasoningContent
	}
	return Result{
		Content: m.Content, Reasoning: reasoning,
		PromptTokens: cr.Usage.PromptTokens, CompletionTokens: cr.Usage.CompletionTokens,
		TotalTokens:  cr.Usage.TotalTokens,
		FinishReason: cr.Choices[0].FinishReason,
		CachedTokens: cr.Usage.PromptTokensDetails.CachedTokens,
		ContentChars: utf8.RuneCountInString(m.Content), ReasoningChars: utf8.RuneCountInString(reasoning),
		CloseReason: closeReasonNonStream,
	}, nil
}

func (c *Client) chatStream(r io.Reader) (Result, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64<<10), 4<<20)
	var out Result
	var deltaContent, deltaReasoning strings.Builder
	var messageContent, messageReasoning strings.Builder
	sawDeltaContent := false
	sawDeltaReasoning := false
	sawChoice := false
	sawDone := false
	finalize := func(reason string) Result {
		content := deltaContent.String()
		if !sawDeltaContent {
			content = messageContent.String()
		}
		reasoning := deltaReasoning.String()
		if !sawDeltaReasoning {
			reasoning = messageReasoning.String()
		}
		out.Content = content
		out.Reasoning = reasoning
		out.SawDone = sawDone
		out.ContentChars = utf8.RuneCountInString(content)
		out.ReasoningChars = utf8.RuneCountInString(reasoning)
		out.CloseReason = reason
		return out
	}

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" {
			continue
		}
		if data == "[DONE]" {
			// [DONE] 已确认答案完整：停止累积 content/reasoning/choices，但继续用同一个
			// scanner 排空并合并尾随 usage。排空最多 2 秒；超时关闭 body，失败不否定答案。
			sawDone = true
			reason := closeReasonDoneEOF
			if err := drainSSEBody(scanner, r, &out); err != nil {
				if errors.Is(err, errSSEDrainTimeout) {
					reason = closeReasonDoneThenDrainTimeout
				} else {
					reason = closeReasonDoneThenDrainError
				}
			}
			result := finalize(reason)
			if !sawChoice && result.Content == "" && result.Reasoning == "" {
				return result, fmt.Errorf("llm: 空 stream")
			}
			return result, nil
		}

		var sr streamResp
		if err := json.Unmarshal([]byte(data), &sr); err != nil {
			return finalize(closeReasonParseError), fmt.Errorf("llm: 解析 SSE: %w", err)
		}
		if sr.Error != nil {
			return finalize(closeReasonProviderError), fmt.Errorf("llm: provider 错误: %s", sr.Error.Message)
		}
		mergeStreamUsage(&out, sr.Usage)
		for _, choice := range sr.Choices {
			sawChoice = true
			d := choice.Delta
			if d.Content != "" {
				deltaContent.WriteString(d.Content)
				sawDeltaContent = true
			}
			if choice.Message.Content != "" {
				messageContent.WriteString(choice.Message.Content)
			}
			if reasoning := firstNonEmpty(d.Reasoning, d.ReasoningContent); reasoning != "" {
				deltaReasoning.WriteString(reasoning)
				sawDeltaReasoning = true
			}
			if reasoning := firstNonEmpty(choice.Message.Reasoning, choice.Message.ReasoningContent); reasoning != "" {
				messageReasoning.WriteString(reasoning)
			}
			if choice.FinishReason != "" {
				out.FinishReason = choice.FinishReason
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return finalize(closeReasonReadError), fmt.Errorf("llm: incomplete SSE: %w", err)
	}
	return finalize(closeReasonEOFWithoutDone), fmt.Errorf("llm: incomplete SSE: EOF without [DONE]")
}

var errSSEDrainTimeout = errors.New("SSE drain timeout")

type drainResult struct {
	usage usagePatch
	err   error
}

func drainSSEBody(scanner *bufio.Scanner, body io.Reader, out *Result) error {
	var mu sync.Mutex
	var usage usagePatch
	done := make(chan drainResult, 1)
	go func() {
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if !strings.HasPrefix(line, "data:") {
				continue
			}
			data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			if data == "" || data == "[DONE]" {
				continue
			}
			var sr streamResp
			if err := json.Unmarshal([]byte(data), &sr); err != nil {
				continue
			}
			// [DONE] 后只合并 usage；尾随 choices/content/reasoning/error 全部忽略。
			mu.Lock()
			usage.merge(sr.Usage)
			mu.Unlock()
		}
		err := scanner.Err()
		mu.Lock()
		snapshot := usage
		mu.Unlock()
		done <- drainResult{usage: snapshot, err: err}
	}()
	timer := time.NewTimer(sseDrainTimeout)
	defer timer.Stop()
	select {
	case result := <-done:
		result.usage.applyTo(out)
		return result.err
	case <-timer.C:
		if closer, ok := body.(io.Closer); ok {
			_ = closer.Close()
		}
		mu.Lock()
		snapshot := usage
		mu.Unlock()
		snapshot.applyTo(out)
		return errSSEDrainTimeout
	}
}

func mergeStreamUsage(out *Result, usage streamUsage) {
	var patch usagePatch
	patch.merge(usage)
	patch.applyTo(out)
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func truncate(s string, n int) string {
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	if n <= 0 {
		return "…"
	}
	return string(runes[:n]) + "…"
}
