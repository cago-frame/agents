package openai_response

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/cago-frame/agents/provider"
)

const minimalResponse = `{"id":"resp_1","object":"response","status":"completed","created_at":1,
	"model":"m","output":[{"type":"message","id":"msg_1","role":"assistant","status":"completed",
	"content":[{"type":"output_text","text":"ok","annotations":[]}]}],
	"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`

// captureServer 记录收到的请求头与 JSON body。
func captureServer(t *testing.T) (*httptest.Server, *http.Header, *map[string]any) {
	t.Helper()
	var hdr http.Header
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hdr = r.Header.Clone()
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, minimalResponse)
	}))
	t.Cleanup(srv.Close)
	return srv, &hdr, &body
}

func TestNewProvider_HeadersAndHTTPClient(t *testing.T) {
	srv, hdr, _ := captureServer(t)
	var viaClient bool
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		viaClient = true
		return http.DefaultTransport.RoundTrip(r)
	})}
	zero := 0
	p := NewProvider(Config{
		BaseURL: srv.URL, APIKey: "k", MaxRetries: &zero,
		Headers:    map[string]string{"X-Opencode-Session": "sess-1"},
		HTTPClient: client,
	})
	if _, err := p.ChatCompletion(context.Background(), &provider.CompletionRequest{
		Model: "gpt-6", Messages: []provider.Message{{Role: provider.RoleUser, Content: "hi"}},
	}); err != nil {
		t.Fatalf("ChatCompletion: %v", err)
	}
	if !viaClient {
		t.Error("request did not go through the configured HTTPClient")
	}
	if v := hdr.Get("X-Opencode-Session"); v != "sess-1" {
		t.Errorf("X-Opencode-Session = %q, want sess-1", v)
	}
	if v := hdr.Get("Authorization"); v != "Bearer k" {
		t.Errorf("Authorization = %q", v)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestThinking_RequestsSummaryAndMapsEffort(t *testing.T) {
	tests := []struct {
		effort provider.ThinkingEffort
		want   string
	}{
		{provider.ThinkingLow, "low"},
		{provider.ThinkingMedium, "medium"},
		{provider.ThinkingHigh, "high"},
		{provider.ThinkingXHigh, "xhigh"},
		{provider.ThinkingMax, "xhigh"},
	}
	for _, tt := range tests {
		t.Run(string(tt.effort), func(t *testing.T) {
			srv, _, body := captureServer(t)
			p := newTestProvider(srv.URL)
			if _, err := p.ChatCompletion(context.Background(), &provider.CompletionRequest{
				Model:    "gpt-6",
				Messages: []provider.Message{{Role: provider.RoleUser, Content: "hi"}},
				Thinking: &provider.ThinkingConfig{Effort: tt.effort},
			}); err != nil {
				t.Fatalf("ChatCompletion: %v", err)
			}
			reasoning, _ := (*body)["reasoning"].(map[string]any)
			if reasoning["effort"] != tt.want {
				t.Errorf("reasoning.effort = %v, want %s", reasoning["effort"], tt.want)
			}
			// 不要 summary 的话 Responses API 不回传任何推理内容，界面上就没有思考过程。
			if reasoning["summary"] != "auto" {
				t.Errorf("reasoning.summary = %v, want auto", reasoning["summary"])
			}
		})
	}
}

func TestNoThinking_OmitsReasoning(t *testing.T) {
	srv, _, body := captureServer(t)
	p := newTestProvider(srv.URL)
	if _, err := p.ChatCompletion(context.Background(), &provider.CompletionRequest{
		Model: "gpt-6", Messages: []provider.Message{{Role: provider.RoleUser, Content: "hi"}},
	}); err != nil {
		t.Fatalf("ChatCompletion: %v", err)
	}
	if _, has := (*body)["reasoning"]; has {
		t.Errorf("reasoning should be omitted without Thinking: %v", (*body)["reasoning"])
	}
}
