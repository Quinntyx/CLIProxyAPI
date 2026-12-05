package handlers

import (
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/servicetier"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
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

// SpeedTierDispatchModel returns the model a request dispatches to: the
// paired "<base>:<tier>" route when its tier has one, otherwise the base model.
// Callers that inspect the model before execution, such as websocket session
// pinning, use it so a tier routed elsewhere is not mistaken for its base.
func (h *BaseAPIHandler) SpeedTierDispatchModel(modelName string, rawJSON []byte) string {
	base, tier := h.resolveSpeedTier(modelName, rawJSON)
	if tierRoute := h.speedTierRouteModel(base, tier.apply); tierRoute != "" {
		return tierRoute
	}
	return base
}

// ResolveWebsocketTurn reads one follow-up websocket frame the way execution
// reads a request, for executors that send it on an open connection. It
// returns nil in Home mode, where frames pass through as sent.
func (h *BaseAPIHandler) ResolveWebsocketTurn(payload []byte) *coreexecutor.WebsocketTurn {
	if h != nil && h.AuthManager != nil && h.AuthManager.HomeEnabled() {
		return nil
	}
	model := strings.TrimSpace(gjson.GetBytes(payload, "model").String())
	base, tier := h.resolveSpeedTier(model, payload)
	return &coreexecutor.WebsocketTurn{
		Model:       base,
		SpeedTier:   tier.apply,
		ServiceTier: tier.usage,
		Reroute:     h.speedTierRouteModel(base, tier.apply) != "",
	}
}

// speedTierRouteModel returns the "<base>:<tier>" route alias a tier
// dispatches to, or "" when base is not a route or the tier has no route.
func (h *BaseAPIHandler) speedTierRouteModel(base, tier string) string {
	if tier == "" || h == nil || h.Cfg == nil {
		return ""
	}
	name := strings.TrimSpace(thinking.ParseSuffix(base).ModelName)
	if _, baseRouted := h.Cfg.LookupModelRoute(name); !baseRouted {
		return ""
	}
	tierModel := servicetier.TierModel(name, tier)
	if _, routed := h.Cfg.LookupModelRoute(tierModel); !routed {
		return ""
	}
	return tierModel
}

// bodyServiceTierLabel returns the client's service_tier value for usage, or
// "auto", the OpenAI semantics of an omitted service_tier.
func bodyServiceTierLabel(rawJSON []byte) string {
	if value := strings.TrimSpace(gjson.GetBytes(rawJSON, "service_tier").String()); value != "" {
		return value
	}
	return coreusage.AutoServiceTier
}

// slugNamesSpeedTier reports whether "<base>:<tier>" names a tier of base.
// The full id wins when it is itself a model: an unpaired route alias, or a
// provider's own model id with the suffix, such as Inco's "<model>:fast"
// endpoints. A paired "<base>:<tier>" route is a tier of its base route.
func (h *BaseAPIHandler) slugNamesSpeedTier(model, base string) bool {
	name := strings.TrimSpace(thinking.ParseSuffix(model).ModelName)
	if h != nil && h.Cfg != nil {
		if _, routed := h.Cfg.LookupModelRoute(name); routed {
			_, baseRouted := h.Cfg.LookupModelRoute(strings.TrimSpace(thinking.ParseSuffix(base).ModelName))
			return baseRouted
		}
	}
	return len(util.GetProviderName(name)) == 0
}
