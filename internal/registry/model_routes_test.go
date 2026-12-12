package registry

import (
	"encoding/json"
	"strings"
	"testing"
)

func availableIDs(r *ModelRegistry, handlerType string) map[string]map[string]any {
	out := make(map[string]map[string]any)
	for _, model := range r.GetAvailableModels(handlerType) {
		id, _ := model["id"].(string)
		if id == "" {
			name, _ := model["name"].(string)
			id = strings.TrimPrefix(name, "models/")
		}
		out[id] = model
	}
	return out
}

func TestModelRoutesProjectAvailableAliasesIntoCatalog(t *testing.T) {
	r := newTestModelRegistry()
	r.RegisterClient("go-key", "openai-compatible-opencode-go", []*ModelInfo{{ID: "mimo-v2.6-pro", Object: "model", OwnedBy: "opencode-go", Created: 1}})
	r.RegisterClient("inco-key", "openai-compatible-inco", []*ModelInfo{{ID: "deepseek-v4.1-flash:fast", Object: "model", OwnedBy: "inco"}})
	r.SetModelRoutes([]ModelRoute{
		{Alias: "my-custom-model", Targets: []ModelRouteTarget{{Provider: "opencode-go", Model: "mimo-v2.6-pro"}, {Provider: "openrouter", Model: "z-ai/glm-5.3-flash"}}},
		{Alias: "my-custom-model:fast", Targets: []ModelRouteTarget{{Provider: "inco", Model: "deepseek-v4.1-flash:fast"}}},
		{Alias: "unavailable-route", Targets: []ModelRouteTarget{{Provider: "openrouter", Model: "z-ai/glm-5.3-flash"}}},
		{Alias: "wrong-provider-route", Targets: []ModelRouteTarget{{Provider: "inco", Model: "mimo-v2.6-pro"}}},
	})

	for _, handlerType := range []string{"openai", "claude", "gemini"} {
		ids := availableIDs(r, handlerType)
		for _, want := range []string{"my-custom-model", "mimo-v2.6-pro", "deepseek-v4.1-flash:fast"} {
			if _, ok := ids[want]; !ok {
				t.Fatalf("%s catalog missing %q: %v", handlerType, want, ids)
			}
		}
		// The paired ":fast" alias is a tier of my-custom-model, not a model.
		for _, hidden := range []string{"my-custom-model:fast", "unavailable-route", "wrong-provider-route"} {
			if _, ok := ids[hidden]; ok {
				t.Fatalf("%s catalog lists %q", handlerType, hidden)
			}
		}
	}
	openai := availableIDs(r, "openai")
	if openai["my-custom-model"]["object"] != "model" || openai["my-custom-model"]["owned_by"] != "opencode-go" {
		t.Fatalf("projected entry = %v", openai["my-custom-model"])
	}
	if got := serviceTierIDs(openai["my-custom-model"]); got != "fast:Fast" {
		t.Fatalf("my-custom-model service_tiers = %q, want fast:Fast", got)
	}
	if _, ok := openai["mimo-v2.6-pro"]["service_tiers"]; ok {
		t.Fatalf("model without tiers lists service_tiers: %v", openai["mimo-v2.6-pro"])
	}

	// Without an available tier target the base alias stops offering the tier;
	// the cache must not keep it, and the tier alias stays hidden.
	r.UnregisterClient("inco-key")
	openai = availableIDs(r, "openai")
	if _, ok := openai["my-custom-model"]["service_tiers"]; ok {
		t.Fatalf("tier remained listed after its only target was unregistered: %v", openai["my-custom-model"])
	}
	if _, ok := openai["my-custom-model:fast"]; ok {
		t.Fatal("paired tier alias listed after its target was unregistered")
	}
}

