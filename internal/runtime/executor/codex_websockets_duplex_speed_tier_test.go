package executor

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/servicetier"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	core "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"github.com/tidwall/gjson"
)

// testTurnResolver reads frames like the gateway, with one model route
// "routed" whose Fast tier has its own route.
func testTurnResolver(model string, payload []byte) *core.WebsocketTurn {
	base, tier := servicetier.SplitModel(model)
	if tier == "" {
		tier = servicetier.FromBody(payload)
	}
	dispatch := base
	if base == "routed" && tier != "" {
		dispatch = servicetier.TierModel(base, tier)
	}
	return &core.WebsocketTurn{Model: base, DispatchModel: dispatch, SpeedTier: tier, ServiceTier: tier}
}

// Each create on a duplex session is read once its model is known, inherited
// from the first request when the frame names none. It stays on the open
// connection only when it dispatches to the same model, and carries its own
// tier; without a gateway resolver (Home mode) frames go out as sent.
func TestCodexDuplexFollowUpCarriesItsOwnSpeedTier(t *testing.T) {
	cases := []struct {
		name       string
		first      string
		firstTier  string
		second     string
		noResolver bool
		wantTier   string
		wantReplay bool
	}{
		{name: "fast off", first: `{"model":"gpt-6-astra","service_tier":"priority"}`, firstTier: "fast", second: `{"type":"response.create","model":"gpt-6-astra","service_tier":"default"}`, wantTier: "default"},
		{name: "slug on", first: `{"model":"gpt-6-astra"}`, second: `{"type":"response.create","model":"gpt-6-astra:fast"}`, wantTier: "priority"},
		{name: "model-less frame inherits the slug tier", first: `{"model":"gpt-6-astra:fast"}`, firstTier: "fast", second: `{"type":"response.create"}`, wantTier: "priority"},
		{name: "tier routed elsewhere", first: `{"model":"routed"}`, second: `{"type":"response.create","model":"routed","service_tier":"fast"}`, wantReplay: true},
		{name: "model-less tier routed elsewhere", first: `{"model":"routed"}`, second: `{"type":"response.create","service_tier":"fast"}`, wantReplay: true},
		{name: "stays on the tier route", first: `{"model":"routed:fast"}`, firstTier: "fast", second: `{"type":"response.create","model":"routed:fast"}`, wantTier: "priority"},
		{name: "leaves the tier route", first: `{"model":"routed:fast"}`, firstTier: "fast", second: `{"type":"response.create","model":"routed"}`, wantReplay: true},
		// A routed first request arrives without its body tier; its tier is in metadata.
		{name: "routed body tier stays on the tier route", first: `{"model":"routed"}`, firstTier: "fast", second: `{"type":"response.create","model":"routed","service_tier":"fast"}`, wantTier: "priority"},
		{name: "routed body tier leaves the tier route", first: `{"model":"routed"}`, firstTier: "fast", second: `{"type":"response.create","model":"routed"}`, wantReplay: true},
		{name: "home passthrough", first: `{"model":"gpt-6-astra"}`, second: `{"type":"response.create","model":"gpt-6-astra","service_tier":"ultrafast"}`, noResolver: true, wantTier: "ultrafast"},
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
					if !tc.wantReplay {
						t.Errorf("read second create: %v", err)
					}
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
			if !tc.noResolver {
				ctx = core.WithWebsocketTurnResolver(ctx, testTurnResolver)
			}
			exec := NewCodexWebsocketsExecutor(&config.Config{Codex: config.CodexConfig{ResponseSteering: true}})
			exec.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
			auth := &cliproxyauth.Auth{ID: "duplex-speed-tier", Provider: "codex", Attributes: map[string]string{"api_key": "test-key", "base_url": server.URL, "websockets": "true"}}
			metadata := map[string]any{core.ExecutionSessionMetadataKey: "duplex-speed-tier-" + tc.name}
			if tc.firstTier != "" {
				metadata[core.SpeedTierMetadataKey] = tc.firstTier
			}
			first := []byte(tc.first[:len(tc.first)-1] + `,"input":[{"role":"user","content":"turn 1"}]}`)
			req := core.Request{Model: "gpt-6-astra", Payload: first}
			result, err := exec.ExecuteStream(ctx, auth, req, core.Options{SourceFormat: sdktranslator.FromString("codex"), OriginalRequest: first, Metadata: metadata})
			if err != nil {
				t.Fatal(err)
			}
			second := []byte(tc.second[:len(tc.second)-1] + `,"input":[{"role":"user","content":"turn 2"}]}`)
			replayed := false
			for chunk := range result.Chunks {
				if chunk.Err != nil {
					if tc.wantReplay {
						replayed = true
						cancel()
						break
					}
					t.Fatal(chunk.Err)
				}
				if gjson.GetBytes(chunk.Payload, "type").String() != "response.completed" {
					continue
				}
				id := gjson.GetBytes(chunk.Payload, "response.id").String()
				if id == "resp-1" {
					input <- core.WebsocketInput{Payload: second}
				}
				if id == "resp-2" {
					cancel()
					break
				}
			}
			if tc.wantReplay {
				if !replayed {
					t.Fatal("turn for another dispatch target did not ask for replay")
				}
				select {
				case frame := <-secondFrame:
					t.Fatalf("turn reached the open connection: %s", frame)
				case <-time.After(200 * time.Millisecond):
				}
				return
			}
			select {
			case frame := <-secondFrame:
				if got := gjson.GetBytes(frame, "model").String(); got != "gpt-6-astra" {
					t.Fatalf("second model = %q, want gpt-6-astra", got)
				}
				if got := gjson.GetBytes(frame, "service_tier").String(); got != tc.wantTier {
					t.Fatalf("second service_tier = %q, want %q: %s", got, tc.wantTier, frame)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("second create never reached upstream")
			}
			<-serverDone
		})
	}
}
