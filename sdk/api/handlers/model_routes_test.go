package handlers

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/tidwall/gjson"
)

type routeCall struct {
	provider       string
	model          string
	requestedModel any
	params         any
	payload        []byte
	serviceTier    any
	speedTier      any
}

type routeTestExecutor struct {
	id      string
	mu      *sync.Mutex
	calls   *[]routeCall
	execute func(req coreexecutor.Request) (coreexecutor.Response, error)
	stream  func(req coreexecutor.Request) []coreexecutor.StreamChunk
}

func (e *routeTestExecutor) Identifier() string { return e.id }

func (e *routeTestExecutor) record(req coreexecutor.Request, opts coreexecutor.Options) {
	e.mu.Lock()
	defer e.mu.Unlock()
	*e.calls = append(*e.calls, routeCall{
		provider:       e.id,
		model:          req.Model,
		requestedModel: opts.Metadata[coreexecutor.RequestedModelMetadataKey],
		params:         opts.Metadata[coreexecutor.ModelRouteParamsMetadataKey],
		payload:        append([]byte(nil), req.Payload...),
		serviceTier:    opts.Metadata[coreexecutor.ServiceTierMetadataKey],
		speedTier:      opts.Metadata[coreexecutor.SpeedTierMetadataKey],
	})
}

func (e *routeTestExecutor) Execute(_ context.Context, _ *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (coreexecutor.Response, error) {
	e.record(req, opts)
	return e.execute(req)
}

func (e *routeTestExecutor) ExecuteStream(_ context.Context, _ *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	e.record(req, opts)
	chunks := e.stream(req)
	ch := make(chan coreexecutor.StreamChunk, len(chunks))
	for _, chunk := range chunks {
		ch <- chunk
	}
	close(ch)
	return &coreexecutor.StreamResult{Chunks: ch}, nil
}

func (e *routeTestExecutor) Refresh(_ context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	return auth, nil
}

func (e *routeTestExecutor) CountTokens(_ context.Context, _ *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (coreexecutor.Response, error) {
	e.record(req, opts)
	return e.execute(req)
}

func (e *routeTestExecutor) HttpRequest(context.Context, *coreauth.Auth, *http.Request) (*http.Response, error) {
	return nil, &coreauth.Error{Code: "not_implemented", HTTPStatus: http.StatusNotImplemented}
}

type routeFixture struct {
	handler *BaseAPIHandler
	calls   *[]routeCall
	mu      *sync.Mutex
}

func (f *routeFixture) snapshot() []routeCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]routeCall(nil), (*f.calls)...)
}

func upstreamStatusError(status int, message string) error {
	return &coreauth.Error{Code: "upstream", Message: message, HTTPStatus: status}
}

// newRouteFixture registers an OpenAI-compatible provider "alpha" and a built-in
// style provider "beta" serving unrelated models.
func newRouteFixture(t *testing.T, alpha, beta *routeTestExecutor, routes []sdkconfig.ModelRoute) *routeFixture {
	t.Helper()
	mu := &sync.Mutex{}
	calls := &[]routeCall{}
	alpha.id, alpha.mu, alpha.calls = "openai-compatible-alpha", mu, calls
	beta.id, beta.mu, beta.calls = "beta", mu, calls
	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(alpha)
	manager.RegisterExecutor(beta)
	alphaAuth := &coreauth.Auth{ID: "route-alpha-auth", Provider: alpha.id, Status: coreauth.StatusActive, Attributes: map[string]string{"api_key": "alpha-test", "compat_name": "alpha", "provider_key": alpha.id}}
	betaAuth := &coreauth.Auth{ID: "route-beta-auth", Provider: beta.id, Status: coreauth.StatusActive}
	for _, auth := range []*coreauth.Auth{alphaAuth, betaAuth} {
		if _, err := manager.Register(context.Background(), auth); err != nil {
			t.Fatalf("register %s: %v", auth.ID, err)
		}
	}
	registry.GetGlobalRegistry().RegisterClient(alphaAuth.ID, alpha.id, []*registry.ModelInfo{{ID: "mimo-v2.6-pro"}})
	registry.GetGlobalRegistry().RegisterClient(betaAuth.ID, beta.id, []*registry.ModelInfo{{ID: "glm-5.3-flash"}, {ID: "vendor-model:fast"}})
	t.Cleanup(func() {
		registry.GetGlobalRegistry().UnregisterClient(alphaAuth.ID)
		registry.GetGlobalRegistry().UnregisterClient(betaAuth.ID)
	})
	handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{ModelRoutes: routes}, manager)
	return &routeFixture{handler: handler, calls: calls, mu: mu}
}

