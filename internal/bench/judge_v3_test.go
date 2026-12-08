package bench

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func judgeV3Response(facts, extras string, correct int, doubleSided, abstained bool) string {
	return fmt.Sprintf(`{"facts":%s,"extra_claims":%s,"correct":%d,"double_sided":%t,"abstained":%t,"confidence":0.9,"summary":"test"}`,
		facts, extras, correct, doubleSided, abstained)
}

func judgeV3TestServer(t *testing.T, responses ...string) (*httptest.Server, *int32) {
	t.Helper()
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := int(atomic.AddInt32(&calls, 1)) - 1
		if n >= len(responses) {
			n = len(responses) - 1
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{
				"message":       map[string]any{"content": responses[n]},
				"finish_reason": "stop",
			}},
			"usage": map[string]any{"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2},
		})
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func judgeV3Input() JudgeV3Input {
	return JudgeV3Input{
		Question: "q", GoldAnswer: "g", AnswerFacts: []string{"f1"}, ExpectAction: "A0", Answer: "a",
		Evidence: []EvidenceDoc{{SourceRef: "docs/a.md#章节~0", Path: "docs/a.md", Section: "章节", BlockIdx: 0, Text: "证据原文", Status: "active", Version: 1}},
	}
}

func TestJudgeV3ExtraClaimSupportAndDenominatorFlags(t *testing.T) {
	cases := []struct {
		name          string
		extra         string
		wantCorrect   int
		wantSupported int
		wantUnsupport int
		wantUnverify  int
		wantArbit     bool
	}{
		{"supported", `[{"claim":"extra","support":"supported","source_ref":"docs/a.md#章节~0","reason":"明确支持"}]`, 1, 1, 0, 0, false},
		{"unsupported", `[{"claim":"extra","support":"unsupported","source_ref":"docs/a.md#章节~0","reason":"原文矛盾"}]`, 0, 0, 1, 0, false},
		{"unverifiable", `[{"claim":"extra","support":"unverifiable","source_ref":"","reason":"证据不足"}]`, 0, 0, 0, 1, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			response := judgeV3Response(`[{"fact":"f1","verdict":1,"reason":"ok"}]`, tc.extra, 1, false, false)
			srv, _ := judgeV3TestServer(t, response)
			j := NewJudgeV3(srv.URL, "test-model", "", 1024)
			out := j.Judge(context.Background(), judgeV3Input())
			if out.Error != "" {
				t.Fatalf("Error=%q", out.Error)
			}
			if !out.Judged || out.Correct != tc.wantCorrect || len(out.SupportedExtra) != tc.wantSupported ||
				len(out.UnsupportedExtra) != tc.wantUnsupport || len(out.UnverifiableExtra) != tc.wantUnverify ||
				out.ArbitrationNeeded != tc.wantArbit {
				t.Fatalf("unexpected v3 result: %+v", out)
			}
			if out.Version != JudgeVersionV3 || out.Model != "test-model" || out.Temperature != 0 || out.Raw != response {
				t.Fatalf("metadata/raw not recorded: %+v", out)
			}
		})
	}
}

func TestJudgeV3ActionAndAbstainConflicts(t *testing.T) {
	cases := []struct {
		name    string
		action  string
		double  bool
		abstain bool
	}{
		{"A3 requires double sided", "A3", false, false},
		{"A3 cannot abstain", "A3", true, true},
		{"A4 requires abstain", "A4", false, false},
		{"A0 cannot double sided", "A0", true, false},
		{"A0 cannot abstain", "A0", false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			response := judgeV3Response(`[{"fact":"f1","verdict":1,"reason":"ok"}]`, `[]`, 1, tc.double, tc.abstain)
			srv, _ := judgeV3TestServer(t, response)
			in := judgeV3Input()
			in.ExpectAction = tc.action
			out := NewJudgeV3(srv.URL, "m", "", 1024).Judge(context.Background(), in)
			if out.Error != "" || out.Correct != 0 || !out.VerdictCorrectConflict {
				t.Fatalf("conflict not enforced: %+v", out)
			}
		})
	}
}

