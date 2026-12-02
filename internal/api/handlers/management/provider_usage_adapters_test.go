package management

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/tidwall/gjson"
)

func TestOpenRouterKeyWindow(t *testing.T) {
	num := func(v float64) *float64 { return &v }
	cases := []struct {
		name                            string
		data                            string
		used, limit, remaining, percent *float64
	}{
		{"null limit stays unknown", `{"usage":3.5,"limit":null,"limit_remaining":null,"limit_reset":null}`, num(3.5), nil, nil, nil},
		{"absent limit stays unknown", `{"usage":3.5}`, num(3.5), nil, nil, nil},
		{"resetting limit uses remaining", `{"usage":57.5,"limit":10,"limit_remaining":2.5,"limit_reset":"monthly"}`, num(7.5), num(10), num(2.5), num(75)},
		{"zero limit has no percentage", `{"usage":57.5,"limit":0,"limit_remaining":0,"limit_reset":"monthly"}`, num(0), num(0), num(0), nil},
		{"missing remaining falls back to all-time usage", `{"usage":4,"limit":16}`, num(4), num(16), nil, num(25)},
		{"overspent limit", `{"usage":30,"limit":10,"limit_remaining":-2}`, num(12), num(10), num(-2), num(120)},
	}
	same := func(got, want *float64) bool {
		if got == nil || want == nil {
			return got == want
		}
		return *got == *want
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			window, ok := openRouterKeyWindow(gjson.Parse(tc.data))
			if !ok || window.ID != "key" || window.Unit != "usd" {
				t.Fatalf("window = %+v ok=%v", window, ok)
			}
			if !same(window.Used, tc.used) || !same(window.Limit, tc.limit) || !same(window.Remaining, tc.remaining) || !same(window.UsedPercent, tc.percent) {
				t.Fatalf("window = %+v", window)
			}
		})
	}
	if _, ok := openRouterKeyWindow(gjson.Parse(`{"limit":10}`)); ok {
		t.Fatal("a key without usage must not produce a window")
	}
}

func TestMistralBudgetWindow(t *testing.T) {
	num := func(v float64) *float64 { return &v }
	cases := []struct {
		name                            string
		data                            string
		id, label                       string
		money                           bool
		used, limit, remaining, percent *float64
		unit, resetsAt                  string
	}{
		{"allowance budget", `{"usage_percentage":40,"initial_budget":20,"currency":"EUR","reset_at":"2026-12-01T00:00:00Z"}`, "vibe", "Vibe", false, num(8), num(20), num(12), num(40), "eur", "2026-12-01T00:00:00Z"},
		{"money budget", `{"usage_percentage":25,"initial_budget":15,"currency":"USD","reset_at":"2026-12-01T00:00:00Z"}`, "api", "API", true, num(3.75), nil, num(11.25), nil, "usd", "2026-12-01T00:00:00Z"},
		{"untouched money budget", `{"usage_percentage":0,"initial_budget":15,"currency":"USD"}`, "api", "API", true, num(0), nil, num(15), nil, "usd", ""},
		{"money budget without a size", `{"usage_percentage":25,"currency":"USD"}`, "api", "API", true, nil, nil, nil, num(25), "usd", ""},
		{"money budget without a percentage", `{"initial_budget":15,"currency":"USD"}`, "api", "API", true, nil, num(15), nil, nil, "usd", ""},
	}
	same := func(got, want *float64) bool {
		if got == nil || want == nil {
			return got == want
		}
		return *got == *want
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			window := mistralBudgetWindow(gjson.Parse(tc.data), tc.id, tc.label, tc.money)
			if window.ID != tc.id || window.Label != tc.label || window.Unit != tc.unit || window.ResetsAt != tc.resetsAt {
				t.Fatalf("window = %+v", window)
			}
			if !same(window.Used, tc.used) || !same(window.Limit, tc.limit) || !same(window.Remaining, tc.remaining) || !same(window.UsedPercent, tc.percent) {
				t.Fatalf("window = %+v", window)
			}
		})
	}
}

func TestClaudeUsageFallsBackToPassiveWindowsWithoutOAuthToken(t *testing.T) {
	now := time.Now()
	manager := coreauth.NewManager(nil, nil, nil)
	auth := &coreauth.Auth{ID: "claude-api-key", Provider: "claude", Attributes: map[string]string{"api_key": "sk-test"}, Quota: coreauth.QuotaState{
		ObservedAt: now,
		Signals: map[string]string{
			"Anthropic-Ratelimit-Unified-5h-Utilization": "0.25",
			"Anthropic-Ratelimit-Unified-5h-Reset":       fmt.Sprint(now.Add(time.Hour).Unix()),
		},
	}}
	if _, err := manager.Register(context.Background(), auth); err != nil {
		t.Fatal(err)
	}
	h := NewHandlerWithoutConfigFilePath(&config.Config{}, manager)
	provider := &configuredProvider{id: "claude", providerKey: "claude"}
	adapter := provider.usageAdapter()
	if adapter == nil {
		t.Fatal("claude has no usage adapter")
	}
	got := adapter(context.Background(), h, provider, auth, now)
	if got.Status != usageStatusOK || len(got.Windows) != 1 || got.Windows[0].ID != "five-hour" || *got.Windows[0].UsedPercent != 25 {
		t.Fatalf("account = %+v", got)
	}
}
