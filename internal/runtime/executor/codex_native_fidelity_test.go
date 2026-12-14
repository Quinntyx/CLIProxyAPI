package executor

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"github.com/tidwall/gjson"
)

func TestCodexNativeStreamFidelity(t *testing.T) {
	for _, source := range []sdktranslator.Format{sdktranslator.FormatCodex, sdktranslator.FormatOpenAIResponse, sdktranslator.FormatClaude, sdktranslator.FormatOpenAI} {
		t.Run(source.String(), func(t *testing.T) { testCodexNativeStreamFidelity(t, source) })
	}
}

func testCodexNativeStreamFidelity(t *testing.T, source sdktranslator.Format) {
	t.Helper()
	for _, transport := range []string{"http", "websocket"} {
		for _, lite := range []string{"", "header", "metadata"} {
			for _, buffering := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/lite=%s/buffering=%t", transport, lite, buffering), func(t *testing.T) {
					metadata := `{"type":"codex.response.metadata","headers":{"x-models-etag":"models-v1","x-codex-turn-state":"turn-1","x-codex-safety-buffering-enabled":"true","x-codex-safety-buffering-faster-model":"fixture-model"},"future":{"ok":true}}`
					completed := `{"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[],"future":{"ok":true},"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`
					events := []string{metadata, `{"type":"response.output_item.done","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}}`, completed}
					captured := make(chan []byte, 1)
					capturedHeaders := make(chan http.Header, 1)
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						capturedHeaders <- r.Header.Clone()
						if transport == "websocket" {
							upgrader := websocket.Upgrader{}
							conn, err := upgrader.Upgrade(w, r, nil)
							if err != nil {
								t.Error(err)
								return
							}
							defer func() { _ = conn.Close() }()
							_, body, errRead := conn.ReadMessage()
							if errRead != nil {
								t.Error(errRead)
								return
							}
							captured <- body
							for _, event := range events {
								if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(event)); errWrite != nil {
									t.Error(errWrite)
								}
							}
							return
						}
						body, errRead := io.ReadAll(r.Body)
						if errRead != nil {
							t.Error(errRead)
						}
						captured <- body
						w.Header().Set("Content-Type", "text/event-stream")
						for _, event := range events {
							_, _ = fmt.Fprintf(w, "data: %s\n\n", event)
						}
					}))
					defer server.Close()
					payload := []byte(`{"model":"gpt-5.6-sol","input":[],"parallel_tool_calls":false}`)
					headers := http.Header{"Session-Id": {"session-1"}, "Thread-Id": {"thread-1"}}
					if lite == "header" {
						headers.Set(codexResponsesLiteHeader, "true")
					} else if lite == "metadata" {
						payload = []byte(`{"model":"gpt-5.6-sol","input":[],"parallel_tool_calls":false,"client_metadata":{"ws_request_header_x_openai_internal_codex_responses_lite":"true"}}`)
					}
					cfg := &config.Config{Codex: config.CodexConfig{StreamBootstrapBuffering: buffering, DisableCodexCloaking: true}}
					executeStream := NewCodexExecutor(cfg).ExecuteStream
					if transport == "websocket" {
						executeStream = NewCodexWebsocketsExecutor(cfg).ExecuteStream
					}
					result, err := executeStream(context.Background(), codexTestAuth(server.URL), cliproxyexecutor.Request{Model: "gpt-5.6-sol", Payload: payload}, cliproxyexecutor.Options{SourceFormat: source, ResponseFormat: sdktranslator.FormatCodex, Headers: headers, Stream: true})
					if err != nil {
						t.Fatal(err)
					}
					var terminal []byte
					var metadataEvents []string
					for chunk := range result.Chunks {
						if chunk.Err != nil {
							t.Fatal(chunk.Err)
						}
						for _, line := range bytes.Split(chunk.Payload, []byte("\n")) {
							data := bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:")))
							if gjson.GetBytes(data, "type").String() == "codex.response.metadata" {
								metadataEvents = append(metadataEvents, string(data))
							}
							if gjson.GetBytes(data, "type").String() == "response.completed" {
								terminal = bytes.Clone(data)
							}
						}
					}
					body := <-captured
					upstreamHeaders := <-capturedHeaders
					native := lite != "" && (source == sdktranslator.FormatCodex || source == sdktranslator.FormatOpenAIResponse)
					if transport == "websocket" {
						wantLiteHeader := ""
						if native && lite == "header" {
							wantLiteHeader = "true"
						}
						if got := upstreamHeaders.Get(codexResponsesLiteHeader); got != wantLiteHeader {
							t.Errorf("upstream Lite header = %q, want %q", got, wantLiteHeader)
						}
						alias := headerValueCaseInsensitive(upstreamHeaders, "session_id")
						t.Logf("upstream session alias: %q", alias)
						if (alias == "") != native {
							t.Errorf("session alias = %q, native = %t", alias, native)
						}
					}
					t.Logf("downstream metadata: %q", metadataEvents)
					if len(metadataEvents) != 1 || metadataEvents[0] != metadata {
						t.Errorf("metadata event changed or duplicated: %q", metadataEvents)
					}
					t.Logf("upstream request: %s; downstream completion: %s", body, terminal)
					if native {
						if gjson.GetBytes(body, "instructions").Exists() {
							t.Errorf("native request gained instructions: %s", body)
						}
						if string(terminal) != completed {
							t.Errorf("native completion changed: %s", terminal)
						}
					} else if gjson.GetBytes(body, "instructions").Type != gjson.String || gjson.GetBytes(terminal, "response.output.0.id").String() != "msg_1" {
						t.Errorf("compatibility normalization/backfill lost: %s; %s", body, terminal)
					}
				})
			}
		}
	}
}