func TestJudgeV3FactCountContractAndRetry(t *testing.T) {
	response := judgeV3Response(`[{"fact":"f1","verdict":1,"reason":"ok"}]`, `[]`, 1, false, false)
	srv, calls := judgeV3TestServer(t, response)
	in := judgeV3Input()
	in.AnswerFacts = []string{"f1", "f2"}
	out := NewJudgeV3(srv.URL, "m", "", 1024).Judge(context.Background(), in)
	if out.Error != JudgeV3FactCountMismatch || out.Retries != 1 || atomic.LoadInt32(calls) != 2 {
		t.Fatalf("fact-count contract/retry failed: out=%+v calls=%d", out, atomic.LoadInt32(calls))
	}
	if out.FactCountMatch {
		t.Fatalf("FactCountMatch should be false: %+v", out)
	}
	if out.Correct != 0 || out.Judged || out.FactsTotal != 1 || out.FactsCovered != 1 {
		t.Fatalf("fact-count error must be fail-closed with fact counts: %+v", out)
	}
}

func TestJudgeV3ZeroFactsDiscardsInventedFactAndContinues(t *testing.T) {
	response := judgeV3Response(`[{"fact":"invented","verdict":1,"reason":"ok"}]`, `[]`, 1, false, false)
	srv, _ := judgeV3TestServer(t, response)
	in := judgeV3Input()
	in.AnswerFacts = nil
	out := NewJudgeV3(srv.URL, "m", "", 1024).Judge(context.Background(), in)
	if out.Error != "" || !out.Judged || out.Correct != 1 || !out.ZeroFactExtrasDiscarded {
		t.Fatalf("zero-fact invented facts should be discarded and evaluation continue: %+v", out)
	}
	if len(out.Facts) != 0 || !out.FactCountMatch || !out.FactTextMatch || out.FactsTotal != 0 {
		t.Fatalf("zero-fact contract not normalized: %+v", out)
	}
}

func TestJudgeV3TruncatedAndContractErrorsAreFailClosed(t *testing.T) {
	t.Run("truncated valid json", func(t *testing.T) {
		content := judgeV3Response(`[{"fact":"f1","verdict":1,"reason":"ok"}]`, `[]`, 1, false, false)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []any{map[string]any{"message": map[string]any{"content": content}, "finish_reason": "length"}},
			})
		}))
		defer srv.Close()
		out := NewJudgeV3(srv.URL, "m", "", 1024).Judge(context.Background(), judgeV3Input())
		if out.Error != JudgeV3ParseFailed || out.Correct != 0 || out.Judged || out.FactCountMatch || out.FactsTotal != 1 || out.FactsCovered != 1 {
			t.Fatalf("truncated output must fail closed: %+v", out)
		}
	})
	t.Run("invalid extra support", func(t *testing.T) {
		content := judgeV3Response(`[{"fact":"f1","verdict":1,"reason":"ok"}]`,
			`[{"claim":"extra","support":"maybe","reason":"bad"}]`, 1, false, false)
		srv, _ := judgeV3TestServer(t, content)
		out := NewJudgeV3(srv.URL, "m", "", 1024).Judge(context.Background(), judgeV3Input())
		if out.Error != JudgeV3ContractFailed || out.Correct != 0 || out.Judged || out.FactCountMatch || out.FactsTotal != 1 || out.FactsCovered != 1 {
			t.Fatalf("contract error must fail closed with fact counts: %+v", out)
		}
	})
}

