package feishu

import "testing"

// 参考向量由 openssl 独立计算（key="{ts}\n{secret}", msg=""）：
//
//	ts=1700000000 secret=testsecret       => AOc8oJ7//5OlQlfWC3nRL0R+IkuzcD1FKcAyibRK9Q8=
//	ts=1795854649 secret=s3cr3t-key-xyz   => cC7+j58CNZK64YS7Qw5Po/0GMQT5aRpJY1s5OmWxdio=
func TestWebhookSignVectors(t *testing.T) {
	cases := []struct {
		ts     int64
		secret string
		want   string
	}{
		{1700000000, "testsecret", "AOc8oJ7//5OlQlfWC3nRL0R+IkuzcD1FKcAyibRK9Q8="},
		{1795854649, "s3cr3t-key-xyz", "cC7+j58CNZK64YS7Qw5Po/0GMQT5aRpJY1s5OmWxdio="},
	}
	for _, c := range cases {
		got := WebhookSign(c.ts, c.secret)
		if got != c.want {
			t.Errorf("WebhookSign(%d,%q)=%q, want %q", c.ts, c.secret, got, c.want)
		}
		if !VerifyWebhookSign(c.ts, c.secret, c.want) {
			t.Errorf("VerifyWebhookSign 应对参考向量返回 true")
		}
		if VerifyWebhookSign(c.ts, c.secret, "wrong") {
			t.Errorf("VerifyWebhookSign 不应对错误签名返回 true")
		}
	}
}

func TestWebhookSignStrMatchesInt(t *testing.T) {
	a := WebhookSign(1795854649, "abc")
	b := WebhookSignStr("1795854649", "abc")
	if a != b {
		t.Errorf("字符串/整数时间戳签名应一致: %q vs %q", a, b)
	}
}