func TestCodexWebsocketLiteHeaderWithoutSessionHeaders(t *testing.T) {
	for _, native := range []bool{false, true} {
		for _, disableCloaking := range []bool{false, true} {
			cfg := &config.Config{Codex: config.CodexConfig{DisableCodexCloaking: disableCloaking}}
			headers := http.Header{}
			headers.Set(codexResponsesLiteHeader, "true")
			got := applyCodexWebsocketHeaders(context.Background(), nil, nil, "fixture-token", cfg, native, headers)
			want := ""
			if native {
				want = "true"
			}
			if value := got.Get(codexResponsesLiteHeader); value != want {
				t.Errorf("native=%t disableCloaking=%t: Lite header = %q, want %q", native, disableCloaking, value, want)
			}
		}
	}
}

func TestCodexBackendStream(t *testing.T) {
	for _, transport := range []string{"http", "websocket"} {
		t.Run(transport, func(t *testing.T) {
			const event = `{"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`
			const payload = `{"model":"gpt-6.3-astra","stream":true,"input":[{"type":"additional_tools","role":"developer","tools":[{"type":"namespace","name":"image_gen","tools":[{"type":"function","name":"imagegen"}]}]}],"reasoning":{"effort":"high","context":"all_turns"},"parallel_tool_calls":false,"include":["reasoning.encrypted_content","future"],"client_metadata":{"ws_request_header_x_openai_internal_codex_responses_lite":"true"},"prompt_cache_key":"cache"}`
			headers := http.Header{
				"User-Agent": {"T3 Code/0.177.4"}, "Originator": {"T3 Code"},
				"Session-Id": {"session"}, "Thread-Id": {"thread"}, "X-Codex-Window-Id": {"window"},
				"X-Codex-Exclude": {"fields"}, "X-Codex-Exclude-Stream-Fields": {"fields"},
			}
			client := headers.Clone()
			path := "/backend-api/codex/responses"
			if transport == "websocket" {
				path = "/v1/responses"
				client.Set("X-OpenAI-Actor-Authorization", "cliproxyapi")
			}
			client.Set("Authorization", "Bearer downstream")
			client.Set("Cookie", "client")
			if transport == "http" {
				client.Set(codexResponsesLiteHeader, "true")
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				for key := range headers {
					if r.Header.Get(key) != headers.Get(key) {
						t.Errorf("%s = %q", key, r.Header.Get(key))
					}
				}
				for key, want := range map[string]string{
					"Authorization": "Bearer oauth-token", "Chatgpt-Account-Id": "acct",
					"X-OpenAI-Actor-Authorization": "", "Cookie": "", "session_id": "", "conversation_id": "",
					codexRoutingHintHeader: "model=gpt-6.3-astra",
				} {
					if r.Header.Get(key) != want {
						t.Errorf("unexpected %s", key)
					}
				}
				var body []byte
				if transport == "websocket" {
					upgrader := websocket.Upgrader{}
					conn, err := upgrader.Upgrade(w, r, nil)
					if err != nil {
						t.Error(err)
						return
					}
					defer func() {
						if errClose := conn.Close(); errClose != nil {
							t.Error(errClose)
						}
					}()
					_, body, err = conn.ReadMessage()
					if err != nil {
						t.Error(err)
						return
					}
					if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(event)); errWrite != nil {
						t.Error(errWrite)
					}
				} else {
					var errRead error
					body, errRead = io.ReadAll(r.Body)
					if errRead != nil {
						t.Error(errRead)
						return
					}
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = fmt.Fprintf(w, "data: %s\n\n", event)
				}
				want := strings.Replace(payload, `"prompt_cache_key":"cache"`, `"markers":["once"]`, 1)
				if transport == "websocket" {
					want = strings.TrimSuffix(want, "}") + `,"type":"response.create"}`
				}
				if string(body) != want {
					t.Errorf("upstream body = %s, want %s", body, want)
				}
			}))
			defer server.Close()
			cfg := &config.Config{}
			models := []config.PayloadModelRule{{Name: "gpt-*"}}
			cfg.Payload.Override = []config.PayloadRule{{Models: models, Params: map[string]any{"markers.-1": "once"}}}
			cfg.Payload.Filter = []config.PayloadFilterRule{{Models: models, Params: []string{"prompt_cache_key"}}}
			run := NewCodexExecutor(cfg).ExecuteStream
			if transport == "websocket" {
				run = NewCodexWebsocketsExecutor(cfg).ExecuteStream
			}
			opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse, Headers: client, Stream: true, Metadata: map[string]any{cliproxyexecutor.RequestPathMetadataKey: path}}
			result, err := run(t.Context(), codexOAuthTestAuth(server.URL), cliproxyexecutor.Request{Model: "gpt-6.3-astra", Payload: []byte(payload)}, opts)
			if err != nil {
				t.Fatal(err)
			}
			for chunk := range result.Chunks {
				if chunk.Err != nil {
					t.Fatal(chunk.Err)
				}
			}
		})
	}
}

