package handlers

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"github.com/tidwall/gjson"
)

// Plugin model routers see the request as the client sent it; tier
// resolution runs only once they decline.
func TestPluginRouterSeesRequestedSpeedTierSlug(t *testing.T) {
	alpha := &routeTestExecutor{execute: okBody}
	beta := &routeTestExecutor{execute: okBody}
	f := newRouteFixture(t, alpha, beta, testRoutes)
	host := &handlerModelRouterTestHost{hasRouters: true}
	f.handler.SetModelRouterHost(host)

	if _, _, errMsg := f.handler.ExecuteWithAuthManager(context.Background(), "openai", "my-custom-model:fast", []byte(`{"model":"my-custom-model:fast"}`), ""); errMsg != nil {
		t.Fatalf("unexpected error: %v", errMsg.Error)
	}
	if host.lastReq == nil || host.lastReq.RequestedModel != "my-custom-model:fast" {
		t.Fatalf("router request = %+v, want the client slug", host.lastReq)
	}
	if calls := f.snapshot(); len(calls) != 1 || calls[0].model != "vendor-model:fast" {
		t.Fatalf("calls = %+v", calls)
	}
}

// A plugin cannot promise a tier the selected endpoint does not support.
func TestPluginRouterProviderDecisionRejectsUnsupportedSpeedTier(t *testing.T) {
	alpha := &routeTestExecutor{execute: okBody}
	beta := &routeTestExecutor{execute: okBody}
	f := newRouteFixture(t, alpha, beta, testRoutes)
	f.handler.SetModelRouterHost(&handlerModelRouterTestHost{hasRouters: true, route: func(context.Context, pluginapi.ModelRouteRequest, string) (pluginapi.ModelRouteResponse, bool) {
		return pluginapi.ModelRouteResponse{TargetKind: pluginapi.ModelRouteTargetProvider, Target: "beta"}, true
	}})

	if _, _, errMsg := f.handler.ExecuteWithAuthManager(context.Background(), "openai", "glm-5.3-flash:fast", []byte(`{"model":"glm-5.3-flash:fast"}`), ""); errMsg == nil || errMsg.StatusCode != 503 || len(f.snapshot()) != 0 {
		t.Fatalf("expected tier rejection before dispatch, got %v, calls %v", errMsg, f.snapshot())
	}
}

func newCompatTierHandler(t *testing.T, cfg *internalconfig.Config) *BaseAPIHandler {
	t.Helper()
	manager := coreauth.NewManager(nil, &coreauth.PolicySelector{}, nil)
	manager.SetConfig(cfg)
	for _, compat := range cfg.OpenAICompatibility {
		provider := util.OpenAICompatibleProviderKey(compat.Name)
		manager.RegisterExecutor(executor.NewOpenAICompatExecutor(provider, cfg))
		auth := &coreauth.Auth{ID: "e2e-" + compat.Name, Provider: provider, Status: coreauth.StatusActive, Attributes: map[string]string{
			"base_url": compat.BaseURL, "api_key": "test", "compat_name": compat.Name, "provider_key": provider,
		}}
		if _, err := manager.Register(t.Context(), auth); err != nil {
			t.Fatal(err)
		}
		var models []*registry.ModelInfo
		for _, model := range compat.Models {
			id := model.Alias
			if id == "" {
				id = model.Name
			}
			models = append(models, &registry.ModelInfo{ID: id, MetadataModelID: model.Name})
		}
		registry.GetGlobalRegistry().RegisterClient(auth.ID, provider, models)
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
	}
	return NewBaseAPIHandlers(&cfg.SDKConfig, manager)
}

