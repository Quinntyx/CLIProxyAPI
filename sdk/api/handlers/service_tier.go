package handlers

import (
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/servicetier"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	"github.com/tidwall/gjson"
)

// requestSpeedTier is the canonical speed tier of one inference request.
type requestSpeedTier struct {
	// apply is the tier the executor still has to express upstream. A model
	// route target that belongs to the tier's own route clears it.
	apply string
	// usage is the service tier recorded for usage: the client's service_tier
	// value when it names the resolved tier or no tier was resolved, otherwise
	// the canonical tier.
	usage string
}

// resolveSpeedTier parses a request into its base model and speed tier, from
// either a "<model>:fast" slug or the body's service_tier/speed fields. When
// both name a tier and disagree, the slug wins: it is the explicit per-request
// choice, while a body field may be a client-wide default. Home mode forwards
// requests unchanged, since CLIProxyAPIHome owns routing there.
func (h *BaseAPIHandler) resolveSpeedTier(modelName string, rawJSON []byte) (string, requestSpeedTier) {
	if h != nil && h.AuthManager != nil && h.AuthManager.HomeEnabled() {
		return modelName, requestSpeedTier{}
	}
	tier := servicetier.FromBody(rawJSON)
	if base, slugTier := servicetier.SplitModel(strings.TrimSpace(modelName)); slugTier != "" && h.slugNamesSpeedTier(modelName, base) {
		modelName, tier = base, slugTier
	}
	usage := bodyServiceTierLabel(rawJSON)
	if tier != "" && servicetier.FromServiceTier(usage) != tier {
		usage = tier
	}
	return modelName, requestSpeedTier{apply: tier, usage: usage}
}

// SpeedTierBaseModel returns the model a request runs on once a speed tier
// slug is resolved, for callers that inspect the model before execution.
func (h *BaseAPIHandler) SpeedTierBaseModel(modelName string, rawJSON []byte) string {
	base, _ := h.resolveSpeedTier(modelName, rawJSON)
	return base
}

// bodyServiceTierLabel returns the client's service_tier value for usage, or
// "auto", the OpenAI semantics of an omitted service_tier.
func bodyServiceTierLabel(rawJSON []byte) string {
	if value := strings.TrimSpace(gjson.GetBytes(rawJSON, "service_tier").String()); value != "" {
		return value
	}
	return coreusage.AutoServiceTier
}

// slugNamesSpeedTier reports whether "<base>:<tier>" names a tier of base:
// base is a model route, or a model whose upstream offers speed tiers. An
// unpaired route alias or a provider's own model id with the suffix, such as
// Inco's "<model>:fast" endpoints, is an ordinary model id.
func (h *BaseAPIHandler) slugNamesSpeedTier(model, base string) bool {
	name := strings.TrimSpace(thinking.ParseSuffix(model).ModelName)
	baseName := strings.TrimSpace(thinking.ParseSuffix(base).ModelName)
	baseRouted := false
	if h != nil && h.Cfg != nil {
		if _, routed := h.Cfg.LookupModelRoute(name); routed {
			_, baseRouted = h.Cfg.LookupModelRoute(baseName)
			return baseRouted
		}
		_, baseRouted = h.Cfg.LookupModelRoute(baseName)
	}
	if len(util.GetProviderName(name)) > 0 {
		return false
	}
	return baseRouted || registry.GetGlobalRegistry().ModelOffersSpeedTiers(baseName)
}
