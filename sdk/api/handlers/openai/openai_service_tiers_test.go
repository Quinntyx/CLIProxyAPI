package openai

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/tidwall/gjson"
)

// The /v1/models list form keeps a model's service_tiers and omits the field
// for a model without tiers.
func TestOpenAIModelsKeepsServiceTiers(t *testing.T) {
	gin.SetMode(gin.TestMode)
	registry.GetGlobalRegistry().RegisterClient("service-tiers-codex", "codex", []*registry.ModelInfo{{ID: "gpt-5.5", Object: "model"}})
	registry.GetGlobalRegistry().RegisterClient("service-tiers-compat", "openai-compatible-tierless", []*registry.ModelInfo{{ID: "tierless-model", Object: "model"}})
	t.Cleanup(func() {
		registry.GetGlobalRegistry().UnregisterClient("service-tiers-codex")
		registry.GetGlobalRegistry().UnregisterClient("service-tiers-compat")
	})
	h := NewOpenAIAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil))
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	h.OpenAIModels(c)

	models := map[string]gjson.Result{}
	for _, model := range gjson.GetBytes(recorder.Body.Bytes(), "data").Array() {
		models[model.Get("id").String()] = model
	}
	tiers := models["gpt-5.5"].Get("service_tiers")
	var parsed []map[string]string
	if err := json.Unmarshal([]byte(tiers.Raw), &parsed); err != nil || len(parsed) != 1 || parsed[0]["id"] != "priority" || parsed[0]["name"] != "Fast" {
		t.Fatalf("gpt-5.5 service_tiers = %s", tiers.Raw)
	}
	if models["tierless-model"].Get("service_tiers").Exists() {
		t.Fatalf("tierless model lists service_tiers: %s", models["tierless-model"].Raw)
	}
}

// The legacy completions adapter rebuilds the body; the tier must survive it.
func TestCompletionsAdapterKeepsServiceTier(t *testing.T) {
	out := convertCompletionsRequestToChatCompletions([]byte(`{"model":"X","prompt":"hi","service_tier":"fast"}`))
	if got := gjson.GetBytes(out, "service_tier").String(); got != "fast" {
		t.Fatalf("service_tier = %q: %s", got, out)
	}
}