// An unpaired "<alias>:fast" route is an ordinary alias and stays listed.
func TestModelRoutesUnpairedTierAliasIsListed(t *testing.T) {
	r := newTestModelRegistry()
	r.RegisterClient("inco-key", "openai-compatible-inco", []*ModelInfo{{ID: "deepseek-v4.1-flash:fast", Object: "model", OwnedBy: "inco"}})
	r.SetModelRoutes([]ModelRoute{{Alias: "solo:fast", Targets: []ModelRouteTarget{{Provider: "inco", Model: "deepseek-v4.1-flash:fast"}}}})
	if _, ok := availableIDs(r, "openai")["solo:fast"]; !ok {
		t.Fatal("unpaired tier alias hidden")
	}
}

func serviceTierIDs(model map[string]any) string {
	tiers, _ := model["service_tiers"].([]any)
	parts := make([]string, 0, len(tiers))
	for _, raw := range tiers {
		tier, _ := raw.(map[string]any)
		parts = append(parts, tier["id"].(string)+":"+tier["name"].(string))
	}
	return strings.Join(parts, ",")
}

// Native Codex models list the Codex catalog's tiers and native fast-mode
// Claude models list fast; a model also served elsewhere lists none, because
// a request landing on the other provider could not honour the tier.
func TestCodexDiscoveryCombinesAccountTiers(t *testing.T) {
	const model = "discovered-only"
	for _, fastFirst := range []bool{true, false} {
		r := newTestModelRegistry()
		for _, fast := range []bool{fastFirst, !fastFirst} {
			id := "standard"
			if fast {
				id = "fast"
			}
			r.RegisterClient(id, "codex", []*ModelInfo{{ID: model, CodexTiers: CodexTiers{Known: true, Fast: fast}}})
		}
		if got := serviceTierIDs(availableIDs(r, "openai")[model]); got != "priority:Fast" {
			t.Errorf("fastFirst=%t: got %q", fastFirst, got)
		}
		if r.ClientSupportsCodexTier("standard", model, "fast") || !r.ClientSupportsCodexTier("fast", model, "fast") {
			t.Fatal("account eligibility changed")
		}
		r.UnregisterClient("fast")
		if got := serviceTierIDs(availableIDs(r, "openai")[model]); got != "" {
			t.Errorf("advertised removed tier %q", got)
		}
	}
}

func TestNativeModelServiceTiers(t *testing.T) {
	r := newTestModelRegistry()
	r.RegisterClient("codex-key", "codex", []*ModelInfo{{ID: "gpt-5.5"}, {ID: "gpt-image-2"}, {ID: "gpt-6-sol"}})
	r.RegisterClient("claude-key", "claude", []*ModelInfo{{ID: "claude-opus-5"}, {ID: "claude-haiku-4-5-20251001"}})
	r.RegisterClient("compat-key", "openai-compatible-openrouter", []*ModelInfo{{ID: "gpt-6-sol"}})

	openai := availableIDs(r, "openai")
	cases := map[string]string{
		"gpt-5.5":                   "priority:Fast",
		"gpt-image-2":               "",
		"gpt-6-sol":                 "",
		"claude-opus-5":             "fast:Fast",
		"claude-haiku-4-5-20251001": "",
	}
	for id, want := range cases {
		if got := serviceTierIDs(openai[id]); got != want {
			t.Fatalf("%s service_tiers = %q, want %q", id, got, want)
		}
	}
	if description, _ := openai["gpt-5.5"]["service_tiers"].([]any)[0].(map[string]any)["description"].(string); description == "" {
		t.Fatalf("codex tier lost its catalog description: %v", openai["gpt-5.5"])
	}
	if _, ok := availableIDs(r, "claude")["claude-opus-5"]["service_tiers"]; ok {
		t.Fatal("service_tiers leaked into the Claude list form")
	}
}

