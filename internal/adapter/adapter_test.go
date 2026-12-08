package adapter

import (
	"strings"
	"testing"
)

func TestParseMD(t *testing.T) {
	content := "# 标题\n\n导读文字。\n\n## 构建\nmake build\n\n## 发布\n走 CI"
	blocks, err := Parse(FormatMD, content)
	if err != nil {
		t.Fatal(err)
	}
	// 应有：标题块(导读) + 构建 + 发布 = 3
	if len(blocks) != 3 {
		t.Fatalf("期望 3 块，得 %d: %+v", len(blocks), blocks)
	}
	if blocks[0].Section != "标题" || !strings.Contains(blocks[0].Text, "导读") {
		t.Errorf("块0 错: %+v", blocks[0])
	}
	if blocks[1].Section != "构建" || !strings.Contains(blocks[1].Text, "make build") {
		t.Errorf("块1 错: %+v", blocks[1])
	}
	// block_idx 递增
	for i, b := range blocks {
		if b.BlockIdx != i {
			t.Errorf("块 %d block_idx 应=%d，得 %d", i, i, b.BlockIdx)
		}
	}
	// 摘录指纹
	if blocks[1].QuotePrefix == "" || blocks[1].QuoteSuffix == "" {
		t.Error("应有摘录前后缀指纹")
	}
}

func TestParseText(t *testing.T) {
	content := "第一段内容。\n\n第二段内容。\n\n\n第三段。"
	blocks, err := Parse(FormatText, content)
	if err != nil {
		t.Fatal(err)
	}
	if len(blocks) != 3 {
		t.Fatalf("期望 3 段，得 %d", len(blocks))
	}
	if !strings.Contains(blocks[0].Text, "第一段") {
		t.Errorf("段0 错: %+v", blocks[0])
	}
}

func TestParseStructured(t *testing.T) {
	content := "# 注释行\n规则: A = 1\n\n规则: B = 2\n"
	blocks, err := Parse(FormatStructured, content)
	if err != nil {
		t.Fatal(err)
	}
	if len(blocks) != 2 {
		t.Fatalf("期望 2 条（跳过注释/空行），得 %d: %+v", len(blocks), blocks)
	}
	if !strings.Contains(blocks[0].Text, "A = 1") {
		t.Errorf("条0 错: %+v", blocks[0])
	}
}

func TestParseUnsupported(t *testing.T) {
	_, err := Parse("pdf", "x")
	if err == nil {
		t.Fatal("不支持格式应报错")
	}
}

func TestFingerprintShort(t *testing.T) {
	p, s := fingerprint("短文本")
	if p != "短文本" || s != "短文本" {
		t.Errorf("短文本前后缀应等于自身，得 %q %q", p, s)
	}
}
