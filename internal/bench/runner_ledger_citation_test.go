package bench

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

// ledgerCitationServer 起一个只回 resolve 的假服务端：抽取器逐个 /v1/resolve。
func ledgerCitationServer(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/resolve", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(model.ResolveResponse{State: model.AnchorResolved})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// TestExtractCitationsIgnoresUnusedLedgerEntry 锁定 F1：
// gen-v3 的证据核对段写「不用 2」时，证据 2 不得被计为引用；
// 答案段照抄的引用串照旧计入。
func TestExtractCitationsIgnoresUnusedLedgerEntry(t *testing.T) {
	srv := ledgerCitationServer(t)
	runner := &Runner{tools: client.NewToolClient(srv.URL, "tok", "")}
	ev := []EvidenceRef{
		{SourceRef: "docs/alpha/build.md#构建与发布~0", Text: "构建命令为 make build。"},
		{SourceRef: "notes/alpha/meeting.txt#~1", Text: "旧版用 go build 全量编译。"},
	}
	answer := strings.Join([]string{
		"①证据核对：",
		"用 1：支撑了构建命令",
		"不用 2：历史结论，与本题无关",
		"②结论与依据：",
		"构建命令是 make build [docs/alpha/build.md#构建与发布~0]",
		"③credit_notes: 使用 docs/alpha/build.md#构建与发布~0。",
	}, "\n")

	citations := runner.extractCitations(context.Background(), answer, ev)
	if len(citations) != 1 {
		t.Fatalf("citations=%+v, want 只有证据 1", citations)
	}
	if citations[0].SourceRef != "docs/alpha/build.md#构建与发布~0" {
		t.Fatalf("citation=%q, want 证据 1", citations[0].SourceRef)
	}
}

// TestExtractCitationsIgnoresUnusedLedgerEntryWithRefInReason 覆盖模型在
// 「不用」理由里顺带写出证据串的情况：明确弃用的证据仍不得被计为引用。
func TestExtractCitationsIgnoresUnusedLedgerEntryWithRefInReason(t *testing.T) {
	srv := ledgerCitationServer(t)
	runner := &Runner{tools: client.NewToolClient(srv.URL, "tok", "")}
	ev := []EvidenceRef{
		{SourceRef: "docs/alpha/build.md#构建与发布~0", Text: "构建命令为 make build。"},
		{SourceRef: "notes/alpha/meeting.txt#~1", Text: "旧版用 go build 全量编译。"},
	}
	answer := strings.Join([]string{
		"①证据核对：",
		"用 1：支撑了构建命令",
		"不用 2：notes/alpha/meeting.txt#~1 是历史结论，不适用于当前版本",
		"②结论与依据：",
		"构建命令是 make build [docs/alpha/build.md#构建与发布~0]",
	}, "\n")

	citations := runner.extractCitations(context.Background(), answer, ev)
	if len(citations) != 1 {
		t.Fatalf("citations=%+v, want 只有证据 1", citations)
	}
	if citations[0].SourceRef != "docs/alpha/build.md#构建与发布~0" {
		t.Fatalf("citation=%q, want 证据 1", citations[0].SourceRef)
	}
}

// ledgerDriftCases 覆盖模型把 SourceRef 写进「不用」的序号位的漂移格式
// （复审 F1-P2：窄正则只认「不用 <数字>：」，这些写法会被漏掉 →
// 弃用证据被计成引用）。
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

// TestExtractCitationsIgnoresDriftLedgerEntries 锁定复审 F1-P2：
// ledger 段里「不用」条目无论写成哪种漂移格式，证据 2 都不被计为引用；
// 答案段照抄的引用串照旧计入。
//
// marked=true 走段边界主路径（①…② 整段剥离）；marked=false 走无标记兜底路径。
func TestExtractCitationsIgnoresDriftLedgerEntries(t *testing.T) {
	srv := ledgerCitationServer(t)
	runner := &Runner{tools: client.NewToolClient(srv.URL, "tok", "")}
	ev := []EvidenceRef{
		{SourceRef: "docs/alpha/build.md#构建与发布~0", Text: "构建命令为 make build。"},
		{SourceRef: "notes/alpha/meeting.txt#~1", Text: "旧版用 go build 全量编译。"},
	}
	for _, tc := range ledgerDriftCases {
		for _, marked := range []bool{true, false} {
			name := tc.name
			if !marked {
				name += "（无段标记兜底）"
			}
			t.Run(name, func(t *testing.T) {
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

				citations := runner.extractCitations(context.Background(), answer, ev)
				if len(citations) != 1 {
					t.Fatalf("citations=%+v, want 只有证据 1", citations)
				}
				if citations[0].SourceRef != "docs/alpha/build.md#构建与发布~0" {
					t.Fatalf("citation=%q, want 证据 1", citations[0].SourceRef)
				}
			})
		}
	}
}

// ledgerGenV2BodyCases 是 gen-v2 正文里的 ①② 区间反例（复审 F1-P3）：
// 区间里没有 ledger 表头，也没有严格形态的 ledger 条目 → 不得被剥离，
// 区间里的**唯一**引用必须照旧计为引用（引用凭空消失 = 口径失真）。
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

// TestExtractCitationsKeepsGenV2BodyCitation 锁定复审 F1-P3（收紧主路径护栏）：
// gen-v2 正文里的 ①② 区间不得被剥离——区间里的唯一引用必须照旧计为引用。
func TestExtractCitationsKeepsGenV2BodyCitation(t *testing.T) {
	srv := ledgerCitationServer(t)
	runner := &Runner{tools: client.NewToolClient(srv.URL, "tok", "")}
	ev := []EvidenceRef{
		{SourceRef: "docs/alpha/build.md#构建与发布~0", Text: "构建命令为 make build。"},
		{SourceRef: "notes/alpha/meeting.txt#~1", Text: "旧版用 go build 全量编译。"},
	}
	for _, tc := range ledgerGenV2BodyCases {
		t.Run(tc.name, func(t *testing.T) {
			citations := runner.extractCitations(context.Background(), tc.answer, ev)
			if len(citations) != 1 {
				t.Fatalf("citations=%+v, want 唯一一条引用（区间不得被剥离）", citations)
			}
			if citations[0].SourceRef != "docs/alpha/build.md#构建与发布~0" {
				t.Fatalf("citation=%q, want 证据 1", citations[0].SourceRef)
			}
		})
	}
}

// TestExtractCitationsGenV2Unchanged 锁定 gen-v2 行为不变：
// 答案里出现引用串即计为引用，编号 [n] 形式照旧生效。
func TestExtractCitationsGenV2Unchanged(t *testing.T) {
	srv := ledgerCitationServer(t)
	runner := &Runner{tools: client.NewToolClient(srv.URL, "tok", "")}
	ev := []EvidenceRef{
		{SourceRef: "docs/alpha/build.md#构建与发布~0", Text: "构建命令为 make build。"},
		{SourceRef: "notes/alpha/meeting.txt#~1", Text: "旧版用 go build 全量编译。"},
	}
	cases := []struct {
		name, answer string
		want         []string
	}{
		{
			name:   "字面引用串",
			answer: "构建命令是 make build [docs/alpha/build.md#构建与发布~0]。",
			want:   []string{"docs/alpha/build.md#构建与发布~0"},
		},
		{
			name:   "编号引用",
			answer: "构建命令是 make build [2]。",
			want:   []string{"notes/alpha/meeting.txt#~1"},
		},
		{
			name:   "两条都引",
			answer: "构建命令是 make build [docs/alpha/build.md#构建与发布~0]，旧版用 go build [notes/alpha/meeting.txt#~1]。",
			want:   []string{"docs/alpha/build.md#构建与发布~0", "notes/alpha/meeting.txt#~1"},
		},
		{
			name:   "无引用",
			answer: "构建命令是 make build。",
			want:   nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			citations := runner.extractCitations(context.Background(), tc.answer, ev)
			got := make([]string, 0, len(citations))
			for _, c := range citations {
				got = append(got, c.SourceRef)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("citations=%v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("citations=%v, want %v", got, tc.want)
				}
			}
		})
	}
}