func TestModelRoutesOwnCollidingModelIDs(t *testing.T) {
	r := newTestModelRegistry()
	r.RegisterClient("mistral-key", "openai-compatible-mistral", []*ModelInfo{{ID: "deepseek-v4-1-flash-1017", OwnedBy: "mistral"}})
	r.RegisterClient("or-key", "openai-compatible-openrouter", []*ModelInfo{{ID: "shared-id", OwnedBy: "openrouter"}})
	r.SetModelRoutes([]ModelRoute{{Alias: "shared-id", Targets: []ModelRouteTarget{{Provider: "mistral", Model: "deepseek-v4-1-flash-1017"}}}})

	count := 0
	for _, model := range r.GetAvailableModels("openai") {
		if model["id"] == "shared-id" {
			count++
			if model["owned_by"] != "mistral" {
				t.Fatalf("colliding id kept the registered entry: %v", model)
			}
		}
	}
	if count != 1 {
		t.Fatalf("shared-id listed %d times", count)
	}
}

// A Codex catalog refresh that adds a tier reaches the cached model list.
func TestNativeModelServiceTiersFollowCodexCatalogRefresh(t *testing.T) {
	original, _ := GetCodexClientModelsSnapshot()
	t.Cleanup(func() {
		if _, err := loadCodexClientModelsFromBytes(original, "test-restore"); err != nil {
			t.Fatalf("restore catalog: %v", err)
		}
	})
	r := newTestModelRegistry()
	r.RegisterClient("codex-key", "codex", []*ModelInfo{{ID: "gpt-5.5"}})
	if got := serviceTierIDs(availableIDs(r, "openai")["gpt-5.5"]); got != "priority:Fast" {
		t.Fatalf("before refresh = %q", got)
	}
	if CodexSupportsTier("gpt-5.5", "ultrafast") {
		t.Fatal("ultrafast admitted before catalog refresh")
	}

	var catalog map[string]any
	if err := json.Unmarshal(original, &catalog); err != nil {
		t.Fatal(err)
	}
	for _, raw := range catalog["models"].([]any) {
		model := raw.(map[string]any)
		if model["slug"] == "gpt-5.5" {
			model["service_tiers"] = append(model["service_tiers"].([]any), map[string]any{"id": "ultrafast", "name": "Ultrafast"})
		}
	}
	refreshed, _ := json.Marshal(catalog)
	if _, err := loadCodexClientModelsFromBytes(refreshed, "test"); err != nil {
		t.Fatalf("load refreshed catalog: %v", err)
	}
	if got := serviceTierIDs(availableIDs(r, "openai")["gpt-5.5"]); got != "priority:Fast,ultrafast:Ultrafast" {
		t.Fatalf("after refresh = %q", got)
	}
	if !CodexSupportsTier("gpt-5.5", "ultrafast") {
		t.Fatal("ultrafast unavailable after catalog refresh")
	}
}

// A paired tier alias stays hidden by its configured pairing, even while the
// base route has no available target.
func TestModelRoutesTierAliasHiddenWhileBaseUnavailable(t *testing.T) {
	r := newTestModelRegistry()
	r.RegisterClient("inco-key", "openai-compatible-inco", []*ModelInfo{{ID: "deepseek-v4.1-flash:fast", Object: "model", OwnedBy: "inco"}})
	r.SetModelRoutes([]ModelRoute{
		{Alias: "base", Targets: []ModelRouteTarget{{Provider: "openrouter", Model: "z-ai/glm-5.3-flash"}}},
		{Alias: "base:fast", Targets: []ModelRouteTarget{{Provider: "inco", Model: "deepseek-v4.1-flash:fast"}}},
	})
	ids := availableIDs(r, "openai")
	for _, hidden := range []string{"base", "base:fast"} {
		if _, ok := ids[hidden]; ok {
			t.Fatalf("%q listed: %v", hidden, ids)
		}
	}
}

// A Claude model exposed under an OAuth alias keeps the canonical model's tier.
func TestClaudeAliasKeepsFastTier(t *testing.T) {
	r := newTestModelRegistry()
	r.RegisterClient("claude-key", "claude", []*ModelInfo{{ID: "opus-alias", MetadataModelID: "claude-opus-5"}})
	if got := serviceTierIDs(availableIDs(r, "openai")["opus-alias"]); got != "fast:Fast" {
		t.Fatalf("aliased Claude service_tiers = %q", got)
	}
}