var testRoutes = []sdkconfig.ModelRoute{
	{Alias: "my-custom-model", Targets: []sdkconfig.ModelRouteTarget{
		{Provider: "alpha", Model: "mimo-v2.6-pro"},
		{Provider: "beta", Model: "glm-5.3-flash", Params: map[string]any{"provider": map[string]any{"only": []any{"wafer"}, "allow_fallbacks": false}}},
	}},
	{Alias: "my-custom-model:fast", Targets: []sdkconfig.ModelRouteTarget{
		{Provider: "beta", Model: "vendor-model:fast"},
	}},
}

func okBody(req coreexecutor.Request) (coreexecutor.Response, error) {
	return coreexecutor.Response{Payload: []byte(`{"id":"x","object":"chat.completion","model":"` + req.Model + `","choices":[]}`)}, nil
}

func TestModelRouteTriesQuotaBeforeMeteredTarget(t *testing.T) {
	f := newRouteFixture(t, &routeTestExecutor{execute: okBody}, &routeTestExecutor{execute: okBody}, testRoutes)
	f.handler.AuthManager.SetSelector(&coreauth.PolicySelector{})
	cfg := &sdkconfig.Config{}
	cfg.Routing.Resources = map[string]string{"route-alpha-auth": "bundled"}
	f.handler.AuthManager.SetConfig(cfg)
	_, _, errMsg := f.handler.ExecuteWithAuthManager(t.Context(), "openai", "my-custom-model", []byte(`{"model":"my-custom-model","messages":[]}`), "")
	if calls := f.snapshot(); errMsg != nil || len(calls) != 1 || calls[0].provider != "beta" {
		t.Fatalf("expected subscription first: %+v, %v", calls, errMsg)
	}
}

func TestModelRouteFallsBackAcrossUnrelatedModelsInOrder(t *testing.T) {
	alpha := &routeTestExecutor{execute: func(coreexecutor.Request) (coreexecutor.Response, error) {
		return coreexecutor.Response{}, upstreamStatusError(http.StatusServiceUnavailable, `{"error":{"message":"overloaded"}}`)
	}}
	beta := &routeTestExecutor{execute: okBody}
	f := newRouteFixture(t, alpha, beta, testRoutes)

	body, _, errMsg := f.handler.ExecuteWithAuthManager(context.Background(), "openai", "my-custom-model", []byte(`{"model":"my-custom-model","messages":[]}`), "")
	if errMsg != nil {
		t.Fatalf("unexpected error: %v", errMsg.Error)
	}
	if got := gjson.GetBytes(body, "model").String(); got != "my-custom-model" {
		t.Fatalf("response model = %q, want alias", got)
	}
	calls := f.snapshot()
	if len(calls) < 2 {
		t.Fatalf("calls = %+v, want alpha then beta", calls)
	}
	first, last := calls[0], calls[len(calls)-1]
	if first.provider != "openai-compatible-alpha" || first.model != "mimo-v2.6-pro" {
		t.Fatalf("first call = %+v", first)
	}
	if last.provider != "beta" || last.model != "glm-5.3-flash" {
		t.Fatalf("last call = %+v", last)
	}
	for _, call := range calls {
		if call.requestedModel != "my-custom-model" {
			t.Fatalf("requested model metadata = %v, want alias", call.requestedModel)
		}
	}
	if first.params != nil {
		t.Fatalf("alpha params = %v, want none", first.params)
	}
	params, ok := last.params.(map[string]any)
	if !ok || params["provider"] == nil {
		t.Fatalf("beta params = %#v", last.params)
	}
}

