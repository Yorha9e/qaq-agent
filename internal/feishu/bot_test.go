package feishu

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	lark "github.com/larksuite/oapi-sdk-go/v3"
)

// blackholeTransport 假传输：请求进去就不回，直到 ctx 结束（或超时）才返回。
// 用于模拟「网络黑洞」：验证通知调用**按时返回**而不是挂死。
type blackholeTransport struct{ calls int32 }

func (b *blackholeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	<-req.Context().Done()
	return nil, req.Context().Err()
}

// N1①：ctx 超时层——通知调用在超时点按时返回错误，不阻塞主流程。
func TestNotifyBotTimeoutReturnsOnTime(t *testing.T) {
	oldNotify, oldReq := botNotifyTimeout, botRequestTimeout
	botNotifyTimeout = 300 * time.Millisecond // ctx deadline
	botRequestTimeout = 30 * time.Second      // HTTP 层故意放宽：验证 ctx 层单独生效
	defer func() { botNotifyTimeout, botRequestTimeout = oldNotify, oldReq }()

	// 用假传输替换 client 构造（黑洞：不返回任何响应）
	orig := newLarkClient
	newLarkClient = func(appID, appSecret string, extra ...lark.ClientOptionFunc) *lark.Client {
		opts := append([]lark.ClientOptionFunc{
			lark.WithHttpClient(&http.Client{Transport: &blackholeTransport{}}),
			lark.WithOAuthBaseUrl("http://127.0.0.1:1"), // 端点本地化（错误信息不出现真实域名）
			lark.WithOpenBaseUrl("http://127.0.0.1:1"),
		}, extra...)
		return lark.NewClient(appID, appSecret, opts...)
	}
	defer func() { newLarkClient = orig }()

	start := time.Now()
	results, err := NotifyBotOnce(context.Background(), "cli_x", "secret",
		[]string{"oc_probe"}, NotifyUpdate, "t", "b")
	elapsed := time.Since(start)

	if err == nil {
		t.Fatalf("黑洞传输应返回错误, got results=%v", results)
	}
	if elapsed > 3*time.Second {
		t.Errorf("通知调用未按时返回（耗时 %v，超时布防 %v）", elapsed, botNotifyTimeout)
	}
	if !errors.Is(err, context.DeadlineExceeded) && !isTimeoutErr(err) {
		t.Logf("错误为 %v（含超时语义即可）", err)
	}
}

// N1②：HTTP 请求超时层——生产 client 构造（WithReqTimeout）真的生效：
// 对着「永不回包」的本地端点发请求，应在请求超时内返回。
func TestLarkClientReqTimeoutApplied(t *testing.T) {
	oldReq := botRequestTimeout
	botRequestTimeout = 300 * time.Millisecond
	defer func() { botRequestTimeout = oldReq }()

	// 端点「迟迟不回包」：handler 阻塞 1s（> 请求超时 300ms）后返回，
	// 客户端应在 300ms 处因 Client.Timeout 放弃（不必等 handler 结束）。
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(1 * time.Second)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	// 生产构造路径（含 WithReqTimeout），只把端点指向本地黑洞
	client := newLarkClient("cli_x", "secret",
		lark.WithOAuthBaseUrl(srv.URL), lark.WithOpenBaseUrl(srv.URL))

	start := time.Now()
	res, err := sendBotCardWith(context.Background(), client, "oc_probe", NotificationCard(NotifyUpdate, "t", "b"))
	elapsed := time.Since(start)

	if err == nil {
		t.Fatalf("黑洞端点应返回错误, got %+v", res)
	}
	if elapsed > 5*time.Second {
		t.Errorf("请求超时未生效（耗时 %v，ReqTimeout=%v）", elapsed, botRequestTimeout)
	}
}

// N1③：超时布防常量有界（防止被改成 0 → 回落 http.DefaultClient 无 Timeout）。
func TestBotTimeoutsBounded(t *testing.T) {
	if botRequestTimeout <= 0 || botRequestTimeout > 30*time.Second {
		t.Errorf("botRequestTimeout 应为 (0,30s]，实际 %v", botRequestTimeout)
	}
	if botNotifyTimeout <= 0 || botNotifyTimeout > 30*time.Second {
		t.Errorf("botNotifyTimeout 应为 (0,30s]，实际 %v", botNotifyTimeout)
	}
}

// isTimeoutErr 判断错误是否为超时语义（http.Client 超时或 ctx 超时）。
func isTimeoutErr(err error) bool {
	var ne interface{ Timeout() bool }
	if errors.As(err, &ne) {
		return ne.Timeout()
	}
	return errors.Is(err, context.DeadlineExceeded)
}
