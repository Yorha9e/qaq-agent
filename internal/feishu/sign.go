package feishu

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"strconv"
)

// WebhookSign 计算飞书自定义机器人 webhook 签名（契约 §1）：
//
//	sign = base64(HMAC_SHA256(key="{timestamp}\n{secret}", msg=""))
//
// 注意 HMAC 的 key 是 "{timestamp}\n{secret}" 这一整串（含换行），msg 为空串。
// timestamp 为秒级 Unix 时间戳的十进制字符串；secret 为机器人签名密钥（从 config 读）。
func WebhookSign(timestamp int64, secret string) string {
	key := strconv.FormatInt(timestamp, 10) + "\n" + secret
	mac := hmac.New(sha256.New, []byte(key))
	// msg 为空：不写入任何字节
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// WebhookSignStr 是 WebhookSign 的字符串时间戳版本（调用方自行提供秒级时间戳字符串）。
func WebhookSignStr(timestamp, secret string) string {
	key := timestamp + "\n" + secret
	mac := hmac.New(sha256.New, []byte(key))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// VerifyWebhookSign 常量时间比对签名（供单测/入站校验复用）。
func VerifyWebhookSign(timestamp int64, secret, sign string) bool {
	want := WebhookSign(timestamp, secret)
	return hmac.Equal([]byte(want), []byte(sign))
}