// Fast reached by slug ("<alias>:fast") or by body (service_tier/speed) lands
// on the same paired ":fast" route target. The client sees and usage records
// the base alias plus the tier, and the tier fields never reach the target.
func TestModelRouteFastSlugAndBodyReachSameTierTarget(t *testing.T) {
	cases := []struct {
		name  string
		model string
		body  string
		usage string
	}{
		{name: "slug", model: "my-custom-model:fast", body: `{"model":"my-custom-model:fast"}`, usage: "fast"},
		{name: "service_tier fast", model: "my-custom-model", body: `{"model":"my-custom-model","service_tier":"fast"}`, usage: "fast"},
		{name: "service_tier priority", model: "my-custom-model", body: `{"model":"my-custom-model","service_tier":"priority"}`, usage: "priority"},
		{name: "anthropic speed", model: "my-custom-model", body: `{"model":"my-custom-model","speed":"fast"}`, usage: "fast"},
		// Both forms present: the slug wins over a disagreeing body tier.
		{name: "slug wins over body default", model: "my-custom-model:fast", body: `{"model":"my-custom-model:fast","service_tier":"default"}`, usage: "fast"},
		{name: "slug wins over body ultrafast", model: "my-custom-model:fast", body: `{"model":"my-custom-model:fast","service_tier":"ultrafast"}`, usage: "fast"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			alpha := &routeTestExecutor{execute: okBody}
			beta := &routeTestExecutor{execute: okBody}
			f := newRouteFixture(t, alpha, beta, testRoutes)

			body, _, errMsg := f.handler.ExecuteWithAuthManager(context.Background(), "openai", tc.model, []byte(tc.body), "")
			if errMsg != nil {
				t.Fatalf("unexpected error: %v", errMsg.Error)
			}
			if got := gjson.GetBytes(body, "model").String(); got != "my-custom-model" {
				t.Fatalf("response model = %q, want base alias", got)
			}
			calls := f.snapshot()
			if len(calls) != 1 || calls[0].provider != "beta" || calls[0].model != "vendor-model:fast" {
				t.Fatalf("calls = %+v", calls)
			}
			call := calls[0]
			if call.requestedModel != "my-custom-model" || call.serviceTier != tc.usage {
				t.Fatalf("usage metadata = (%v, %v), want (my-custom-model, %s)", call.requestedModel, call.serviceTier, tc.usage)
			}
			// The executor still receives the requested tier in metadata.
			if call.speedTier != "fast" {
				t.Fatalf("tier route target owes speed tier %v, want fast", call.speedTier)
			}
			if gjson.GetBytes(call.payload, "service_tier").Exists() || gjson.GetBytes(call.payload, "speed").Exists() {
				t.Fatalf("tier fields reached the route target: %s", call.payload)
			}
		})
	}
}

func TestModelRouteFastStreamReachesTierTarget(t *testing.T) {
	alpha := &routeTestExecutor{stream: func(req coreexecutor.Request) []coreexecutor.StreamChunk { return nil }}
	beta := &routeTestExecutor{stream: func(req coreexecutor.Request) []coreexecutor.StreamChunk {
		return []coreexecutor.StreamChunk{{Payload: []byte(`data: {"model":"` + req.Model + `"}`)}}
	}}
	f := newRouteFixture(t, alpha, beta, testRoutes)

	dataChan, _, errChan := f.handler.ExecuteStreamWithAuthManager(context.Background(), "openai", "my-custom-model", []byte(`{"model":"my-custom-model","service_tier":"fast","stream":true}`), "")
	var chunks []string
	for chunk := range dataChan {
		chunks = append(chunks, string(chunk))
	}
	for errMsg := range errChan {
		if errMsg != nil {
			t.Fatalf("stream error: %v", errMsg.Error)
		}
	}
	calls := f.snapshot()
	if len(calls) != 1 || calls[0].provider != "beta" || calls[0].model != "vendor-model:fast" {
		t.Fatalf("calls = %+v", calls)
	}
	if len(chunks) != 1 || !strings.Contains(chunks[0], `"model":"my-custom-model"`) {
		t.Fatalf("chunks = %q, want base alias", chunks)
	}
}

