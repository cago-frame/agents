package anthropics

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/cago-frame/agents/provider"
)

// sendThinking 发一次带思考配置的请求，返回服务端收到的 JSON body。
func sendThinking(t *testing.T, model string, effort provider.ThinkingEffort, maxTokens int) map[string]any {
	t.Helper()
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("decode request: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"msg_1","type":"message","role":"assistant","model":"m",
			"stop_reason":"end_turn","content":[{"type":"text","text":"ok"}],
			"usage":{"input_tokens":1,"output_tokens":1}}`)
	}))
	defer srv.Close()
	noRetry := 0
	p := NewProvider(Config{APIKey: "test", BaseURL: srv.URL, MaxRetries: &noRetry})
	if _, err := p.ChatCompletion(context.Background(), &provider.CompletionRequest{
		Model:     model,
		Messages:  []provider.Message{{Role: provider.RoleUser, Content: "hi"}},
		MaxTokens: &maxTokens,
		Thinking:  &provider.ThinkingConfig{Effort: effort},
	}); err != nil {
		t.Fatalf("ChatCompletion: %v", err)
	}
	return body
}

func TestThinkingWire_AdaptiveForClaude46AndLater(t *testing.T) {
	tests := []struct {
		model       string
		effort      provider.ThinkingEffort
		wantEffort  string
		wantDisplay any // nil = 不带 display
	}{
		{"claude-opus-5-5", provider.ThinkingMedium, "medium", "summarized"},
		{"claude-sonnet-5", provider.ThinkingXHigh, "xhigh", "summarized"},
		{"claude-opus-4-7", provider.ThinkingMax, "max", "summarized"},
		{"claude-opus-4.8", provider.ThinkingLow, "low", "summarized"},
		{"anthropic/claude-fable-5-2", provider.ThinkingHigh, "high", "summarized"},
		{"us.anthropic.claude-opus-4-7-v1:0", provider.ThinkingHigh, "high", "summarized"},
		// 4.6 没有 xhigh，降为 high；4.6 默认就回传摘要，不带 display。
		{"claude-sonnet-4-6", provider.ThinkingXHigh, "high", nil},
		{"claude-opus-4-6", provider.ThinkingMax, "max", nil},
	}
	for _, tt := range tests {
		t.Run(tt.model, func(t *testing.T) {
			body := sendThinking(t, tt.model, tt.effort, 1024)
			thinking, _ := body["thinking"].(map[string]any)
			if thinking["type"] != "adaptive" {
				t.Fatalf("thinking = %v, want type adaptive", body["thinking"])
			}
			if _, has := thinking["budget_tokens"]; has {
				t.Errorf("adaptive thinking must not carry budget_tokens: %v", thinking)
			}
			if thinking["display"] != tt.wantDisplay {
				t.Errorf("display = %v, want %v", thinking["display"], tt.wantDisplay)
			}
			out, _ := body["output_config"].(map[string]any)
			if out["effort"] != tt.wantEffort {
				t.Errorf("output_config = %v, want effort %q", body["output_config"], tt.wantEffort)
			}
			// adaptive 不受 budget<max_tokens 约束，max_tokens 原样发出。
			if body["max_tokens"] != float64(1024) {
				t.Errorf("max_tokens = %v, want 1024", body["max_tokens"])
			}
		})
	}
}

func TestThinkingWire_BudgetForOlderAndUnknownModels(t *testing.T) {
	for _, model := range []string{
		"claude-3-7-sonnet-20250219",
		"claude-sonnet-4-20250514",
		"claude-opus-4-1-20250805",
		"claude-sonnet-4-5@20250929",
		"claude-haiku-4-5",
		"glm-4.6", // Anthropic 兼容网关上的非 Claude 模型
		"kimi-k2-thinking",
	} {
		t.Run(model, func(t *testing.T) {
			body := sendThinking(t, model, provider.ThinkingMedium, 8192)
			thinking, _ := body["thinking"].(map[string]any)
			if thinking["type"] != "enabled" || thinking["budget_tokens"] != float64(4096) {
				t.Fatalf("thinking = %v, want enabled with budget 4096", body["thinking"])
			}
			if _, has := body["output_config"]; has {
				t.Errorf("budget-mode request must not send output_config: %v", body["output_config"])
			}
		})
	}
}

func TestClaudeVersion(t *testing.T) {
	tests := []struct {
		model        string
		major, minor int
		ok           bool
	}{
		{"claude-3-5-sonnet-20241022", 3, 5, true},
		{"claude-sonnet-4-20250514", 4, 0, true},
		{"claude-opus-5", 5, 0, true},
		{"claude-opus-5-5", 5, 5, true},
		{"CLAUDE-OPUS-4.7", 4, 7, true},
		{"claude-instant-1.2", 1, 2, true},
		{"claude-20250101", 0, 0, false},
		{"gpt-5", 0, 0, false},
	}
	for _, tt := range tests {
		major, minor, ok := claudeVersion(tt.model)
		if major != tt.major || minor != tt.minor || ok != tt.ok {
			t.Errorf("claudeVersion(%q) = %d,%d,%v want %d,%d,%v", tt.model, major, minor, ok, tt.major, tt.minor, tt.ok)
		}
	}
}
