package openai

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	runtimeexecutor "github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/tidwall/gjson"
)

func TestResponsesInterrupt(t *testing.T) {
	const create = `{"type":"response.create","model":"interrupt-model","stream":true,"input":[]}`
	const interrupt = `{"mode":"discard_partial_items","response_id":"r1","type":"response.interrupt"}`
	const accepted = `{"type":"response.interrupt.accepted","response_id":"r1","sequence_number":3}`
	const failed = `{"type":"response.interrupt.failed","response_id":"r1","sequence_number":3}`
	const incomplete = `{"type":"response.incomplete","response":{"id":"r1","status":"incomplete","incomplete_details":{"reason":"interrupted"},"output":[],"usage":{"output_tokens":0}}}`
	const completed = `{"type":"response.completed","response":{"id":"r1","output":[]}}`
	for _, tc := range []struct {
		name, path string
		duplex     bool
		events     []string
	}{
		{"gateway", "/v1/responses", false, []string{accepted, incomplete}},
		{"late_ack", "/backend-api/codex/responses", false, []string{completed, failed}},
		{"rejected", "/backend-api/codex/responses", false, []string{failed, completed}},
		{"duplex", "/v1/responses", true, []string{accepted, incomplete}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				c, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer func() { _ = c.Close() }()
				_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
				read := func(want string) bool {
					_, p, errRead := c.ReadMessage()
					if errRead != nil || string(p) != want {
						t.Errorf("upstream got %s, want %s, err=%v", p, want, errRead)
						return false
					}
					return true
				}
				write := func(p string) {
					if errWrite := c.WriteMessage(websocket.TextMessage, []byte(p)); errWrite != nil {
						t.Error(errWrite)
					}
				}
				if !read(create) {
					return
				}
				write(`{"type":"response.created","response":{"id":"r1"}}`)
				// Hold completion until the interrupt arrives on this same socket.
				if !read(interrupt) {
					return
				}
				for _, event := range tc.events {
					write(event)
				}
				if !read(create) {
					return
				}
				write(`{"type":"response.created","response":{"id":"r2"}}`)
				write(`{"type":"response.completed","response":{"id":"r2","output":[]}}`)
				_, _, _ = c.ReadMessage()
			}))
			defer upstream.Close()
			cfg := &config.Config{}
			cfg.Codex.ResponseSteering, cfg.CodexResponseSteering = tc.duplex, tc.duplex
			manager := coreauth.NewManager(nil, nil, nil)
			manager.SetConfig(cfg)
			manager.RegisterExecutor(runtimeexecutor.NewCodexAutoExecutor(cfg))
			auth := &coreauth.Auth{ID: "interrupt-" + tc.name, Provider: "codex", Status: coreauth.StatusActive,
				Attributes: map[string]string{"api_key": "test-key", "base_url": upstream.URL, "websockets": "true"}}
			if _, err := manager.Register(t.Context(), auth); err != nil {
				t.Fatal(err)
			}
			registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: "interrupt-model"}})
			defer registry.GetGlobalRegistry().UnregisterClient(auth.ID)
			h := NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager))
			router := gin.New()
			router.GET(tc.path, h.ResponsesWebsocket)
			downstream := httptest.NewServer(router)
			defer downstream.Close()
			headers := make(http.Header)
			headers.Set("X-OpenAI-Actor-Authorization", "cliproxyapi")
			c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(downstream.URL, "http")+tc.path, headers)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = c.Close() }()
			_ = c.SetReadDeadline(time.Now().Add(6 * time.Second))
			send := func(p string) {
				if errWrite := c.WriteMessage(websocket.TextMessage, []byte(p)); errWrite != nil {
					t.Fatal(errWrite)
				}
			}
			expect := func(kind string) string {
				t.Helper()
				_, p, errRead := c.ReadMessage()
				if errRead != nil || gjson.GetBytes(p, "type").String() != kind {
					t.Fatalf("downstream got %s, want %s, err=%v", p, kind, errRead)
				}
				return string(p)
			}
			send(create)
			expect("response.created")
			send(interrupt)
			for _, event := range tc.events {
				kind := gjson.Get(event, "type").String()
				if got := expect(kind); strings.HasPrefix(kind, "response.interrupt.") && got != event {
					t.Fatalf("acknowledgement changed: %s", got)
				}
			}
			send(create)
			expect("response.created")
			if got := expect("response.completed"); gjson.Get(got, "response.id").String() != "r2" {
				t.Fatal(got)
			}
		})
	}
}
