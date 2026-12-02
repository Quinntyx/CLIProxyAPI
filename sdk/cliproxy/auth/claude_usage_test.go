package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

const claudeUsageTestBody = `{
	"five_hour": {"utilization": 37.5, "resets_at": "2026-12-02T20:00:00.123456+00:00"},
	"seven_day": {"utilization": 12, "resets_at": null},
	"limits": [
		{"kind": "weekly_scoped", "percent": FABLE_PERCENT, "resets_at": "2026-12-05T00:00:00Z", "scope": {"model": {"display_name": "Fable"}}},
		{"kind": "other", "percent": 100}
	]
}`

// claudeUsageTestServer serves the usage payload with the given Fable percent
// and counts requests.
func claudeUsageTestServer(t *testing.T, fablePercent string, check func(*http.Request)) *atomic.Int32 {
	t.Helper()
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if check != nil {
			check(r)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(strings.ReplaceAll(claudeUsageTestBody, "FABLE_PERCENT", fablePercent)))
	}))
	t.Cleanup(server.Close)
	previous := claudeUsageURL
	claudeUsageURL = server.URL
	t.Cleanup(func() { claudeUsageURL = previous })
	return &hits
}

func benchedClaudeAuth(id, model string, failedAt time.Time, extra map[string]*ModelState) *Auth {
	retry := time.Now().Add(6 * time.Minute)
	e := &Error{HTTPStatus: http.StatusTooManyRequests, Message: "7d limit rejected"}
	states := map[string]*ModelState{model: {Status: StatusError, Unavailable: true, LastError: e, NextRetryAfter: retry, Quota: QuotaState{Exceeded: true, Reason: "quota", NextRecoverAt: retry}, UpdatedAt: failedAt}}
	for k, v := range extra {
		states[k] = v
	}
	return &Auth{ID: id, Provider: "claude", Status: StatusActive, Metadata: map[string]any{"access_token": "test-token"}, ModelStates: states}
}

func registerClaudeTestAuth(t *testing.T, manager *Manager, auth *Auth, model string) {
	t.Helper()
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(auth.ID, "claude", []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() { reg.UnregisterClient(auth.ID) })
	if _, err := manager.Register(context.Background(), auth); err != nil {
		t.Fatal(err)
	}
	reg.SetModelQuotaExceeded(auth.ID, model)
	reg.SuspendClientModel(auth.ID, model, "quota")
}

func TestClaudeUsageDecodesWindowsSendsOAuthHeadersAndCaches(t *testing.T) {
	hits := claudeUsageTestServer(t, "64", func(r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" || r.Header.Get("Anthropic-Beta") != "oauth-2025-04-20" || r.Header.Get("User-Agent") == "" {
			t.Errorf("unexpected request headers: %v", r.Header)
		}
	})
	manager := NewManager(nil, nil, nil)
	if _, err := manager.Register(context.Background(), &Auth{ID: "claude-usage-decode", Provider: "claude", Metadata: map[string]any{"access_token": "test-token"}}); err != nil {
		t.Fatal(err)
	}
	usage, err := manager.ClaudeUsage(context.Background(), "claude-usage-decode")
	if err != nil {
		t.Fatal(err)
	}
	if len(usage.Windows) != 3 {
		t.Fatalf("windows = %+v", usage.Windows)
	}
	five, week, fable := usage.Windows[0], usage.Windows[1], usage.Windows[2]
	if five.ID != "five-hour" || five.UsedPercent != 37.5 || five.ResetsAt.IsZero() {
		t.Fatalf("five-hour = %+v", five)
	}
	if week.ID != "weekly" || week.UsedPercent != 12 || !week.ResetsAt.IsZero() {
		t.Fatalf("weekly = %+v", week)
	}
	if fable.ID != "weekly-fable" || fable.Label != "Weekly · Fable" || fable.UsedPercent != 64 {
		t.Fatalf("fable = %+v", fable)
	}
	if _, err = manager.ClaudeUsage(context.Background(), "claude-usage-decode"); err != nil {
		t.Fatal(err)
	}
	if hits.Load() != 1 {
		t.Fatalf("usage endpoint hits = %d, want 1 (cached)", hits.Load())
	}
}

