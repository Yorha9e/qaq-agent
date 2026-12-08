package pipeline

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Yorha9e/qaq-agent/internal/client"
	"github.com/Yorha9e/qaq-agent/internal/model"
)

// TestRecheckCitationsIgnoresUnusedLedgerEntry 锁定 F1（管道侧）：
// gen-v3 的「不用 N」条目不得被回验成引用；答案段照抄的引用串照旧计入。
func TestRecheckCitationsIgnoresUnusedLedgerEntry(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/resolve", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(model.ResolveResponse{State: model.AnchorResolved})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	p := &Pipeline{tools: client.NewToolClient(srv.URL, "tok", "")}
	result := &TurnResult{Evidence: []EvidenceOut{
		{SourceRef: "docs/alpha/build.md#构建与发布~0", Text: "构建命令为 make build。"},
		{SourceRef: "notes/alpha/meeting.txt#~1", Text: "旧版用 go build 全量编译。"},
	}}
	answer := strings.Join([]string{
		"①证据核对：",
		"用 1：支撑了构建命令",
		"不用 2：notes/alpha/meeting.txt#~1 是历史结论，不适用于当前版本",
		"②结论与依据：",
		"构建命令是 make build [docs/alpha/build.md#构建与发布~0]",
	}, "\n")

	p.recheckCitations(context.Background(), func(string, map[string]any) {}, result, answer)
	if len(result.Citations) != 1 {
		t.Fatalf("citations=%v, want 只有证据 1", result.Citations)
	}
	if result.Citations[0] != "docs/alpha/build.md#构建与发布~0" {
		t.Fatalf("citation=%q, want 证据 1", result.Citations[0])
	}
}

// ledgerGenV2BodyCases 是 gen-v2 正文里的 ①② 区间反例（复审 F1-P3）：
// 区间里没有 ledger 表头，也没有严格形态的 ledger 条目 → 不得被剥离，
// 区间里的**唯一**引用必须照旧被回验成引用（引用凭空消失 = 口径失真）。
var ledgerGenV2BodyCases = []struct {
	name   string
	answer string
}{
	{
		name: "用 30秒",
		answer: strings.Join([]string{
			"①依据",
			"用 30秒完成核验 [docs/alpha/build.md#构建与发布~0]",
			"②结论：构建命令是 make build",
		}, "\n"),
	},
	{
		name: "用 [ref]",
		answer: strings.Join([]string{
			"①依据",
			"用 [docs/alpha/build.md#构建与发布~0] 支撑结论",
			"②结论：构建命令是 make build",
		}, "\n"),
	},
	{
		name: "不用2个步骤",
		answer: strings.Join([]string{
			"①依据",
			"不用2个步骤即可完成 [docs/alpha/build.md#构建与发布~0]",
			"②结论：构建命令是 make build",
		}, "\n"),
	},
	{
		name: "用 30秒/分",
		answer: strings.Join([]string{
			"①依据",
			"用 30秒/分 完成核验 [docs/alpha/build.md#构建与发布~0]",
			"②结论：构建命令是 make build",
		}, "\n"),
	},
}

// TestRecheckCitationsKeepsGenV2BodyCitation 锁定复审 F1-P3（收紧主路径护栏）：
// gen-v2 正文里的 ①② 区间不得被剥离——区间里的唯一引用必须照旧被回验成引用。
func TestRecheckCitationsKeepsGenV2BodyCitation(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/resolve", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(model.ResolveResponse{State: model.AnchorResolved})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	p := &Pipeline{tools: client.NewToolClient(srv.URL, "tok", "")}
	for _, tc := range ledgerGenV2BodyCases {
		t.Run(tc.name, func(t *testing.T) {
			result := &TurnResult{Evidence: []EvidenceOut{
				{SourceRef: "docs/alpha/build.md#构建与发布~0", Text: "构建命令为 make build。"},
				{SourceRef: "notes/alpha/meeting.txt#~1", Text: "旧版用 go build 全量编译。"},
			}}
			p.recheckCitations(context.Background(), func(string, map[string]any) {}, result, tc.answer)
			if len(result.Citations) != 1 {
				t.Fatalf("citations=%v, want 唯一一条引用（区间不得被剥离）", result.Citations)
			}
			if result.Citations[0] != "docs/alpha/build.md#构建与发布~0" {
				t.Fatalf("citation=%q, want 证据 1", result.Citations[0])
			}
		})
	}
}