func TestModelRouteRejectsUnsupportedFloor(t *testing.T) {
	f := newRouteFixture(t, &routeTestExecutor{execute: okBody}, &routeTestExecutor{execute: okBody}, testRoutes)
	if _, _, errMsg := f.handler.ExecuteWithAuthManager(context.Background(), "openai", "my-custom-model:ultrafast", []byte(`{"model":"my-custom-model:ultrafast"}`), ""); errMsg == nil || len(f.snapshot()) != 0 {
		t.Fatal("downgraded ultrafast request")
	}
	if _, _, errMsg := f.handler.ExecuteWithAuthManager(context.Background(), "openai", "my-custom-model", []byte(`{"model":"my-custom-model","service_tier":"flex"}`), ""); errMsg != nil {
		t.Fatalf("unexpected error: %v", errMsg.Error)
	}
	calls := f.snapshot()
	last := calls[len(calls)-1]
	if last.provider != "openai-compatible-alpha" || last.speedTier != nil || last.serviceTier != "flex" {
		t.Fatalf("plain call = %+v, want base route, no tier, usage flex", last)
	}
	if gjson.GetBytes(last.payload, "service_tier").Exists() {
		t.Fatalf("service_tier reached the route target: %s", last.payload)
	}
}

// Outside model routes, a ":fast" slug becomes the base model plus an owed
// tier for the executor to express, whichever providers serve the model. A
// provider's own ":fast" model id stays an ordinary model.
func TestFastSlugOnNativeAndProviderModels(t *testing.T) {
	alpha := &routeTestExecutor{execute: okBody}
	beta := &routeTestExecutor{execute: okBody}
	f := newRouteFixture(t, alpha, beta, testRoutes)
	codex := &routeTestExecutor{id: "codex", mu: f.mu, calls: f.calls, execute: okBody}
	f.handler.AuthManager.RegisterExecutor(codex)
	codexAuth := &coreauth.Auth{ID: "route-codex-auth", Provider: "codex", Status: coreauth.StatusActive}
	if _, err := f.handler.AuthManager.Register(context.Background(), codexAuth); err != nil {
		t.Fatalf("register codex: %v", err)
	}
	registry.GetGlobalRegistry().RegisterClient(codexAuth.ID, "codex", []*registry.ModelInfo{{ID: "gpt-5.5"}})
	// A second provider for the same model does not change how the slug parses.
	registry.GetGlobalRegistry().RegisterClient("route-alpha-gpt", "openai-compatible-alpha", []*registry.ModelInfo{{ID: "gpt-5.5"}})
	t.Cleanup(func() {
		registry.GetGlobalRegistry().UnregisterClient(codexAuth.ID)
		registry.GetGlobalRegistry().UnregisterClient("route-alpha-gpt")
	})

	if _, _, errMsg := f.handler.ExecuteWithAuthManager(context.Background(), "openai", "gpt-5.5:fast", []byte(`{"model":"gpt-5.5:fast"}`), ""); errMsg != nil {
		t.Fatalf("unexpected error: %v", errMsg.Error)
	}
	calls := f.snapshot()
	if len(calls) != 1 || calls[0].model != "gpt-5.5" || calls[0].speedTier != "fast" || calls[0].requestedModel != "gpt-5.5" {
		t.Fatalf("native slug call = %+v", calls)
	}

	if _, _, errMsg := f.handler.ExecuteWithAuthManager(context.Background(), "openai", "vendor-model:fast", []byte(`{"model":"vendor-model:fast"}`), ""); errMsg != nil {
		t.Fatalf("unexpected error: %v", errMsg.Error)
	}
	calls = f.snapshot()
	last := calls[len(calls)-1]
	if last.model != "vendor-model:fast" || last.speedTier != nil || last.serviceTier != "auto" {
		t.Fatalf("provider :fast id call = %+v", last)
	}

}

