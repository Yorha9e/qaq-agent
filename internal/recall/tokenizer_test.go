package recall

import (
	"reflect"
	"testing"
)

func TestTokenize(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want []string
	}{
		{"英文+停用词", "the build of a system", []string{"build", "system"}},
		{"标识符保留下划线连字符点", "make_build foo-bar v1.2.3", []string{"make_build", "foo-bar", "v1.2.3"}},
		{"版本数值", "1.2.3 与 60", []string{"1.2.3", "与", "60"}},
		{"CJK bigram", "构建命令", []string{"构建", "建命", "命令"}},
		{"CJK 单字", "发", []string{"发"}},
		{"中英混合", "超时 timeout 60 秒", []string{"超时", "timeout", "60", "秒"}},
		{"单字母被长度过滤", "x a build", []string{"build"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := Tokenize(c.in)
			if !reflect.DeepEqual(got, c.want) {
				t.Fatalf("Tokenize(%q)=%v，期望 %v", c.in, got, c.want)
			}
		})
	}
}

func TestTokenizeQueryDocConsistency(t *testing.T) {
	// query 与文档用同一分词器：同串必得同 token（RRF/BM25 前提）。
	s := "RTO 4h 灾备切换 rate-limit"
	if !reflect.DeepEqual(Tokenize(s), Tokenize(s)) {
		t.Fatal("同一分词器应确定")
	}
}

func TestTitleText(t *testing.T) {
	cases := []struct{ path, section, want string }{
		{"docs/rules.md", "超时设置", "rules 超时设置"},
		{"alpha.md", "", "alpha "},
		{`a\b\win.md`, "sec", "win sec"},
		{"noext", "s", "noext s"},
	}
	for _, c := range cases {
		if got := TitleText(c.path, c.section); got != c.want {
			t.Fatalf("TitleText(%q,%q)=%q，期望 %q", c.path, c.section, got, c.want)
		}
	}
}

func TestIsSignificant(t *testing.T) {
	if !isSignificant("build") || !isSignificant("60") || !isSignificant("超时") {
		t.Fatal("build/60/超时 应显著")
	}
	if isSignificant("go") || isSignificant("of") {
		t.Fatal("go/of 不应显著")
	}
}
