package recall

import (
	"reflect"
	"testing"
)

func TestExtractEntities(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want map[string]bool
	}{
		{"驼峰", "getUserName 返回", map[string]bool{"getusername": true}},
		{"蛇形", "user_id 字段", map[string]bool{"user_id": true}},
		{"连字符", "rate-limit 限流", map[string]bool{"rate-limit": true}},
		{"版本", "升级到 1.2.3 版", map[string]bool{"1.2.3": true}},
		{"大写缩写", "RTO 与 HTTP", map[string]bool{"rto": true, "http": true}},
		{"含数字标识符", "bge-m3 模型", map[string]bool{"bge-m3": true, "m3": true}}, // 连字符 + 含数字两路正则并集
		{"CJK 中数字", "超时 60 秒", map[string]bool{"60": true}},
		{"无实体", "构建命令发布", map[string]bool{}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := ExtractEntities(c.in)
			if !reflect.DeepEqual(got, c.want) {
				t.Fatalf("ExtractEntities(%q)=%v，期望 %v", c.in, got, c.want)
			}
		})
	}
}

func TestEntityChannel(t *testing.T) {
	idx := NewIndex(Config{PerChannelK: 20, RRFK: 60, PoolCap: 40})
	idx.Build([]Doc{
		{ChunkID: "c_aaa", Project: "p", Scope: "project:p", Status: "active", Text: "配置 rate-limit 与 user_id"},
		{ChunkID: "c_bbb", Project: "p", Scope: "project:p", Status: "active", Text: "只提到 rate-limit"},
		{ChunkID: "c_ccc", Project: "p", Scope: "project:p", Status: "active", Text: "无关内容"},
	})
	vis := allVisible()
	// query 命中两个实体：c_aaa 命中 rate-limit + user_id（2），c_bbb 命中 rate-limit（1）。
	got := idx.entityChannel("rate-limit user_id", vis)
	want := []string{"c_aaa", "c_bbb"} // 命中数降序，同数 chunk_id
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("entityChannel=%v，期望 %v", got, want)
	}
	// query 无实体 token → 空路。
	if got := idx.entityChannel("构建命令", vis); got != nil {
		t.Fatalf("无实体应空路，得 %v", got)
	}
}

func TestEntityChannelTieBreakByID(t *testing.T) {
	idx := NewIndex(Config{PerChannelK: 20})
	idx.Build([]Doc{
		{ChunkID: "c_zzz", Text: "shared_token"},
		{ChunkID: "c_aaa", Text: "shared_token"},
		{ChunkID: "c_mmm", Text: "shared_token"},
	})
	got := idx.entityChannel("shared_token", allVisible())
	want := []string{"c_aaa", "c_mmm", "c_zzz"} // 同命中数按 chunk_id 字典序
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("并列应按 chunk_id：%v，期望 %v", got, want)
	}
}