func TestFailedFastRouteCannotFallBackToStandard(t *testing.T) {
	f := newRouteFixture(t, &routeTestExecutor{execute: okBody}, &routeTestExecutor{execute: func(coreexecutor.Request) (coreexecutor.Response, error) {
		return coreexecutor.Response{}, upstreamStatusError(http.StatusServiceUnavailable, `{"error":{"message":"overloaded"}}`)
	}}, testRoutes)
	if _, _, errMsg := f.handler.ExecuteWithAuthManager(context.Background(), "openai", "my-custom-model", []byte(`{"model":"my-custom-model","service_tier":"fast"}`), ""); errMsg == nil || len(f.snapshot()) != 1 {
		t.Fatal("retried a Fast request on a standard endpoint")
	}
}

func TestModelRouteStopsOnCallerRequestFault(t *testing.T) {
	alpha := &routeTestExecutor{execute: func(coreexecutor.Request) (coreexecutor.Response, error) {
		return coreexecutor.Response{}, upstreamStatusError(http.StatusBadRequest, `{"error":{"message":"messages is required","type":"invalid_request_error"}}`)
	}}
	beta := &routeTestExecutor{execute: okBody}
	f := newRouteFixture(t, alpha, beta, testRoutes)

	_, _, errMsg := f.handler.ExecuteWithAuthManager(context.Background(), "openai", "my-custom-model", []byte(`{"model":"my-custom-model"}`), "")
	if errMsg == nil || errMsg.StatusCode != http.StatusBadRequest {
		t.Fatalf("errMsg = %+v, want 400", errMsg)
	}
	for _, call := range f.snapshot() {
		if call.provider == "beta" {
			t.Fatalf("request fault failed over to beta: %+v", f.snapshot())
		}
	}
}

func TestModelRouteDoesNotFailOverAfterCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	alpha := &routeTestExecutor{execute: func(coreexecutor.Request) (coreexecutor.Response, error) {
		cancel()
		return coreexecutor.Response{}, context.Canceled
	}}
	beta := &routeTestExecutor{execute: okBody}
	f := newRouteFixture(t, alpha, beta, testRoutes)

	_, _, errMsg := f.handler.ExecuteWithAuthManager(ctx, "openai", "my-custom-model", []byte(`{"model":"my-custom-model"}`), "")
	if errMsg == nil {
		t.Fatal("expected cancellation error")
	}
	for _, call := range f.snapshot() {
		if call.provider == "beta" {
			t.Fatalf("canceled request failed over: %+v", f.snapshot())
		}
	}
}

func collectRouteStream(t *testing.T, dataChan <-chan []byte, errChan <-chan *interfaces.ErrorMessage) (string, *interfaces.ErrorMessage) {
	t.Helper()
	var out strings.Builder
	var lastErr *interfaces.ErrorMessage
	for dataChan != nil || errChan != nil {
		select {
		case chunk, ok := <-dataChan:
			if !ok {
				dataChan = nil
				continue
			}
			out.Write(chunk)
			out.WriteString("\n")
		case errMsg, ok := <-errChan:
			if !ok {
				errChan = nil
				continue
			}
			if errMsg != nil {
				lastErr = errMsg
			}
		}
	}
	return out.String(), lastErr
}