// TestRecheckCitationsGenV2Unchanged 锁定 gen-v2 行为不变：
// 答案里出现引用串即回验为引用。
func TestRecheckCitationsGenV2Unchanged(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/resolve", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(model.ResolveResponse{State: model.AnchorResolved})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	p := &Pipeline{tools: client.NewToolClient(srv.URL, "tok", "")}
	result := &TurnResult{Evidence: []EvidenceOut{
		{SourceRef: "docs/alpha/build.md#构建与发布~0", Text: "构建命令为 make build。"},
		{SourceRef: "notes/alpha/meeting.txt#~1", Text: "旧版用 go build 全量编译。"},
	}}
	p.recheckCitations(context.Background(), func(string, map[string]any) {}, result,
		"构建命令是 make build [docs/alpha/build.md#构建与发布~0]。")
	if len(result.Citations) != 1 || result.Citations[0] != "docs/alpha/build.md#构建与发布~0" {
		t.Fatalf("citations=%v, want 证据 1", result.Citations)
	}
}

// ledgerDriftCases 覆盖模型把 SourceRef 写进「不用」的序号位的漂移格式
// （复审 F1-P2：窄正则只认「不用 <数字>：」，这些写法会被漏掉 →
// 弃用证据被回验成引用）。
var ledgerDriftCases = []struct {
	name  string
	entry string
}{
	{"序号位写 SourceRef", "不用 notes/alpha/meeting.txt#~1：历史结论，与本题无关"},
	{"序号后跟括号引用", "不用 2（notes/alpha/meeting.txt#~1）"},
	{"序号后跟逗号引用", "不用 2，notes/alpha/meeting.txt#~1"},
	{"markdown 链接写法", "不用 [2](notes/alpha/meeting.txt#~1)"},
	{"第 N 条加引用", "不用 第2条 notes/alpha/meeting.txt#~1"},
}

// TestRecheckCitationsIgnoresDriftLedgerEntries 锁定复审 F1-P2（管道侧）：
// ledger 段里「不用」条目无论写成哪种漂移格式，证据 2 都不被回验成引用；
// 答案段照抄的引用串照旧计入。
//
// marked=true 走段边界主路径（①…② 整段剥离）；marked=false 走无标记兜底路径。
func TestRecheckCitationsIgnoresDriftLedgerEntries(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/resolve", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(model.ResolveResponse{State: model.AnchorResolved})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	p := &Pipeline{tools: client.NewToolClient(srv.URL, "tok", "")}
	for _, tc := range ledgerDriftCases {
		for _, marked := range []bool{true, false} {
			name := tc.name
			if !marked {
				name += "（无段标记兜底）"
			}
			t.Run(name, func(t *testing.T) {
				result := &TurnResult{Evidence: []EvidenceOut{
					{SourceRef: "docs/alpha/build.md#构建与发布~0", Text: "构建命令为 make build。"},
					{SourceRef: "notes/alpha/meeting.txt#~1", Text: "旧版用 go build 全量编译。"},
				}}
				lines := []string{}
				if marked {
					lines = append(lines, "①证据核对：", "用 1：支撑了构建命令")
				}
				lines = append(lines, tc.entry)
				if marked {
					lines = append(lines, "②结论与依据：")
				}
				lines = append(lines, "构建命令是 make build [docs/alpha/build.md#构建与发布~0]")
				answer := strings.Join(lines, "\n")

				p.recheckCitations(context.Background(), func(string, map[string]any) {}, result, answer)
				if len(result.Citations) != 1 {
					t.Fatalf("citations=%v, want 只有证据 1", result.Citations)
				}
				if result.Citations[0] != "docs/alpha/build.md#构建与发布~0" {
					t.Fatalf("citation=%q, want 证据 1", result.Citations[0])
				}
			})
		}
	}
}
