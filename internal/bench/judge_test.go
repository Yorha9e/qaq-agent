package bench

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestParseJudgeClean(t *testing.T) {
	content := `{"facts":[{"fact":"f1","verdict":1,"reason":"ok"},{"fact":"f2","verdict":0,"reason":"missing"}],"correct":0,"double_sided":false,"abstained":false,"confidence":0.8,"summary":"partial"}`
	out := parseJudge(content)
	if out.Correct != 0 {
		t.Errorf("Correct=%d want 0", out.Correct)
	}
	if len(out.Facts) != 2 {
		t.Fatalf("facts=%d want 2", len(out.Facts))
	}
	if out.Facts[0].Verdict != 1 || out.Facts[1].Verdict != 0 {
		t.Errorf("verdicts wrong: %+v", out.Facts)
	}
	if out.Confidence != 0.8 {
		t.Errorf("confidence=%v", out.Confidence)
	}
	if out.Error != "" {
		t.Errorf("正常输出不应有 Error，实际 %q", out.Error)
	}
}

func TestParseJudgeProseWrapped(t *testing.T) {
	// 推理模型可能在 JSON 外带说明——应提取首个完整 JSON 对象。
	content := "下面是评判：\n{\"facts\":[{\"fact\":\"f1\",\"verdict\":1,\"reason\":\"r\"}],\"correct\":1,\"double_sided\":true,\"abstained\":false,\"confidence\":0.9,\"summary\":\"good\"}\n以上。"
	out := parseJudge(content)
	if out.Correct != 1 {
		t.Errorf("Correct=%d want 1", out.Correct)
	}
	if !out.DoubleSided {
		t.Errorf("DoubleSided 应 true")
	}
	if out.FactsCovered != 0 { // parseJudge 不算 covered（由 Judge 填）
		_ = out.FactsCovered
	}
}

// F2：空/截断/非法 JSON → 哨兵 judge_parse_failed（不得静默计成「答案错」）。
func TestParseJudgeSentinel(t *testing.T) {
	cases := []struct {
		name    string
		content string
	}{
		{"empty", ""},
		{"blank", "   \n\t "},
		{"no-json", "完全不是 JSON"},
		{"truncated", `{"facts":[{"fact":"f1","verdict":1}`}, // 半截 JSON
		{"truncated-nobrace", `{"correct":1`},                // 截断且无闭合
		{"invalid-json", `{"facts": [oops]}`},                // 非法 JSON
	}
	for _, c := range cases {
		out := parseJudge(c.content)
		if out.Error != JudgeParseFailed {
			t.Errorf("%s: Error=%q want %q", c.name, out.Error, JudgeParseFailed)
		}
		if out.Correct != 0 {
			t.Errorf("%s: 不可判时 Correct 应为 0", c.name)
		}
	}
}

func TestParseJudgeMalformed(t *testing.T) {
	// 无 JSON：不应 panic，返回零值 + Correct 归一为 0 + 哨兵。
	out := parseJudge("完全不是 JSON")
	if out.Correct != 0 {
		t.Errorf("malformed Correct=%d want 0", out.Correct)
	}
	if len(out.Facts) != 0 {
		t.Errorf("malformed facts 应为空")
	}
	if out.Error != JudgeParseFailed {
		t.Errorf("malformed Error=%q want %q", out.Error, JudgeParseFailed)
	}
}

func TestParseJudgeCorrectNormalized(t *testing.T) {
	// correct 非 1 值应归一为 0。
	out := parseJudge(`{"correct":5,"facts":[]}`)
	if out.Correct != 0 {
		t.Errorf("correct=5 应归一为 0，got %d", out.Correct)
	}
	if out.Error != "" {
		t.Errorf("可解析输出不应置哨兵，实际 %q", out.Error)
	}
}

func TestBuildJudgeUser(t *testing.T) {
	in := JudgeInput{
		Question: "Q?", GoldAnswer: "GA", AnswerFacts: []string{"fact1", "fact2"},
		Judging: "rubric", Notes: "双面呈现", ExpectAction: "A3", Answer: "A",
	}
	u := buildJudgeUser(in)
	for _, want := range []string{"[问题] Q?", "[标准答案] GA", "1. fact1", "2. fact2", "[评分口径 notes] 双面呈现", "[期望动作] A3", "[待评答案] A"} {
		if !contains(u, want) {
			t.Errorf("judge user 缺少 %q", want)
		}
	}
}

func contains(s, sub string) bool {
	return len(sub) == 0 || (len(s) >= len(sub) && indexOf(s, sub) >= 0)
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

func judgeTestServer(t *testing.T, content string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{
				"message":       map[string]any{"content": content},
				"finish_reason": "stop",
			}},
			"usage": map[string]any{"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2},
		})
	}))
}