func TestModelRouteStreamFailsOverBeforeFirstOutput(t *testing.T) {
	alpha := &routeTestExecutor{stream: func(coreexecutor.Request) []coreexecutor.StreamChunk {
		return []coreexecutor.StreamChunk{{Err: upstreamStatusError(http.StatusTooManyRequests, `{"error":{"message":"rate limited"}}`)}}
	}}
	beta := &routeTestExecutor{stream: func(req coreexecutor.Request) []coreexecutor.StreamChunk {
		return []coreexecutor.StreamChunk{
			{Payload: []byte(`{"model":"` + req.Model + `","choices":[{"delta":{"content":"hi"}}]}`)},
			{Payload: []byte(`{"model":"` + req.Model + `","choices":[{"delta":{"content":"!"}}]}`)},
		}
	}}
	f := newRouteFixture(t, alpha, beta, testRoutes)

	dataChan, _, errChan := f.handler.ExecuteStreamWithAuthManager(context.Background(), "openai", "my-custom-model", []byte(`{"model":"my-custom-model","stream":true}`), "")
	out, errMsg := collectRouteStream(t, dataChan, errChan)
	if errMsg != nil {
		t.Fatalf("unexpected stream error: %v", errMsg.Error)
	}
	if strings.Count(out, `"model":"my-custom-model"`) != 2 || strings.Contains(out, "glm-5.3-flash") {
		t.Fatalf("stream output = %q, want alias model on both chunks", out)
	}
	calls := f.snapshot()
	if calls[0].provider != "openai-compatible-alpha" || calls[len(calls)-1].provider != "beta" {
		t.Fatalf("calls = %+v", calls)
	}
}

func TestModelRouteStreamNeverFailsOverAfterOutputBegins(t *testing.T) {
	alpha := &routeTestExecutor{stream: func(req coreexecutor.Request) []coreexecutor.StreamChunk {
		return []coreexecutor.StreamChunk{
			{Payload: []byte(`{"model":"` + req.Model + `","choices":[{"delta":{"content":"partial"}}]}`)},
			{Err: upstreamStatusError(http.StatusBadGateway, `{"error":{"message":"upstream reset"}}`)},
		}
	}}
	beta := &routeTestExecutor{stream: func(coreexecutor.Request) []coreexecutor.StreamChunk {
		return []coreexecutor.StreamChunk{{Payload: []byte(`{"choices":[]}`)}}
	}}
	f := newRouteFixture(t, alpha, beta, testRoutes)

	dataChan, _, errChan := f.handler.ExecuteStreamWithAuthManager(context.Background(), "openai", "my-custom-model", []byte(`{"model":"my-custom-model","stream":true}`), "")
	out, errMsg := collectRouteStream(t, dataChan, errChan)
	if !strings.Contains(out, "partial") || !strings.Contains(out, `"model":"my-custom-model"`) {
		t.Fatalf("stream output = %q", out)
	}
	if errMsg == nil {
		t.Fatal("expected the mid-stream error to reach the client")
	}
	for _, call := range f.snapshot() {
		if call.provider == "beta" {
			t.Fatalf("stream failed over after output began: %+v", f.snapshot())
		}
	}
}

func TestModelRouteDoesNotInterceptUnroutedModels(t *testing.T) {
	alpha := &routeTestExecutor{execute: okBody}
	beta := &routeTestExecutor{execute: okBody}
	f := newRouteFixture(t, alpha, beta, testRoutes)

	body, _, errMsg := f.handler.ExecuteWithAuthManager(context.Background(), "openai", "glm-5.3-flash", []byte(`{"model":"glm-5.3-flash"}`), "")
	if errMsg != nil {
		t.Fatalf("unexpected error: %v", errMsg.Error)
	}
	if got := gjson.GetBytes(body, "model").String(); got != "glm-5.3-flash" {
		t.Fatalf("direct model response = %q", got)
	}
	calls := f.snapshot()
	if len(calls) != 1 || calls[0].requestedModel != "glm-5.3-flash" || calls[0].params != nil {
		t.Fatalf("calls = %+v", calls)
	}
}

