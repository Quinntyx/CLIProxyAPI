package executor

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"github.com/tidwall/gjson"
)

func speedTierOptions(source sdktranslator.Format, tier string, stream bool) cliproxyexecutor.Options {
	return cliproxyexecutor.Options{
		SourceFormat: source,
		Stream:       stream,
		Metadata:     map[string]any{cliproxyexecutor.SpeedTierMetadataKey: tier},
	}
}

// An OpenAI Chat request whose tier came from a ":fast" slug or a non-Codex
// tier id ("fast") reaches Codex as service_tier priority, or ultrafast, and a
// configured payload rule still has the last word.
func TestCodexExecutorWritesSpeedTierAsServiceTier(t *testing.T) {
	const chat = `{"model":"gpt-5.5","service_tier":"fast","messages":[{"role":"user","content":"hi"}]}`
	cases := []struct {
		name     string
		tier     string
		stream   bool
		override string
		want     string
	}{
		{name: "fast", tier: "fast", want: "priority"},
		{name: "fast stream", tier: "fast", stream: true, want: "priority"},
		{name: "ultrafast", tier: "ultrafast", want: "ultrafast"},
		{name: "payload rule wins", tier: "fast", override: "flex", want: "flex"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var captured capturedCodexRequest
			server := newCodexRoutingHintServer(t, &captured)
			defer server.Close()
			cfg := &config.Config{}
			if tc.override != "" {
				cfg.Payload = config.PayloadConfig{Override: []config.PayloadRule{{
					Models: []config.PayloadModelRule{{Name: "gpt-5.5"}},
					Params: map[string]any{"service_tier": tc.override},
				}}}
			}
			executor := NewCodexExecutor(cfg)
			req := cliproxyexecutor.Request{Model: "gpt-5.5", Payload: []byte(chat)}
			opts := speedTierOptions(sdktranslator.FormatOpenAI, tc.tier, tc.stream)
			if tc.stream {
				result, err := executor.ExecuteStream(context.Background(), codexOAuthTestAuth(server.URL), req, opts)
				if err != nil {
					t.Fatalf("ExecuteStream error: %v", err)
				}
				for range result.Chunks {
				}
			} else if _, err := executor.Execute(context.Background(), codexOAuthTestAuth(server.URL), req, opts); err != nil {
				t.Fatalf("Execute error: %v", err)
			}
			if got := captured.serviceTier.String(); got != tc.want {
				t.Fatalf("body service_tier = %q, want %q", got, tc.want)
			}
		})
	}
}

// Native Claude receives the tier as speed "fast" with the fast-mode beta, and
// never the OpenAI service_tier field it does not accept.
func TestClaudeExecutorWritesSpeedTierAsSpeed(t *testing.T) {
	for _, stream := range []bool{false, true} {
		var body []byte
		var betas string
		transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			body, _ = io.ReadAll(req.Body)
			for name, values := range req.Header {
				if strings.EqualFold(name, "Anthropic-Beta") {
					betas = strings.Join(values, ",")
				}
			}
			return &http.Response{
				StatusCode: http.StatusBadRequest,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(bytes.NewReader([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"captured"}}`))),
				Request:    req,
			}, nil
		})
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
		auth := &cliproxyauth.Auth{ID: "speed-tier-test", Attributes: map[string]string{"api_key": "sk-ant-api03-speed-tier"}}
		req := cliproxyexecutor.Request{Model: "claude-opus-5", Payload: []byte(`{"model":"claude-opus-5","max_tokens":16,"service_tier":"priority","messages":[{"role":"user","content":"hi"}]}`)}
		opts := speedTierOptions(sdktranslator.FormatOpenAI, "fast", stream)
		executor := NewClaudeExecutor(&config.Config{})
		if stream {
			_, _ = executor.ExecuteStream(ctx, auth, req, opts)
		} else {
			_, _ = executor.Execute(ctx, auth, req, opts)
		}
		if got := gjson.GetBytes(body, "speed").String(); got != "fast" {
			t.Fatalf("stream=%v speed = %q, want fast: %s", stream, got, body)
		}
		if gjson.GetBytes(body, "service_tier").Exists() {
			t.Fatalf("stream=%v service_tier reached Claude: %s", stream, body)
		}
		if !strings.Contains(betas, claudeFastModeBeta) {
			t.Fatalf("stream=%v betas = %q, missing %s", stream, betas, claudeFastModeBeta)
		}
	}
}

// OpenAI-compatible upstreams have no speed tier: the client fields are removed,
// while route params and payload rules applied afterwards still set them.
func TestOpenAICompatExecutorStripsSpeedTierFields(t *testing.T) {
	cases := []struct {
		name   string
		params map[string]any
		want   string
	}{
		{name: "stripped"},
		{name: "route params still apply", params: map[string]any{"service_tier": "flex"}, want: "flex"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotBody []byte
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotBody, _ = io.ReadAll(r.Body)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"id":"chatcmpl_1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
			}))
			defer server.Close()
			executor := NewOpenAICompatExecutor("openai-compatibility", &config.Config{})
			auth := &cliproxyauth.Auth{Provider: "openai-compatibility", Attributes: map[string]string{"base_url": server.URL + "/v1", "api_key": "test"}}
			opts := speedTierOptions(sdktranslator.FormatOpenAI, "fast", false)
			if tc.params != nil {
				opts.Metadata[cliproxyexecutor.ModelRouteParamsMetadataKey] = tc.params
			}
			req := cliproxyexecutor.Request{Model: "deepseek-v4.1-flash", Payload: []byte(`{"model":"deepseek-v4.1-flash","service_tier":"fast","speed":"fast","messages":[{"role":"user","content":"hi"}]}`)}
			if _, err := executor.Execute(context.Background(), auth, req, opts); err != nil {
				t.Fatalf("Execute error: %v", err)
			}
			if gjson.GetBytes(gotBody, "speed").Exists() {
				t.Fatalf("speed reached upstream: %s", gotBody)
			}
			tier := gjson.GetBytes(gotBody, "service_tier")
			if tc.want == "" && tier.Exists() || tc.want != "" && tier.String() != tc.want {
				t.Fatalf("service_tier = %s, want %q", tier.Raw, tc.want)
			}
		})
	}
}