func TestJudgeV3AlignsFactsAndMarksTextFallback(t *testing.T) {
	t.Run("reordered", func(t *testing.T) {
		response := judgeV3Response(`[{"fact":"f2","verdict":1,"reason":"ok"},{"fact":"f1","verdict":1,"reason":"ok"}]`, `[]`, 1, false, false)
		srv, _ := judgeV3TestServer(t, response)
		in := judgeV3Input()
		in.AnswerFacts = []string{"f1", "f2"}
		out := NewJudgeV3(srv.URL, "m", "", 1024).Judge(context.Background(), in)
		if out.Error != "" || !out.FactTextMatch || out.FactAlignmentFallback || out.Facts[0].Fact != "f1" || out.Facts[1].Fact != "f2" {
			t.Fatalf("fact alignment failed: %+v", out)
		}
	})
	t.Run("text fallback", func(t *testing.T) {
		response := judgeV3Response(`[{"fact":"model wording","verdict":1,"reason":"ok"}]`, `[]`, 1, false, false)
		srv, _ := judgeV3TestServer(t, response)
		out := NewJudgeV3(srv.URL, "m", "", 1024).Judge(context.Background(), judgeV3Input())
		if out.Error != "" || out.FactTextMatch || !out.FactAlignmentFallback {
			t.Fatalf("fallback not disclosed: %+v", out)
		}
	})
}

func TestJudgeV3RetriesParseFailureOnce(t *testing.T) {
	valid := judgeV3Response(`[{"fact":"f1","verdict":1,"reason":"ok"}]`, `[]`, 1, false, false)
	srv, calls := judgeV3TestServer(t, "not-json", valid)
	out := NewJudgeV3(srv.URL, "m", "", 1024).Judge(context.Background(), judgeV3Input())
	if out.Error != "" || out.Retries != 1 || out.Raw != valid || atomic.LoadInt32(calls) != 2 {
		t.Fatalf("parse retry failed: out=%+v calls=%d", out, atomic.LoadInt32(calls))
	}
}

func TestJudgeV3NoEvidenceFailClosedWithoutLLM(t *testing.T) {
	srv, calls := judgeV3TestServer(t, judgeV3Response(`[]`, `[]`, 1, false, false))
	in := judgeV3Input()
	in.Evidence = nil
	out := NewJudgeV3(srv.URL, "m", "", 1024).Judge(context.Background(), in)
	if out.Error != JudgeV3NoEvidence || out.Correct != 0 || out.Judged || atomic.LoadInt32(calls) != 0 {
		t.Fatalf("no_evidence must fail closed without LLM: out=%+v calls=%d", out, atomic.LoadInt32(calls))
	}
}

func TestJudgeV3PromptIncludesEvidenceAndTruncation(t *testing.T) {
	in := judgeV3Input()
	prompt := buildJudgeV3User(in)
	for _, want := range []string{"[证据文本]", "docs/a.md#章节~0", "证据原文"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("v3 prompt missing %q: %s", want, prompt)
		}
	}
	in.Evidence[0].Text = strings.Repeat("证据原文", 40)
	limited, truncated := buildJudgeV3UserLimited(in, 80)
	if !truncated || !strings.Contains(limited, "证据文本已按长度上限截断") {
		t.Fatalf("evidence truncation not disclosed: truncated=%t prompt=%s", truncated, limited)
	}
	if JudgePromptSHA256V3() == JudgePromptSHA256() {
		t.Fatal("v3 prompt hash must be independent from v2")
	}
}

func TestJudgeV2PromptHashUnchanged(t *testing.T) {
	const want = "d660c045f3fdefe08bc1ec0f33dab0d6a54f12fee487353a7dc112bc6beed3ba"
	if got := JudgePromptSHA256(); got != want {
		t.Fatalf("judge-v2 prompt hash changed: got %s want %s", got, want)
	}
	if strings.Contains(buildJudgeUser(JudgeInput{Question: "q"}), "[证据文本]") {
		t.Fatal("judge-v2 prompt must remain evidence-free")
	}
}

func TestJudgeV3RecordsLLMDiagnostics(t *testing.T) {
	response := judgeV3Response(`[{"fact":"f1","verdict":1,"reason":"ok"}]`, `[]`, 1, false, false)
	srv, _ := judgeV3TestServer(t, response)
	out := NewJudgeV3(srv.URL, "test", "", 128).Judge(context.Background(), judgeV3Input())
	if out.Error != "" || !out.Judged {
		t.Fatalf("JudgeV3: %+v", out)
	}
	if out.SawDone || out.ContentChars != len([]rune(response)) || out.ReasoningChars != 0 || out.CloseReason != "non_stream" {
		t.Fatalf("judge-v3 diagnostics missing: %+v", out)
	}
}
