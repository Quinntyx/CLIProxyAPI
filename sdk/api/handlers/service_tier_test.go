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
	if calls := f.snapshot(); len(calls) != 1 || calls[0].model != "deepseek-v4.1-flash:fast" {
		t.Fatalf("calls = %+v", calls)
	}
}

// A plugin router that picks a built-in provider still gets the resolved base
// model and owed tier.
func TestPluginRouterProviderDecisionKeepsSpeedTier(t *testing.T) {
	alpha := &routeTestExecutor{execute: okBody}
	beta := &routeTestExecutor{execute: okBody}
	f := newRouteFixture(t, alpha, beta, testRoutes)
	f.handler.SetModelRouterHost(&handlerModelRouterTestHost{hasRouters: true, route: func(context.Context, pluginapi.ModelRouteRequest, string) (pluginapi.ModelRouteResponse, bool) {
		return pluginapi.ModelRouteResponse{TargetKind: pluginapi.ModelRouteTargetProvider, Target: "beta"}, true
	}})

	if _, _, errMsg := f.handler.ExecuteWithAuthManager(context.Background(), "openai", "glm-5.3-flash:fast", []byte(`{"model":"glm-5.3-flash:fast"}`), ""); errMsg != nil {
		t.Fatalf("unexpected error: %v", errMsg.Error)
	}
	calls := f.snapshot()
	if len(calls) != 1 || calls[0].provider != "beta" || calls[0].model != "glm-5.3-flash" || calls[0].speedTier != "fast" {
		t.Fatalf("calls = %+v", calls)
	}
}

type capturedUpstream struct {
	mu   sync.Mutex
	path string
	body []byte
}

// Slug and body forms travel the real handler and OpenAI-compatible executor
// to the same Inco ":fast" endpoint, with no tier fields on the wire.
func TestSpeedTierReachesIncoFastEndpointEndToEnd(t *testing.T) {
	var captured capturedUpstream
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		captured.mu.Lock()
		captured.path, captured.body = r.URL.Path, body
		captured.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"c1","object":"chat.completion","model":"` + gjson.GetBytes(body, "model").String() + `","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
	}))
	defer server.Close()

	manager := coreauth.NewManager(nil, nil, nil)
	for _, name := range []string{"inco", "mistral"} {
		providerKey := "openai-compatible-" + name
		manager.RegisterExecutor(executor.NewOpenAICompatExecutor(providerKey, &internalconfig.Config{}))
		auth := &coreauth.Auth{ID: "e2e-" + name, Provider: providerKey, Status: coreauth.StatusActive, Attributes: map[string]string{
			"base_url": server.URL + "/" + name + "/v1", "api_key": "test", "compat_name": name, "provider_key": providerKey,
		}}
		if _, err := manager.Register(context.Background(), auth); err != nil {
			t.Fatalf("register %s: %v", name, err)
		}
		model := map[string]string{"inco": "deepseek-v4.1-flash:fast", "mistral": "deepseek-v4-1-flash-1017"}[name]
		registry.GetGlobalRegistry().RegisterClient(auth.ID, providerKey, []*registry.ModelInfo{{ID: model}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
	}
	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{ModelRoutes: []sdkconfig.ModelRoute{
		{Alias: "deepseek-v4.1-flash-1017", Targets: []sdkconfig.ModelRouteTarget{{Provider: "mistral", Model: "deepseek-v4-1-flash-1017"}}},
		{Alias: "deepseek-v4.1-flash-1017:fast", Targets: []sdkconfig.ModelRouteTarget{{Provider: "inco", Model: "deepseek-v4.1-flash:fast"}}},
	}}, manager)

	for _, tc := range []struct{ name, model, body string }{
		{name: "slug", model: "deepseek-v4.1-flash-1017:fast", body: `{"model":"deepseek-v4.1-flash-1017:fast","messages":[{"role":"user","content":"hi"}]}`},
		{name: "body", model: "deepseek-v4.1-flash-1017", body: `{"model":"deepseek-v4.1-flash-1017","service_tier":"fast","speed":"fast","messages":[{"role":"user","content":"hi"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, _, errMsg := handler.ExecuteWithAuthManager(context.Background(), "openai", tc.model, []byte(tc.body), "")
			if errMsg != nil {
				t.Fatalf("unexpected error: %v", errMsg.Error)
			}
			captured.mu.Lock()
			defer captured.mu.Unlock()
			if captured.path != "/inco/v1/chat/completions" || gjson.GetBytes(captured.body, "model").String() != "deepseek-v4.1-flash:fast" {
				t.Fatalf("upstream = %s %s", captured.path, captured.body)
			}
			if strings.Contains(string(captured.body), "service_tier") || strings.Contains(string(captured.body), "speed") {
				t.Fatalf("tier fields reached Inco: %s", captured.body)
			}
			if got := gjson.GetBytes(body, "model").String(); got != "deepseek-v4.1-flash-1017" {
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
	if got := string(modelRouteBody(body, "openai-compatible-inco")); got != `{"model":"X"}` {
		t.Fatalf("inco body = %s", got)
	}
	if got := string(modelRouteBody([]byte(`{"model":"X","service_tier":"priority"}`), "codex")); got != `{"model":"X"}` {
		t.Fatalf("codex tier body = %s", got)
	}
}
