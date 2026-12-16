package auth

import (
	"net/http"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	exec "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestFundingAllowsDirectPaidAndKeepsIncludedCapacityFirst(t *testing.T) {
	m := NewManager(nil, &PolicySelector{}, nil)
	cfg := &config.Config{}
	cfg.Routing.Resources = map[string]string{"gift": "bundled", "custom": "subscription"}
	m.SetConfig(cfg)
	quota := &Auth{ID: "quota", Provider: "codex"}
	gift := &Auth{ID: "gift", Provider: "custom"}
	for _, paid := range []*Auth{
		{ID: "api", Provider: "custom", Attributes: map[string]string{"base_url": "https://openrouter.ai/api/v1"}},
		{ID: "key", Provider: "other", Attributes: map[string]string{AttributeAPIKey: "fixture"}},
	} {
		if got := m.spendable([]*Auth{paid}, exec.Options{}); len(got) != 1 || got[0] != paid {
			t.Fatal("direct paid request blocked")
		}
		if got := m.spendable([]*Auth{paid, gift, quota}, exec.Options{}); len(got) != 1 || got[0] != quota {
			t.Fatal("subscription should win")
		}
		if got := m.spendable([]*Auth{paid, gift}, exec.Options{}); len(got) != 1 || got[0] != gift {
			t.Fatal("bundled should win")
		}
	}
}

func TestFailedTurnGuard(t *testing.T) {
	var guard failedTurns
	now := time.Unix(1000, 0)
	for _, header := range []string{"X-Opencode-Session", "Session-Id", "X-Session-Id", ""} {
		t.Run(header, func(t *testing.T) {
			opts := exec.Options{Headers: http.Header{}, Metadata: map[string]any{exec.CallerScopeMetadataKey: "alice"}, OriginalRequest: []byte(`{"model":"free","messages":[{"role":"user","content":"question"}]}`)}
			if header != "" {
				opts.Headers.Set(header, "thread")
			}
			guard.remember(opts, now)
			retry := opts
			retry.OriginalRequest = []byte(`{"model":"paid","service_tier":"ultrafast","stream":true,"messages":[{"role":"user","content":"question"}]}`)
			if !guard.contains(retry, now.Add(time.Second)) {
				t.Fatal("missed paid retry")
			}
			if guard.contains(retry, now.Add(2*time.Minute)) {
				t.Fatal("expired retry still blocked")
			}
			if header != "" {
				retry.Headers = opts.Headers.Clone()
				retry.Headers.Set(header, "other")
				if guard.contains(retry, now) {
					t.Fatal("unrelated session blocked")
				}
				retry.Headers = opts.Headers
			}
			retry.Metadata = map[string]any{exec.CallerScopeMetadataKey: "bob"}
			if guard.contains(retry, now) {
				t.Fatal("unrelated caller blocked")
			}
			retry.Metadata = opts.Metadata
			retry.OriginalRequest = []byte(`{"messages":[{"role":"user","content":"question"},{"role":"user","content":"next turn"}]}`)
			if guard.contains(retry, now) {
				t.Fatal("new turn blocked")
			}
		})
	}
}

func TestMixedCredentialsNeverRetryOnPurchasedCapacity(t *testing.T) {
	for _, kind := range []string{"execute", "stream", "count"} {
		t.Run(kind, func(t *testing.T) {
			m := NewManager(nil, &PolicySelector{}, nil)
			cfg := &config.Config{}
			cfg.Routing.Resources = map[string]string{"included-key": "bundled", "paid-key": "purchased"}
			m.SetConfig(cfg)
			m.SetRetryConfig(1, 0, 0)
			e := &retryRoundCallExecutor{identifier: "mixed-keys"}
			m.RegisterExecutor(e)
			registerRetryRoundLocalAuths(t, m, e.identifier, "shared", map[string]int{"included-key": 1, "paid-key": 1})
			req := exec.Request{Model: "shared"}
			providers := []string{e.identifier}
			var err error
			switch kind {
			case "execute":
				_, err = m.Execute(t.Context(), providers, req, exec.Options{})
			case "stream":
				_, err = m.ExecuteStream(t.Context(), providers, req, exec.Options{Stream: true})
			case "count":
				_, err = m.ExecuteCount(t.Context(), providers, req, exec.Options{})
			}
			calls := e.ids(kind)
			if err == nil || len(calls) != 2 || calls[0] != "included-key" || calls[1] != "included-key" {
				t.Fatalf("calls %v, error %v", calls, err)
			}
		})
	}
}
