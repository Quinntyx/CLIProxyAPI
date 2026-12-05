package executor

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	core "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"github.com/tidwall/gjson"
)

// Each create on a duplex session carries its own tier: turning Fast off
// leaves the first turn's tier behind, and a "<model>:fast" slug turns it on.
func TestCodexDuplexFollowUpCarriesItsOwnSpeedTier(t *testing.T) {
	cases := []struct {
		name      string
		firstTier string
		second    string
		wantModel string
		wantTier  string
	}{
		{name: "fast off", firstTier: "fast", second: `{"type":"response.create","model":"gpt-6-astra","service_tier":"default","input":[{"role":"user","content":"turn 2"}]}`, wantModel: "gpt-6-astra", wantTier: "default"},
		{name: "slug on", second: `{"type":"response.create","model":"gpt-6-astra:fast","input":[{"role":"user","content":"turn 2"}]}`, wantModel: "gpt-6-astra", wantTier: "priority"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			secondFrame := make(chan []byte, 1)
			serverDone := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(serverDone)
				conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer func() { _ = conn.Close() }()
				_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
				if _, _, err = conn.ReadMessage(); err != nil {
					t.Errorf("read first create: %v", err)
					return
				}
				_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"resp-1","output":[]}}`))
				_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"resp-1","output":[]}}`))
				_, second, err := conn.ReadMessage()
				if err != nil {
					t.Errorf("read second create: %v", err)
					return
				}
				secondFrame <- second
				_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"resp-2","output":[]}}`))
				_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"resp-2","output":[]}}`))
				_, _, _ = conn.ReadMessage()
			}))
			defer server.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			input := make(chan core.WebsocketInput, 4)
			ctx = core.WithWebsocketInput(core.WithDownstreamWebsocket(ctx), input)
			exec := NewCodexWebsocketsExecutor(&config.Config{Codex: config.CodexConfig{ResponseSteering: true}})
			exec.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
			auth := &cliproxyauth.Auth{ID: "duplex-speed-tier", Provider: "codex", Attributes: map[string]string{"api_key": "test-key", "base_url": server.URL, "websockets": "true"}}
			metadata := map[string]any{core.ExecutionSessionMetadataKey: "duplex-speed-tier-" + tc.name}
			if tc.firstTier != "" {
				metadata[core.SpeedTierMetadataKey] = tc.firstTier
			}
			req := core.Request{Model: "gpt-6-astra", Payload: []byte(`{"model":"gpt-6-astra","input":[{"role":"user","content":"turn 1"}]}`)}
			result, err := exec.ExecuteStream(ctx, auth, req, core.Options{SourceFormat: sdktranslator.FromString("codex"), Metadata: metadata})
			if err != nil {
				t.Fatal(err)
			}
			for chunk := range result.Chunks {
				if chunk.Err != nil {
					t.Fatal(chunk.Err)
				}
				id := gjson.GetBytes(chunk.Payload, "response.id").String()
				if gjson.GetBytes(chunk.Payload, "type").String() != "response.completed" {
					continue
				}
				if id == "resp-1" {
					input <- core.WebsocketInput{Payload: []byte(tc.second)}
				}
				if id == "resp-2" {
					cancel()
					break
				}
			}
			select {
			case second := <-secondFrame:
				if got := gjson.GetBytes(second, "model").String(); got != tc.wantModel {
					t.Fatalf("second model = %q, want %q", got, tc.wantModel)
				}
				if got := gjson.GetBytes(second, "service_tier").String(); got != tc.wantTier {
					t.Fatalf("second service_tier = %q, want %q: %s", got, tc.wantTier, second)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("second create never reached upstream")
			}
			<-serverDone
		})
	}
}
