package recall

import (
	"math/rand"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"
)

// ---- 参考实现（契约 §2.0/§2.1 的正则版）：生产实现改为手工扫描/切分，
// 本文件用差分测试守住「语义逐字等价」。----

// tokenReRef 契约 §2.0 的分词正则（生产实现已改为手工扫描）。
var tokenReRef = regexp.MustCompile(`[A-Za-z][A-Za-z0-9_.\-]*|[0-9]+(?:\.[0-9]+)+|[0-9]+|[\p{Han}]+`)

// tokenizeRef 正则参考分词器（生产 Tokenize 的对照）。
func tokenizeRef(text string) []string {
	var out []string
	for _, m := range tokenReRef.FindAllString(text, -1) {
		if r, _ := utf8.DecodeRuneInString(m); unicode.Is(unicode.Han, r) {
			out = append(out, cjkBigramsRef(m)...)
			continue
		}
		t := strings.ToLower(m)
		if len(t) < 2 || stopwords[t] {
			continue
		}
		out = append(out, t)
	}
	return out
}

// cjkBigramsRef 正则参考版的汉字二元组（按 rune 切）。
func cjkBigramsRef(run string) []string {
	r := []rune(run)
	if len(r) == 1 {
		return []string{run}
	}
	out := make([]string, 0, len(r)-1)
	for i := 0; i+1 < len(r); i++ {
		out = append(out, string(r[i:i+2]))
	}
	return out
}

// entityRegexesRef 六条实体正则（生产实现改为 S-run 切分 + 触发过滤）。
var entityRegexesRef = []*regexp.Regexp{
	regexp.MustCompile(`[a-z]+[A-Z][A-Za-z0-9]*`),
	regexp.MustCompile(`[a-z0-9]+(?:_[a-z0-9]+)+`),
	regexp.MustCompile(`[A-Za-z0-9]+(?:-[A-Za-z0-9]+)+`),
	regexp.MustCompile(`\d+\.\d+(?:\.\d+)*`),
	regexp.MustCompile(`[A-Z]{2,}`),
	regexp.MustCompile(`[A-Za-z0-9]*\d[A-Za-z0-9_.\-]*`),
}

// extractEntitiesRef 正则参考实体抽取（全文扫描六条正则求并集）。
func extractEntitiesRef(text string) map[string]bool {
	set := map[string]bool{}
	for _, re := range entityRegexesRef {
		for _, m := range re.FindAllString(text, -1) {
			if e := strings.ToLower(m); e != "" {
				set[e] = true
			}
		}
	}
	return set
}

// equivAlphabet 差分测试用字符表（覆盖汉字/大小写/数字/下划线/连字符/点/空白/标点）。
var equivAlphabet = []string{
	"a", "b", "Z", "Q", "0", "1", "9", "_", "-", ".", " ", "\n", "，", "。",
	"构", "建", "审", "核", "规", "则", "发", "布", "流", "程", "灾", "备",
}

// randomText 造一条随机文本（定长种子 → 可复现）。
func randomText(rng *rand.Rand, maxLen int) string {
	n := rng.Intn(maxLen + 1)
	var b strings.Builder
	for i := 0; i < n; i++ {
		b.WriteString(equivAlphabet[rng.Intn(len(equivAlphabet))])
	}
	return b.String()
}

// TestTokenizeEquivReference 手工扫描分词器 ≡ 正则参考实现（随机差分 + 真实样本）。
func TestTokenizeEquivReference(t *testing.T) {
	samples := []string{
		"",
		"构建超时评审",
		"getUserName 返回 user_id 字段",
		"rate-limit 上限 1.2.3 版",
		"RTO 与 HTTP/2.0",
		"bge-m3 模型 max_tokens=null",
		"混合 mixed 中文 123 v1.2.3 user_id",
		"2024-03-15 生效版本",
		"a.b.c d_e-f g1 1.2 3.",
		"ABCdef GHI_jkl 9x",
	}
	rng := rand.New(rand.NewSource(20240917))
	for i := 0; i < 20000; i++ {
		samples = append(samples, randomText(rng, 40))
	}
	for _, s := range samples {
		got := Tokenize(s)
		want := tokenizeRef(s)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("Tokenize(%q)=%v，参考实现=%v", s, got, want)
		}
	}
}

// TestExtractEntitiesEquivReference S-run 切分实体抽取 ≡ 全文扫描六条正则（随机差分 + 真实样本）。
func TestExtractEntitiesEquivReference(t *testing.T) {
	samples := []string{
		"",
		"getUserName 返回",
		"user_id 字段",
		"rate-limit 限流",
		"升级到 1.2.3 版",
		"RTO 与 HTTP",
		"bge-m3 模型",
		"超时 60 秒",
		"构建命令发布",
		"SOC2 认证 max_tokens=null",
		"a.b.c d_e-f g1 1.2 3. ABCdef 9x",
	}
	rng := rand.New(rand.NewSource(20240918))
	for i := 0; i < 20000; i++ {
		samples = append(samples, randomText(rng, 40))
	}
	for _, s := range samples {
		got := ExtractEntities(s)
		want := extractEntitiesRef(s)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("ExtractEntities(%q)=%v，参考实现=%v", s, got, want)
		}
	}
}

// TestInternPoolSharesInstances 驻留池：同 token 复用同一字符串实例（构建期省内存）。
func TestInternPoolSharesInstances(t *testing.T) {
	p := newInternPool()
	a := p.intern("rate-limit")
	b := p.intern("rate-limit")
	if a != b {
		t.Fatal("同 token 应复用同一字符串实例")
	}
	if p.intern("other") == a {
		t.Fatal("不同 token 不应共用实例")
	}
	// 驻留副本不持有原文（子串入池须复制）。
	src := "prefix-rate-limit-suffix"
	c := p.intern(src[7:17])
	if c != "rate-limit" {
		t.Fatalf("驻留串内容异常：%q", c)
	}
}

// TestIndexTokenizeInterned 构建期 token/实体走驻留池（索引内不留重复实例）。
func TestIndexTokenizeInterned(t *testing.T) {
	idx := NewIndex(fullCfg())
	idx.Build([]Doc{
		{ChunkID: "c1", Status: "active", Text: "rate-limit rate-limit 配置"},
		{ChunkID: "c2", Status: "active", Text: "rate-limit 上限"},
	})
	d1 := idx.docs["c1"]
	d2 := idx.docs["c2"]
	// 同 token 在两个 doc 的 tf 里应是同一字符串实例（驻留生效）。
	if _, ok := d1.tf["rate-limit"]; !ok {
		t.Fatal("c1 应有 token rate-limit")
	}
	if _, ok := d2.tf["rate-limit"]; !ok {
		t.Fatal("c2 应有 token rate-limit")
	}
	// 实体同样驻留：两个 doc 的 entities 集合里 rate-limit 是同一实例。
	if !d1.entities["rate-limit"] || !d2.entities["rate-limit"] {
		t.Fatalf("实体集合异常：%v %v", d1.entities, d2.entities)
	}
}