func TestCodexGatewayCompact(t *testing.T) {
	const payload = `{"model":"gpt-6.3-astra","input":[{"type":"compaction_trigger"}],"parallel_tool_calls":false}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || r.URL.Path != "/responses/compact" || string(body) != payload || r.Header.Get("User-Agent") != "T3 Code/0.177.4" {
			t.Errorf("compact request = %s %s, err=%v", r.URL.Path, body, err)
		}
		_, _ = io.WriteString(w, `{"id":"resp_1","object":"response.compaction","output":[],"usage":{"total_tokens":1}}`)
	}))
	defer server.Close()
	headers := http.Header{"User-Agent": {"T3 Code/0.177.4"}}
	headers.Set("X-OpenAI-Actor-Authorization", "cliproxyapi")
	opts := cliproxyexecutor.Options{
		Alt: "responses/compact", SourceFormat: sdktranslator.FormatOpenAIResponse, Headers: headers,
		Metadata: map[string]any{cliproxyexecutor.RequestPathMetadataKey: "/v1/responses/compact"},
	}
	_, err := NewCodexExecutor(&config.Config{}).Execute(t.Context(), codexOAuthTestAuth(server.URL), cliproxyexecutor.Request{Model: "gpt-6.3-astra", Payload: []byte(payload)}, opts)
	if err != nil {
		t.Fatal(err)
	}
}

func TestCodexNativeImagePayloadRules(t *testing.T) {
	const body = `{"model":"gpt-image-2","prompt":"a blue cup","quality":"auto"}`
	const want = `{"prompt":"a blue cup","quality":"auto","markers":["once"]}`
	cfg := &config.Config{}
	models := []config.PayloadModelRule{{Name: "gpt-image-2"}}
	cfg.Payload.Override = []config.PayloadRule{{Models: models, Params: map[string]any{"markers.-1": "once"}}}
	cfg.Payload.Filter = []config.PayloadFilterRule{{Models: models, Params: []string{"model"}}}
	executor := NewCodexExecutor(cfg)
	req := cliproxyexecutor.Request{Model: "gpt-image-2", Payload: []byte(body)}
	opts := cliproxyexecutor.Options{
		Headers:  http.Header{"X-Codex-Image-Turn-Id": {"turn"}, "Content-Type": {"application/json"}},
		Metadata: map[string]any{cliproxyexecutor.RequestPathMetadataKey: "/v1/images/generations"},
	}
	for _, stream := range []bool{false, true} {
		r, _, err := executor.directImageRequest(t.Context(), nil, "token", "https://example.test/images/generations", req.Model, req, opts, req.Payload, "application/json", stream)
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(r.Body)
		if err != nil || string(got) != want {
			t.Fatalf("stream=%t body=%s, want %s, err=%v", stream, got, want, err)
		}
	}
}