func TestModelRouteBlocksPaidFailoverAndHarnessRetry(t *testing.T) {
	const alias = "deepseek-v4.1-flash"
	routes := []sdkconfig.ModelRoute{
		{Alias: alias, Targets: []sdkconfig.ModelRouteTarget{
			{Provider: "beta", Model: "glm-5.3-flash"},
			{Provider: "alpha", Model: "mimo-v2.6-pro"},
		}},
		{Alias: alias + ":ultrafast", Targets: []sdkconfig.ModelRouteTarget{
			{Provider: "alpha", Model: "mimo-v2.6-pro", Params: map[string]any{"service_tier": "ultrafast"}},
		}},
	}
	paid := &routeTestExecutor{execute: okBody, stream: func(req coreexecutor.Request) []coreexecutor.StreamChunk {
		return []coreexecutor.StreamChunk{{Payload: []byte(`data: {"model":"mimo-v2.6-pro"}`)}}
	}}
	quota := &routeTestExecutor{execute: func(coreexecutor.Request) (coreexecutor.Response, error) {
		return coreexecutor.Response{}, upstreamStatusError(http.StatusTooManyRequests, "quota exhausted")
	}}
	f := newRouteFixture(t, paid, quota, routes)
	f.handler.AuthManager.SetSelector(&coreauth.PolicySelector{})
	ctx := contextWithHeaders(http.Header{"X-Opencode-Session": {"conversation"}})
	body := []byte(`{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"repeat"}]}`)
	if _, _, errMsg := f.handler.ExecuteWithAuthManager(ctx, "openai", alias, body, ""); errMsg == nil || errMsg.StatusCode != 429 {
		t.Fatalf("expected original quota error, got %+v", errMsg)
	}
	if _, _, errMsg := f.handler.ExecuteWithAuthManager(ctx, "openai", alias, body, ""); errMsg == nil {
		t.Fatal("cooldown allowed paid fallback")
	}
	retry := []byte(`{"model":"deepseek-v4.1-flash","service_tier":"ultrafast","messages":[{"role":"user","content":"repeat"}],"stream":true}`)
	_, _, errs := f.handler.ExecuteStreamWithAuthManager(ctx, "openai", alias, retry, "")
	if errMsg := <-errs; errMsg == nil || errMsg.StatusCode != http.StatusPaymentRequired {
		t.Fatalf("expected a blocked harness retry, got %+v", errMsg)
	}
	for _, call := range f.snapshot() {
		if call.provider != quota.id {
			t.Fatalf("paid fallback reached %s", call.provider)
		}
	}
	next := []byte(`{"model":"deepseek-v4.1-flash:ultrafast","messages":[{"role":"user","content":"new turn"}]}`)
	if _, _, errMsg := f.handler.ExecuteWithAuthManager(ctx, "openai", alias+":ultrafast", next, ""); errMsg != nil {
		t.Fatalf("direct paid request failed: %v", errMsg.Error)
	}
	calls := f.snapshot()
	if calls[len(calls)-1].provider != paid.id {
		t.Fatalf("unexpected calls: %+v", calls)
	}
}

func TestModelRouteMissingSubscriptionDoesNotEnablePaidFallback(t *testing.T) {
	const alias = "shared"
	routes := []sdkconfig.ModelRoute{{Alias: alias, Targets: []sdkconfig.ModelRouteTarget{
		{Provider: "offline", Model: alias},
		{Provider: "alpha", Model: "mimo-v2.6-pro"},
	}}}
	f := newRouteFixture(t, &routeTestExecutor{execute: okBody}, &routeTestExecutor{}, routes)
	f.handler.AuthManager.SetSelector(&coreauth.PolicySelector{})
	cfg := &sdkconfig.Config{}
	cfg.Routing.Resources = map[string]string{"openai-compatible-offline": "subscription"}
	f.handler.AuthManager.SetConfig(cfg)
	_, _, errMsg := f.handler.ExecuteWithAuthManager(t.Context(), "openai", alias, []byte(`{"model":"shared","messages":[{"role":"user","content":"hello"}]}`), "")
	if errMsg == nil || len(f.snapshot()) != 0 {
		t.Fatalf("missing subscription enabled a charge: %+v, %v", f.snapshot(), errMsg)
	}
}

