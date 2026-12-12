package openai

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/tidwall/gjson"
)

// Switching a session turn to Fast with a "<model>:fast" slug keeps the auth
// the session is pinned to, as the body form service_tier does.
func TestResponsesWebsocketFastSlugKeepsPinnedAuth(t *testing.T) {
	gin.SetMode(gin.TestMode)
	executor := &websocketDirectCaptureExecutor{provider: "codex"}
	first := &coreauth.Auth{ID: "auth-speed-tier-first", Provider: "codex", Status: coreauth.StatusActive, Attributes: map[string]string{"websockets": "true"}}
	second := &coreauth.Auth{ID: "auth-speed-tier-second", Provider: "codex", Status: coreauth.StatusActive, Attributes: map[string]string{"websockets": "true"}}
	// An unpinned second turn would move to the second auth.
	manager := coreauth.NewManager(nil, &orderedWebsocketSelector{order: []string{first.ID, second.ID}}, nil)
	manager.RegisterExecutor(executor)
	for _, auth := range []*coreauth.Auth{first, second} {
		if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
			t.Fatalf("Register %s: %v", auth.ID, errRegister)
		}
		registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: "gpt-5.5"}})
	}
	t.Cleanup(func() {
		registry.GetGlobalRegistry().UnregisterClient(first.ID)
		registry.GetGlobalRegistry().UnregisterClient(second.ID)
	})

	h := NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager))
	router := gin.New()
	router.GET("/v1/responses/ws", h.ResponsesWebsocket)
	server := httptest.NewServer(router)
	defer server.Close()
	conn, _, errDial := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/v1/responses/ws", nil)
	if errDial != nil {
		t.Fatalf("dial websocket: %v", errDial)
	}
	defer func() {
		if errClose := conn.Close(); errClose != nil {
			t.Errorf("close websocket: %v", errClose)
		}
	}()

	for turn, request := range []string{
		`{"type":"response.create","model":"gpt-5.5","input":[{"type":"message","id":"msg-1"}]}`,
		`{"type":"response.create","model":"gpt-5.5:fast","input":[{"type":"message","id":"msg-2"}]}`,
	} {
		if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(request)); errWrite != nil {
			t.Fatalf("write turn %d: %v", turn+1, errWrite)
		}
		_, payload, errRead := conn.ReadMessage()
		if errRead != nil {
			t.Fatalf("read turn %d: %v", turn+1, errRead)
		}
		if got := gjson.GetBytes(payload, "type").String(); got != wsEventTypeCompleted {
			t.Fatalf("turn %d type = %s: %s", turn+1, got, payload)
		}
	}
	if got := executor.AuthIDs(); len(got) != 2 || got[0] != first.ID || got[1] != first.ID {
		t.Fatalf("auth IDs = %v, want both turns on %s", got, first.ID)
	}
}
