package cliproxy

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func TestAccountDiscoveryLifecycle(t *testing.T) {
	m := coreauth.NewManager(nil, nil, nil)
	s := &Service{cfg: &config.Config{}, coreManager: m}
	if _, err := m.Register(t.Context(), &coreauth.Auth{ID: "startup", Provider: "codex", Metadata: map[string]any{"access_token": "fixture"}}); err != nil {
		t.Fatal(err)
	}
	started, stopped := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) { close(started); <-req.Context().Done(); close(stopped) }))
	defer server.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := s.startAccountDiscovery(ctx, server.URL)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("no immediate discovery request")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("discovery did not shut down")
	}
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("outstanding request survived cancellation")
	}
}

func TestCodexDiscoveryRegistersAndRetainsAccountModels(t *testing.T) {
	ctx := t.Context()
	m := coreauth.NewManager(nil, nil, nil)
	s := &Service{cfg: &config.Config{}, coreManager: m}
	a, err := m.Register(ctx, &coreauth.Auth{ID: "live-codex", Provider: "codex", Metadata: map[string]any{"access_token": "fixture", "account_id": "fixture-id"}})
	if err != nil {
		t.Fatal(err)
	}
	r := registry.GetGlobalRegistry()
	defer r.UnregisterClient(a.ID)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Authorization") != "Bearer fixture" || req.Header.Get("Chatgpt-Account-Id") != "fixture-id" || req.URL.Query().Get("client_version") == "" {
			t.Error("missing Codex identity")
		}
		fmt.Fprint(w, `{"models":[{"slug":"fixture-new","visibility":"list","display_name":"New","context_window":12345,"service_tiers":[{"id":"priority"}]},{"slug":"hidden","visibility":"hide"}]}`)
	}))
	defer upstream.Close()
	if err := s.refreshCodex(ctx, a, upstream.URL); err != nil {
		t.Fatal(err)
	}
	if !r.ClientSupportsModel(a.ID, "fixture-new") || r.ClientSupportsModel(a.ID, "hidden") || !r.ClientSupportsCodexTier(a.ID, "fixture-new", "fast") || r.ClientSupportsCodexTier(a.ID, "fixture-new", "ultrafast") {
		t.Fatal("incorrect account registration")
	}
	other := &coreauth.Auth{ID: "other", Provider: "codex"}
	if len(s.withCodexDiscovery(other, nil)) != 0 {
		t.Fatal("account leak")
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := s.refreshCodex(cancelled, a, upstream.URL); err == nil {
		t.Fatal("refresh ignored cancellation")
	}
	s.registerModelsForAuth(ctx, a)
	if !r.ClientSupportsModel(a.ID, "fixture-new") {
		t.Fatal("re-registration lost last valid discovery")
	}
}