func TestModelRoutePaidToPaidFailover(t *testing.T) {
	first := &routeTestExecutor{execute: func(coreexecutor.Request) (coreexecutor.Response, error) {
		return coreexecutor.Response{}, upstreamStatusError(http.StatusServiceUnavailable, "unavailable")
	}}
	f := newRouteFixture(t, first, &routeTestExecutor{execute: okBody}, testRoutes)
	f.handler.AuthManager.SetSelector(&coreauth.PolicySelector{})
	cfg := &sdkconfig.Config{}
	cfg.Routing.Resources = map[string]string{"beta": "purchased"}
	f.handler.AuthManager.SetConfig(cfg)
	_, _, errMsg := f.handler.ExecuteWithAuthManager(t.Context(), "openai", "my-custom-model", []byte(`{"model":"my-custom-model","messages":[]}`), "")
	if calls := f.snapshot(); errMsg != nil || len(calls) != 2 || calls[1].provider != "beta" {
		t.Fatalf("paid failover failed: %+v, %v", calls, errMsg)
	}
}

func TestGLMFreeRoute(t *testing.T) {
	const free = "z-ai/glm-5.3:free"
	const normal = "z-ai/glm-5.3"
	routes := []sdkconfig.ModelRoute{
		{Alias: "glm-5.3", Targets: []sdkconfig.ModelRouteTarget{{Provider: "alpha", Model: normal}}},
		{Alias: "glm-5.3:free", Targets: []sdkconfig.ModelRouteTarget{{Provider: "alpha", Model: free}}},
	}
	for _, tc := range []struct {
		slug, body string
		want       []string
		fail       bool
	}{
		{"glm-5.3", "{}", []string{free, normal}, false},
		{"glm-5.3:free", "{}", []string{free}, true},
		{"glm-5.3", `{"service_tier":"free"}`, []string{free}, true},
		{"glm-5.3:normal", `{"service_tier":"fast"}`, []string{normal}, false},
		{"glm-5.3", `{"service_tier":"normal"}`, []string{normal}, false},
	} {
		t.Run(tc.slug+tc.body, func(t *testing.T) {
			f := newRouteFixture(t, &routeTestExecutor{execute: func(req coreexecutor.Request) (coreexecutor.Response, error) {
				if req.Model == free {
					return coreexecutor.Response{}, upstreamStatusError(503, "overloaded")
				}
				return okBody(req)
			}}, &routeTestExecutor{}, routes)
			registry.GetGlobalRegistry().RegisterClient("route-alpha-auth", "openai-compatible-alpha", []*registry.ModelInfo{{ID: free}, {ID: normal}})
			_, _, errMsg := f.handler.ExecuteWithAuthManager(t.Context(), "openai", tc.slug, []byte(tc.body), "")
			calls := f.snapshot()
			if (errMsg != nil) != tc.fail || len(calls) != len(tc.want) {
				t.Fatalf("calls %+v, error %v", calls, errMsg)
			}
			for i, want := range tc.want {
				if calls[i].model != want {
					t.Fatalf("call %d = %s, want %s", i, calls[i].model, want)
				}
			}
		})
	}
}

func TestFreeRouteRejectsOrdinaryUpstream(t *testing.T) {
	routes := []sdkconfig.ModelRoute{
		{Alias: "glm", Targets: []sdkconfig.ModelRouteTarget{{Provider: "beta", Model: "glm-5.3-flash"}}},
		{Alias: "glm:free", Targets: []sdkconfig.ModelRouteTarget{{Provider: "alpha", Model: "mimo-v2.6-pro"}}},
	}
	f := newRouteFixture(t, &routeTestExecutor{execute: okBody}, &routeTestExecutor{execute: okBody}, routes)
	_, _, errMsg := f.handler.ExecuteWithAuthManager(t.Context(), "openai", "glm:free", []byte("{}"), "")
	if calls := f.snapshot(); errMsg == nil || len(calls) != 0 {
		t.Fatalf("expected rejection before dispatch, calls %+v, error %v", calls, errMsg)
	}
}
