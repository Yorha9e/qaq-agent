package llm

import (
	"context"
	"errors"
	"net"
	"strconv"
	"strings"
	"time"
)

const chatRetryBackoff = 2 * time.Second

// ChatWithRetry 调一次对话补全；瞬时传输/网关错误时等待 2 秒后最多重试一次。
// Chat 保持单次调用语义。token 统计只累加最终成功结果，失败尝试不计入 token；调用方墙钟延迟包含重试等待。
// 任意 transport/net.Error 都按设计重试一次（范围广但仅一次）；调用方 context 已取消/到期时不重试。
func (c *Client) ChatWithRetry(ctx context.Context, messages []Message) (Result, error) {
	res, err := c.Chat(ctx, messages)
	if err == nil || !isTransientChatError(ctx, err) {
		return res, err
	}
	select {
	case <-ctx.Done():
		return res, err
	case <-time.After(chatRetryBackoff):
	}
	return c.Chat(ctx, messages)
}

// isTransientChatError 对 caller context 状态敏感：客户端 HTTP 超时可能包装 context.DeadlineExceeded，
// 只要 ctx.Err()==nil 就属于可重试的 transport timeout；调用方自己取消/到期则永不重试。
func isTransientChatError(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	message := strings.ToLower(err.Error())
	if status, ok := chatHTTPStatus(message); ok {
		if status >= 500 && status <= 599 {
			return true
		}
		return status == httpStatusRequestTimeout || status == httpStatusTooManyRequests
	}
	var ne net.Error
	if errors.As(err, &ne) {
		return true
	}
	for _, pattern := range []string{
		"client disconnected", "timeout", "timed out", "eof", "connection reset",
		"connection refused", "no such host", "tls handshake timeout", "upstream request failed",
		"unavailable", "rate limit", "rate_limit", "too many requests", "rate_limit_exceeded",
		"server_error", "overloaded", "capacity",
	} {
		if strings.Contains(message, pattern) {
			return true
		}
	}
	return false
}

const (
	httpStatusRequestTimeout  = 408
	httpStatusTooManyRequests = 429
)

func chatHTTPStatus(message string) (int, bool) {
	const prefix = "llm: http "
	if !strings.HasPrefix(message, prefix) {
		return 0, false
	}
	rest := strings.TrimSpace(strings.TrimPrefix(message, prefix))
	if i := strings.IndexByte(rest, ':'); i >= 0 {
		rest = rest[:i]
	}
	status, err := strconv.Atoi(strings.TrimSpace(rest))
	if err != nil {
		return 0, false
	}
	return status, true
}
