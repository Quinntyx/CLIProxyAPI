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
// tier id ("fast") reaches Codex as service_tier priority, and a configured
// payload rule still has the last word.
func TestCodexExecutorWritesSpeedTierAsServiceTier(t *testing.T) {
	const chat = `{"model":"gpt-5.5","service_tier":"fast","messages":[{"role":"user","content":"hi"}]}`
	cases := []struct {
		name     string
		tier     string
		stream   bool
		override string
		want     string
	}{
		{name: "normal clears client fast", tier: "normal", want: ""},
		{name: "fast", tier: "fast", want: "priority"},
		{name: "fast stream", tier: "fast", stream: true, want: "priority"},
		// gpt-5.5's catalog entry offers priority only, so Ultrafast degrades to it.
		{name: "ultrafast validated by account discovery", tier: "ultrafast", want: "ultrafast"},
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
	cases := []struct {
		model    string
		stream   bool
		wantFast bool
	}{
		{model: "claude-opus-5", wantFast: true},
		{model: "claude-opus-5", stream: true, wantFast: true},
		// Models without fast mode reject speed, so the tier is dropped.
		{model: "claude-sonnet-4-6"},
	}
	for _, tc := range cases {
		stream := tc.stream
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
		req := cliproxyexecutor.Request{Model: tc.model, Payload: []byte(`{"model":"` + tc.model + `","max_tokens":16,"service_tier":"priority","messages":[{"role":"user","content":"hi"}]}`)}
		opts := speedTierOptions(sdktranslator.FormatOpenAI, "fast", stream)
		executor := NewClaudeExecutor(&config.Config{})
		if stream {
			_, _ = executor.ExecuteStream(ctx, auth, req, opts)
		} else {
			_, _ = executor.Execute(ctx, auth, req, opts)
		}
		if got := gjson.GetBytes(body, "speed").String(); (got == "fast") != tc.wantFast {
			t.Fatalf("%s stream=%v speed = %q, want fast=%v: %s", tc.model, stream, got, tc.wantFast, body)
		}
		if gjson.GetBytes(body, "service_tier").Exists() {
			t.Fatalf("%s stream=%v service_tier reached Claude: %s", tc.model, stream, body)
		}
		if strings.Contains(betas, claudeFastModeBeta) != tc.wantFast {
			t.Fatalf("%s stream=%v betas = %q, want %s=%v", tc.model, stream, betas, claudeFastModeBeta, tc.wantFast)
		}
	}
}

// A direct OpenAI-compatible provider, such as api.openai.com, keeps the
// client's own service_tier: only model routes strip tier fields.
func TestOpenAICompatExecutorKeepsClientServiceTier(t *testing.T) {
	var gotBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"chatcmpl_1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
	}))
	defer server.Close()
	executor := NewOpenAICompatExecutor("openai-compatibility", &config.Config{})
	auth := &cliproxyauth.Auth{Provider: "openai-compatibility", Attributes: map[string]string{"base_url": server.URL + "/v1", "api_key": "test"}}
	req := cliproxyexecutor.Request{Model: "gpt-5", Payload: []byte(`{"model":"gpt-5","service_tier":"priority","messages":[{"role":"user","content":"hi"}]}`)}
	if _, err := executor.Execute(context.Background(), auth, req, speedTierOptions(sdktranslator.FormatOpenAI, "fast", false)); err != nil {
		t.Fatalf("Execute error: %v", err)
	}
	if got := gjson.GetBytes(gotBody, "service_tier").String(); got != "priority" {
		t.Fatalf("service_tier = %q, want priority: %s", got, gotBody)
	}
}

// Token counting is the same for every tier, so a resolved tier leaves no
// speed field on the count request; slug and body forms send the same body.
func TestClaudeCountTokensDropsSpeedTier(t *testing.T) {
	var body []byte
	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		body, _ = io.ReadAll(req.Body)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(bytes.NewReader([]byte(`{"input_tokens":3}`))),
			Request:    req,
		}, nil
	})
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	auth := &cliproxyauth.Auth{ID: "count-speed-tier", Attributes: map[string]string{"api_key": "sk-ant-api03-count"}}
	req := cliproxyexecutor.Request{Model: "claude-opus-5", Payload: []byte(`{"model":"claude-opus-5","speed":"fast","messages":[{"role":"user","content":"hi"}]}`)}
	opts := speedTierOptions(sdktranslator.FormatClaude, "fast", false)
	if _, err := NewClaudeExecutor(&config.Config{}).CountTokens(ctx, auth, req, opts); err != nil {
		t.Fatalf("CountTokens error: %v", err)
	}
	if len(body) == 0 || gjson.GetBytes(body, "speed").Exists() {
		t.Fatalf("count body = %s, want no speed", body)
	}
}

