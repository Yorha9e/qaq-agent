package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Yorha9e/qaq-agent/internal/config"
)

func TestChatRequestUsesUnifiedConfigWireMapping(t *testing.T) {
	tests := []struct {
		name            string
		newClient       func(string) *Client
		wantMaxTokens   float64
		wantEffort      string
		wantContext     float64
		wantMaxOutput   int
		omittedOptional []string
	}{
		{
			name: "config defaults",
			newClient: func(baseURL string) *Client {
				return NewFromConfig(config.LLMConfig{BaseURL: baseURL, Model: "test"})
			},
			wantMaxTokens: config.DefaultLLMMaxTokens, wantEffort: config.DefaultLLMReasoningEffort,
			wantContext: config.DefaultLLMContextWindow, wantMaxOutput: config.DefaultLLMMaxTokens,
			omittedOptional: []string{"max_output_tokens"},
		},
		{
			name: "preferred max_output_tokens maps to max_tokens",
			newClient: func(baseURL string) *Client {
				return NewFromConfig(config.LLMConfig{
					BaseURL: baseURL, Model: "test", MaxTokens: 8192, MaxOutputTokens: 131072,
					ReasoningEffort: "max", ContextWindow: 1000000,
				})
			},
			wantMaxTokens: 131072, wantEffort: "max", wantContext: 1000000,
			wantMaxOutput: 131072, omittedOptional: []string{"max_output_tokens"},
		},
		{
			name: "legacy max_tokens remains a config alias",
			newClient: func(baseURL string) *Client {
				return NewFromConfig(config.LLMConfig{BaseURL: baseURL, Model: "test", MaxTokens: 64000})
			},
			wantMaxTokens: 64000, wantEffort: config.DefaultLLMReasoningEffort,
			wantContext: config.DefaultLLMContextWindow, wantMaxOutput: 64000,
			omittedOptional: []string{"max_output_tokens"},
		},
		{
			name: "old New omits new optional fields",
			newClient: func(baseURL string) *Client {
				return New(baseURL, "test", "", 100, 0)
			},
			wantMaxTokens:   100,
			omittedOptional: []string{"max_output_tokens", "reasoning_effort", "context_window"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			requests := make(chan map[string]any, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request map[string]any
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				requests <- request
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, `{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`)
			}))
			defer srv.Close()

			client := tc.newClient(srv.URL)
			if client.MaxOutputTokens != tc.wantMaxOutput {
				t.Fatalf("Client.MaxOutputTokens = %d, want %d", client.MaxOutputTokens, tc.wantMaxOutput)
			}
			if _, err := client.Chat(context.Background(), []Message{{Role: "user", Content: "hi"}}); err != nil {
				t.Fatalf("Chat: %v", err)
			}
			request := <-requests
			if got := request["max_tokens"]; got != tc.wantMaxTokens {
				t.Fatalf("max_tokens = %v, want %v", got, tc.wantMaxTokens)
			}
			if tc.wantEffort != "" {
				if got := request["reasoning_effort"]; got != tc.wantEffort {
					t.Fatalf("reasoning_effort = %v, want %q", got, tc.wantEffort)
				}
				if client.ReasoningEffort != tc.wantEffort {
					t.Fatalf("Client.ReasoningEffort = %q, want %q", client.ReasoningEffort, tc.wantEffort)
				}
			}
			if tc.wantContext != 0 {
				if got := request["context_window"]; got != tc.wantContext {
					t.Fatalf("context_window = %v, want %v", got, tc.wantContext)
				}
				if client.ContextWindow != int(tc.wantContext) {
					t.Fatalf("Client.ContextWindow = %d, want %d", client.ContextWindow, int(tc.wantContext))
				}
			}
			for _, field := range tc.omittedOptional {
				if _, exists := request[field]; exists {
					t.Fatalf("%s must not be sent: %+v", field, request)
				}
			}
		})
	}
}