func TestJudgeFactCountContract(t *testing.T) {
	cases := []struct {
		name                string
		expected            []string
		response            string
		wantErr             string
		wantCorrect         int
		wantFallback        bool
		wantVerdictConflict bool
	}{
		{
			name: "missing fact", expected: []string{"f1", "f2"},
			response: `{"facts":[{"fact":"f1","verdict":1,"reason":"ok"}],"correct":0,"double_sided":false,"abstained":false,"confidence":0.5,"summary":"x"}`,
			wantErr:  JudgeFactCountMismatch,
		},
		{
			name: "invented fact when none expected is discarded", expected: nil,
			response:    `{"facts":[{"fact":"invented","verdict":1,"reason":"ok"}],"correct":1,"double_sided":false,"abstained":false,"confidence":0.5,"summary":"x"}`,
			wantCorrect: 1,
		},
		{
			name: "zero facts keeps model correct", expected: nil,
			response:    `{"facts":[],"correct":1,"double_sided":false,"abstained":false,"confidence":0.5,"summary":"x"}`,
			wantCorrect: 1,
		},
		{
			name: "matching facts are pinned to question text", expected: []string{"fixed1", "fixed2"},
			response: `{"facts":[{"fact":"fixed1","verdict":1,"reason":"ok"},{"fact":"fixed2","verdict":0,"reason":"missing"}],"correct":0,"double_sided":false,"abstained":false,"confidence":0.5,"summary":"x"}`,
		},
		{
			name: "reordered facts are aligned by text", expected: []string{"fixed1", "fixed2"},
			response: `{"facts":[{"fact":"fixed2","verdict":0,"reason":"missing"},{"fact":"fixed1","verdict":1,"reason":"ok"}],"correct":0,"double_sided":false,"abstained":false,"confidence":0.5,"summary":"x"}`,
		},
		{
			name: "correct preserves model rejection", expected: []string{"fixed1", "fixed2"},
			response:    `{"facts":[{"fact":"fixed1","verdict":1,"reason":"ok"},{"fact":"fixed2","verdict":1,"reason":"ok"}],"correct":0,"double_sided":false,"abstained":false,"confidence":0.5,"summary":"x"}`,
			wantCorrect: 0, wantVerdictConflict: true,
		},
		{
			name: "correct rejects verdict failure", expected: []string{"fixed1", "fixed2"},
			response:    `{"facts":[{"fact":"fixed1","verdict":1,"reason":"ok"},{"fact":"fixed2","verdict":0,"reason":"missing"}],"correct":1,"double_sided":false,"abstained":false,"confidence":0.5,"summary":"x"}`,
			wantCorrect: 0, wantVerdictConflict: true,
		},
		{
			name: "fact text mismatch falls back with flag", expected: []string{"fixed1", "fixed2"},
			response:    `{"facts":[{"fact":"model wording 1","verdict":1,"reason":"ok"},{"fact":"fixed2","verdict":0,"reason":"missing"}],"correct":0,"double_sided":false,"abstained":false,"confidence":0.5,"summary":"x"}`,
			wantCorrect: 0, wantFallback: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := judgeTestServer(t, tc.response)
			defer srv.Close()
			j := NewJudge(srv.URL, "test-model", "", 1024)
			out := j.Judge(context.Background(), JudgeInput{Question: "q", GoldAnswer: "g", AnswerFacts: tc.expected, Answer: "a"})
			if out.Error != tc.wantErr {
				t.Fatalf("Error=%q want %q", out.Error, tc.wantErr)
			}
			if out.ExpectedFacts != len(tc.expected) {
				t.Fatalf("ExpectedFacts=%d want %d", out.ExpectedFacts, len(tc.expected))
			}
			if tc.wantErr == "" {
				if !out.FactCountMatch {
					t.Fatalf("fact count not matched: %+v", out)
				}
				if out.FactAlignmentFallback != tc.wantFallback {
					t.Fatalf("FactAlignmentFallback=%t want %t", out.FactAlignmentFallback, tc.wantFallback)
				}
				if !tc.wantFallback && !out.FactTextMatch {
					t.Fatalf("fact text not matched: %+v", out)
				}
				if len(tc.expected) > 0 && !tc.wantFallback && (out.Facts[0].Fact != "fixed1" || out.Facts[1].Fact != "fixed2") {
					t.Fatalf("fact contract not pinned: %+v", out)
				}
				if len(tc.expected) == 0 && len(out.Facts) != 0 {
					t.Fatalf("zero-fact question must keep facts empty: %+v", out)
				}
				if out.Correct != tc.wantCorrect {
					t.Fatalf("Correct=%d want %d", out.Correct, tc.wantCorrect)
				}
				if out.VerdictCorrectConflict != tc.wantVerdictConflict {
					t.Fatalf("VerdictCorrectConflict=%t want %t", out.VerdictCorrectConflict, tc.wantVerdictConflict)
				}
			}
		})
	}
}

func TestJudgeRecordsLLMDiagnostics(t *testing.T) {
	response := `{"facts":[],"correct":1,"double_sided":false,"abstained":false,"confidence":1.0,"summary":"ok"}`
	srv := judgeTestServer(t, response)
	defer srv.Close()
	out := NewJudge(srv.URL, "test", "", 128).Judge(context.Background(), JudgeInput{
		Question: "q", GoldAnswer: "g", ExpectAction: "A0", Answer: "a",
	})
	if out.Error != "" {
		t.Fatalf("Judge: %v", out.Error)
	}
	if out.SawDone || out.ContentChars != len([]rune(response)) || out.ReasoningChars != 0 || out.CloseReason != "non_stream" {
		t.Fatalf("judge diagnostics missing: %+v", out)
	}
}

func TestJudgeIncompleteSSEKeepsDiagnosticsAndFailsClosed(t *testing.T) {
	const partial = "partial"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"" + partial + "\"}}]}\n\n"))
	}))
	defer srv.Close()
	judge := NewJudge(srv.URL, "test", "", 128)
	judge.SetStream(true)
	out := judge.Judge(context.Background(), JudgeInput{
		Question: "q", GoldAnswer: "g", ExpectAction: "A0", Answer: "a",
	})
	if out.Error == "" || !strings.Contains(out.Error, "incomplete SSE") || out.Correct != 0 {
		t.Fatalf("incomplete judge SSE must fail closed: %+v", out)
	}
	if out.SawDone || out.ContentChars != len([]rune(partial)) || out.CloseReason != "eof_without_done" {
		t.Fatalf("judge partial diagnostics missing: %+v", out)
	}
}