func TestDeepSeekFastViaOpenCodeGo(t *testing.T) {
	const alias = "deepseek-v4.1-flash"
	const fast = alias + ":fast"
	const upstream = "deepseek-v4.1-flash-fast"
	const provider = "openai-compatible-opencode-go"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got := gjson.ParseBytes(body)
		if r.URL.Path != "/zen/go/v1/chat/completions" || got.Get("model").String() != upstream ||
			got.Get("service_tier").Exists() || got.Get("speed").Exists() || got.Get("provider").Exists() {
			t.Errorf("unexpected OpenCode Go request: %s %s", r.URL.Path, body)
		}
		if got.Get("stream").Bool() {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, `data: {"id":"c","object":"chat.completion.chunk","model":"`+upstream+`","choices":[{"index":0,"delta":{"content":"ok"}}]}`+"\n\ndata: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"c","object":"chat.completion","model":"`+upstream+`","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}))
	defer server.Close()

	baseURL := server.URL + "/zen/go/v1"
	cfg := &internalconfig.Config{OpenAICompatibility: []internalconfig.OpenAICompatibility{{
		Name: "opencode-go", BaseURL: baseURL, Models: []internalconfig.OpenAICompatibilityModel{{Name: alias}, {Name: upstream, Alias: fast}},
	}}}
	cfg.Routing.Resources = map[string]string{provider: "subscription"}
	cfg.ModelRoutes = []sdkconfig.ModelRoute{
		{Alias: alias, Targets: []sdkconfig.ModelRouteTarget{{Provider: "opencode-go", Model: alias}}},
		{Alias: fast, Targets: []sdkconfig.ModelRouteTarget{{Provider: "opencode-go", Model: fast}}},
	}
	handler := newCompatTierHandler(t, cfg)

	for _, tc := range []struct{ model, fields string }{
		{fast, ""},
		{alias, `"service_tier":"fast",`},
		{alias, `"service_tier":"priority",`},
	} {
		request := []byte(`{"model":"` + tc.model + `",` + tc.fields + `"messages":[{"role":"user","content":"hi"}]}`)
		body, _, errMsg := handler.ExecuteWithAuthManager(t.Context(), "openai", tc.model, request, "")
		if errMsg != nil {
			t.Fatalf("%s: %v", request, errMsg.Error)
		}
		if got := gjson.GetBytes(body, "model").String(); got != alias {
			t.Fatalf("response model = %q, want %q", got, alias)
		}
	}
	request := []byte(`{"model":"` + alias + `","speed":"fast","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	data, _, errs := handler.ExecuteStreamWithAuthManager(t.Context(), "openai", alias, request, "")
	if out, errMsg := collectRouteStream(t, data, errs); errMsg != nil || !strings.Contains(out, `"model":"`+alias+`"`) {
		t.Fatalf("stream = %q, error = %v", out, errMsg)
	}

	// A standard-only Go account cannot satisfy a Fast request.
	registry.GetGlobalRegistry().RegisterClient("e2e-opencode-go", provider, []*registry.ModelInfo{{ID: alias}})
	if _, _, errMsg := handler.ExecuteWithAuthManager(t.Context(), "openai", fast, []byte(`{"model":"`+fast+`"}`), ""); errMsg == nil || errMsg.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("Fast without the native model should return 503, got %+v", errMsg)
	}
}

type capturedUpstream struct {
	mu   sync.Mutex
	path string
	body []byte
}

// Both client spellings must select the pinned endpoint even though OpenRouter
// serves standard and Ultrafast requests under the same model ID.
func TestDeepSeekUltrafastViaOpenRouter(t *testing.T) {
	const alias = "deepseek-v4.1-flash"
	const upstream = "deepseek/deepseek-v4.1-flash-1214"
	var captured capturedUpstream
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		captured.mu.Lock()
		captured.path, captured.body = r.URL.Path, body
		captured.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"c1","object":"chat.completion","model":"` + upstream + `","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
	}))
	defer server.Close()

	cfg := &internalconfig.Config{OpenAICompatibility: []internalconfig.OpenAICompatibility{{
		Name: "openrouter", BaseURL: server.URL + "/api/v1", Models: []internalconfig.OpenAICompatibilityModel{{Name: upstream, Alias: alias}},
	}}}
	cfg.ModelRoutes = []sdkconfig.ModelRoute{
		{Alias: alias, Targets: []sdkconfig.ModelRouteTarget{{Provider: "openrouter", Model: alias}}},
		{Alias: alias + ":ultrafast", Targets: []sdkconfig.ModelRouteTarget{{
			Provider: "openrouter", Model: alias,
			Params: map[string]any{
				"service_tier": "ultrafast",
				"provider": map[string]any{
					"only":            []string{"fireworks/ultrafast"},
					"order":           []string{"fireworks/ultrafast"},
					"allow_fallbacks": false,
				},
			},
		}}},
	}
	handler := newCompatTierHandler(t, cfg)

	ctx := t.Context()
	if _, _, errMsg := handler.ExecuteWithAuthManager(ctx, "openai", alias+":fast", []byte(`{"model":"`+alias+`:fast"}`), ""); errMsg == nil || errMsg.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("Fast should be unavailable with OpenRouter alone, got %+v", errMsg)
	}
	captured.mu.Lock()
	called := captured.path != ""
	captured.mu.Unlock()
	if called {
		t.Fatal("unsupported request reached OpenRouter")
	}

	for _, tc := range []struct{ name, model, fields string }{
		{"slug", alias + ":ultrafast", `"service_tier":"default",`},
		{"body", alias, `"service_tier":"ultrafast","speed":"fast","provider":{"only":["wafer"]},`},
		{"standard", alias, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			request := []byte(`{"model":"` + tc.model + `",` + tc.fields + `"messages":[{"role":"user","content":"hi"}]}`)
			body, _, errMsg := handler.ExecuteWithAuthManager(ctx, "openai", tc.model, request, "")
			if errMsg != nil {
				t.Fatalf("unexpected error: %v", errMsg.Error)
			}
			captured.mu.Lock()
			defer captured.mu.Unlock()
			got := gjson.ParseBytes(captured.body)
			if captured.path != "/api/v1/chat/completions" || got.Get("model").String() != upstream || got.Get("speed").Exists() {
				t.Fatalf("upstream = %s %s", captured.path, captured.body)
			}
			if tc.name == "standard" {
				if got.Get("service_tier").Exists() || got.Get("provider").Exists() {
					t.Fatalf("standard request inherited tier parameters: %s", captured.body)
				}
			} else if got.Get("service_tier").String() != "ultrafast" || got.Get("provider.only").Raw != `["fireworks/ultrafast"]` ||
				got.Get("provider.order").Raw != `["fireworks/ultrafast"]` || got.Get("provider.allow_fallbacks").Type != gjson.False {
				t.Fatalf("wrong Fireworks routing: %s", captured.body)
			}
			if got := gjson.GetBytes(body, "model").String(); got != alias {
				t.Fatalf("response model = %q, want base alias", got)
			}
		})
	}
}

// Follow-up websocket frames are read the way execution reads a request, and
// a tier with its own route dispatches to that route.
func TestWebsocketTurnResolver(t *testing.T) {
	alpha := &routeTestExecutor{execute: okBody}
	beta := &routeTestExecutor{execute: okBody}
	f := newRouteFixture(t, alpha, beta, testRoutes)
	resolve := f.handler.WebsocketTurnResolver()

	cases := []struct {
		name    string
		model   string
		payload string
		want    coreexecutor.WebsocketTurn
	}{
		{name: "plain", model: "glm-5.3-flash", payload: `{"service_tier":"flex"}`, want: coreexecutor.WebsocketTurn{Model: "glm-5.3-flash", DispatchModel: "glm-5.3-flash", ServiceTier: "flex"}},
		{name: "native slug", model: "glm-5.3-flash:fast", payload: `{}`, want: coreexecutor.WebsocketTurn{Model: "glm-5.3-flash", DispatchModel: "glm-5.3-flash", SpeedTier: "fast", ServiceTier: "fast"}},
		{name: "routed tier", model: "my-custom-model", payload: `{"service_tier":"priority"}`, want: coreexecutor.WebsocketTurn{Model: "my-custom-model", DispatchModel: "my-custom-model:fast", SpeedTier: "fast", ServiceTier: "priority"}},
		{name: "routed slug", model: "my-custom-model:fast", payload: `{}`, want: coreexecutor.WebsocketTurn{Model: "my-custom-model", DispatchModel: "my-custom-model:fast", SpeedTier: "fast", ServiceTier: "fast"}},
	}
	for _, tc := range cases {
		if got := resolve(tc.model, []byte(tc.payload)); got == nil || *got != tc.want {
			t.Fatalf("%s: turn = %+v, want %+v", tc.name, got, tc.want)
		}
	}
	if got := f.handler.SpeedTierDispatchModel("my-custom-model", []byte(`{"speed":"fast"}`)); got != "my-custom-model:fast" {
		t.Fatalf("dispatch model = %q, want the tier route", got)
	}
}

// Routed bodies lose tier-naming fields; a Codex target keeps a non-tier
// service_tier such as flex, which it accepts.
func TestModelRouteBodyKeepsCodexFlex(t *testing.T) {
	body := []byte(`{"model":"X","service_tier":"flex","speed":"fast"}`)
	if got := string(modelRouteBody(body, "codex")); got != `{"model":"X","service_tier":"flex"}` {
		t.Fatalf("codex body = %s", got)
	}
	if got := string(modelRouteBody(body, "openai-compatible-openrouter")); got != `{"model":"X"}` {
		t.Fatalf("openrouter body = %s", got)
	}
	if got := string(modelRouteBody([]byte(`{"model":"X","service_tier":"priority"}`), "codex")); got != `{"model":"X"}` {
		t.Fatalf("codex tier body = %s", got)
	}
}
