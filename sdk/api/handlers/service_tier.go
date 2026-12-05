package handlers

import (
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/servicetier"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	"github.com/tidwall/gjson"
)

// requestSpeedTier is the canonical speed tier of one inference request.
type requestSpeedTier struct {
	// apply is the tier the executor still has to express upstream. A model
	// route that dispatches to the tier's own target clears it.
	apply string
	// usage is the service tier recorded for usage: the canonical tier, or the
	// client's own service_tier value when no speed tier was requested.
	usage string
}

// resolveSpeedTier parses a request into its base model and speed tier, from
// either a "<model>:fast" slug or the body's service_tier/speed fields. When
// both name a tier and disagree, the slug wins: it is the explicit per-request
// choice, while a body field may be a client-wide default. Home mode forwards
// requests unchanged.
func (h *BaseAPIHandler) resolveSpeedTier(modelName string, rawJSON []byte) (string, requestSpeedTier) {
	if h != nil && h.AuthManager != nil && h.AuthManager.HomeEnabled() {
		return modelName, requestSpeedTier{}
	}
	tier := servicetier.FromBody(rawJSON)
	if base, slugTier := servicetier.SplitModel(strings.TrimSpace(modelName)); slugTier != "" && h.slugNamesSpeedTier(modelName, base) {
		modelName, tier = base, slugTier
	}
	usage := tier
	if usage == "" {
		usage = bodyServiceTierLabel(rawJSON)
	}
	return modelName, requestSpeedTier{apply: tier, usage: usage}
}

// bodyServiceTierLabel returns the client's service_tier value for usage, or
// "auto", the OpenAI semantics of an omitted service_tier.
func bodyServiceTierLabel(rawJSON []byte) string {
	if value := strings.TrimSpace(gjson.GetBytes(rawJSON, "service_tier").String()); value != "" {
		return value
	}
	return coreusage.AutoServiceTier
}

// slugNamesSpeedTier reports whether "<base>:<tier>" names a tier of base. A
// route alias is a tier only when its base is also a route. Any other existing
// model id keeps its suffix, such as Inco's own "<model>:fast" ids.
func (h *BaseAPIHandler) slugNamesSpeedTier(model, base string) bool {
	name := strings.TrimSpace(thinking.ParseSuffix(model).ModelName)
	if h != nil && h.Cfg != nil {
		if _, routed := h.Cfg.LookupModelRoute(name); routed {
			_, baseRouted := h.Cfg.LookupModelRoute(thinking.ParseSuffix(base).ModelName)
			return baseRouted
		}
	}
	return len(util.GetProviderName(name)) == 0
}