// The Claude body follows the resolved tier: a speed field a native Messages
// client sent itself passes through on a model outside Anthropic's fast-mode
// list, a translated tier does not, a contradicting service_tier gives way,
// and without a tier only a translated foreign service_tier is removed.
func TestClaudeExecutorReconcilesTierFields(t *testing.T) {
	cases := []struct {
		name        string
		source      sdktranslator.Format
		model       string
		tier        string
		payload     string
		wantSpeed   bool
		wantService string
	}{
		{name: "client speed on unlisted model", source: sdktranslator.FormatClaude, model: "claude-new-model", tier: "fast", payload: `{"model":"claude-new-model","max_tokens":16,"speed":"fast","messages":[{"role":"user","content":"hi"}]}`, wantSpeed: true},
		{name: "translated priority on unlisted model", source: sdktranslator.FormatOpenAIResponse, model: "claude-sonnet-4-6", tier: "fast", payload: `{"model":"claude-sonnet-4-6","service_tier":"priority","input":"hi"}`},
		{name: "slug wins over standard_only", source: sdktranslator.FormatClaude, model: "claude-opus-5", tier: "fast", payload: `{"model":"claude-opus-5","max_tokens":16,"service_tier":"standard_only","messages":[{"role":"user","content":"hi"}]}`, wantSpeed: true},
		{name: "translated flex without a tier", source: sdktranslator.FormatOpenAI, model: "claude-new-model", payload: `{"model":"claude-new-model","service_tier":"flex","messages":[{"role":"user","content":"hi"}]}`},
		{name: "native body without a tier goes out as sent", source: sdktranslator.FormatClaude, model: "claude-new-model", payload: `{"model":"claude-new-model","max_tokens":16,"service_tier":"auto","messages":[{"role":"user","content":"hi"}]}`, wantService: "auto"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var body []byte
			transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				body, _ = io.ReadAll(req.Body)
				return &http.Response{
					StatusCode: http.StatusBadRequest,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(bytes.NewReader([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"captured"}}`))),
					Request:    req,
				}, nil
			})
			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
			auth := &cliproxyauth.Auth{ID: "claude-reconcile", Attributes: map[string]string{"api_key": "sk-ant-api03-reconcile"}}
			opts := speedTierOptions(tc.source, tc.tier, false)
			opts.ResponseFormat = tc.source
			opts.OriginalRequest = []byte(tc.payload)
			_, _ = NewClaudeExecutor(&config.Config{}).Execute(ctx, auth, cliproxyexecutor.Request{Model: tc.model, Payload: []byte(tc.payload)}, opts)
			if len(body) == 0 {
				t.Fatal("request never reached upstream")
			}
			if (gjson.GetBytes(body, "speed").String() == "fast") != tc.wantSpeed {
				t.Fatalf("speed fast = %v, want %v: %s", !tc.wantSpeed, tc.wantSpeed, body)
			}
			if got := gjson.GetBytes(body, "service_tier").String(); got != tc.wantService {
				t.Fatalf("service_tier = %q, want %q: %s", got, tc.wantService, body)
			}
		})
	}
}

// A payload default rule treats the owed tier as set by the client, so slug
// and body forms send the same service_tier.
func TestCodexSpeedTierCountsAsClientSetForPayloadDefaults(t *testing.T) {
	for _, payload := range []string{
		`{"model":"gpt-5.5","messages":[{"role":"user","content":"hi"}]}`,
		`{"model":"gpt-5.5","service_tier":"fast","messages":[{"role":"user","content":"hi"}]}`,
	} {
		var captured capturedCodexRequest
		server := newCodexRoutingHintServer(t, &captured)
		cfg := &config.Config{Payload: config.PayloadConfig{Default: []config.PayloadRule{{
			Models: []config.PayloadModelRule{{Name: "gpt-5.5"}},
			Params: map[string]any{"service_tier": "flex"},
		}}}}
		opts := speedTierOptions(sdktranslator.FormatOpenAI, "fast", false)
		opts.OriginalRequest = []byte(payload)
		if _, err := NewCodexExecutor(cfg).Execute(context.Background(), codexOAuthTestAuth(server.URL), cliproxyexecutor.Request{Model: "gpt-5.5", Payload: []byte(payload)}, opts); err != nil {
			t.Fatalf("Execute error: %v", err)
		}
		server.Close()
		if got := captured.serviceTier.String(); got != "priority" {
			t.Fatalf("%s: service_tier = %q, want priority", payload, got)
		}
	}
}