func TestClaudeUsageLiftsStale429Cooldown(t *testing.T) {
	claudeUsageTestServer(t, "64", nil)
	manager := NewManager(nil, nil, nil)
	model := "claude-usage-lift-model"
	auth := benchedClaudeAuth("claude-usage-lift", model, time.Now().Add(-time.Minute), nil)
	registerClaudeTestAuth(t, manager, auth, model)

	if _, err := manager.ClaudeUsage(context.Background(), auth.ID); err != nil {
		t.Fatal(err)
	}
	got, _ := manager.GetByID(auth.ID)
	if s := got.ModelStates[model]; s.Unavailable || s.Quota.Exceeded || s.LastError != nil || !s.NextRetryAfter.IsZero() {
		t.Fatalf("cooldown not lifted: %+v", s)
	}
	if registry.GetGlobalRegistry().GetModelCount(model) != 1 {
		t.Fatal("registry still blocks the model")
	}
}

func TestClaudeUsageKeepsCooldownWithoutEvidence(t *testing.T) {
	for _, tc := range []string{"window_full", "newer_429", "other_error"} {
		t.Run(tc, func(t *testing.T) {
			fable := "64"
			if tc == "window_full" {
				fable = "100"
			}
			claudeUsageTestServer(t, fable, nil)
			manager := NewManager(nil, nil, nil)
			model := "claude-usage-keep-" + tc
			failedAt := time.Now().Add(-time.Minute)
			if tc == "newer_429" {
				failedAt = time.Now().Add(time.Hour)
			}
			var extra map[string]*ModelState
			if tc == "other_error" {
				extra = map[string]*ModelState{"other": {Status: StatusError, Unavailable: true, LastError: &Error{HTTPStatus: http.StatusForbidden, Message: "forbidden"}}}
			}
			auth := benchedClaudeAuth("claude-usage-keep-"+tc, model, failedAt, extra)
			registerClaudeTestAuth(t, manager, auth, model)

			if _, err := manager.ClaudeUsage(context.Background(), auth.ID); err != nil {
				t.Fatal(err)
			}
			got, _ := manager.GetByID(auth.ID)
			if s := got.ModelStates[model]; !s.Unavailable || s.LastError == nil {
				t.Fatalf("cooldown lifted without evidence: %+v", s)
			}
		})
	}
}

func TestClaudeUsagePollerOnlyChecksCooledOAuthCredentials(t *testing.T) {
	hits := claudeUsageTestServer(t, "64", nil)
	manager := NewManager(nil, nil, nil)
	model := "claude-usage-poll-model"
	registerClaudeTestAuth(t, manager, benchedClaudeAuth("claude-usage-poll-cooled", model, time.Now().Add(-time.Minute), nil), model)
	for _, a := range []*Auth{
		{ID: "claude-usage-poll-healthy", Provider: "claude", Metadata: map[string]any{"access_token": "test-token"}},
		benchedClaudeAuth("claude-usage-poll-apikey", "apikey-model", time.Now().Add(-time.Minute), nil),
	} {
		if a.ID == "claude-usage-poll-apikey" {
			a.Attributes = map[string]string{"api_key": "sk-test"}
		}
		if _, err := manager.Register(context.Background(), a); err != nil {
			t.Fatal(err)
		}
	}
	manager.pollCooledClaudeUsage(context.Background())
	if hits.Load() != 1 {
		t.Fatalf("usage endpoint hits = %d, want 1", hits.Load())
	}
	if _, err := manager.ClaudeUsage(context.Background(), "claude-usage-poll-apikey"); !errors.Is(err, ErrClaudeUsageUnsupported) {
		t.Fatalf("api key credential err = %v", err)
	}
}
