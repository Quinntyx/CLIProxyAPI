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
	// apply is the tier executors express upstream where they can.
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

// WebsocketTurnResolver returns the reader executors use for follow-up frames
// on an open upstream connection, or nil in Home mode, where frames pass
// through as sent.
func (h *BaseAPIHandler) WebsocketTurnResolver() coreexecutor.WebsocketTurnResolver {
	if h != nil && h.AuthManager != nil && h.AuthManager.HomeEnabled() {
		return nil
	}
	return h.resolveWebsocketTurn
}

func (h *BaseAPIHandler) resolveWebsocketTurn(model string, payload []byte) *coreexecutor.WebsocketTurn {
	base, tier := h.resolveSpeedTier(model, payload)
	dispatch := h.speedTierRouteModel(base, tier.apply)
	if dispatch == "" {
		dispatch = base
	}
	return &coreexecutor.WebsocketTurn{Model: base, DispatchModel: dispatch, SpeedTier: tier.apply, ServiceTier: tier.usage}
}

// speedTierRouteModel returns the "<base>:<tier>" route alias a tier
// dispatches to, or "" when base is not a route or the tier has no route.
func (h *BaseAPIHandler) speedTierRouteModel(base, tier string) string {
	if tier == "" || h == nil || h.Cfg == nil {
		return ""
	}
	name := strings.TrimSpace(base)
	if _, exact := h.Cfg.LookupModelRoute(name); !exact {
		name = strings.TrimSpace(thinking.ParseSuffix(base).ModelName)
		if _, baseRouted := h.Cfg.LookupModelRoute(name); !baseRouted {
			return ""
		}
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
			return h.isModelRoute(base)
		}
	}
	return len(util.GetProviderName(name)) == 0
}

// isModelRoute reports whether model names a route alias, exactly or below a
// thinking suffix, the way resolveModelRoute looks it up.
func (h *BaseAPIHandler) isModelRoute(model string) bool {
	if h == nil || h.Cfg == nil {
		return false
	}
	if _, ok := h.Cfg.LookupModelRoute(strings.TrimSpace(model)); ok {
		return true
	}
	_, ok := h.Cfg.LookupModelRoute(strings.TrimSpace(thinking.ParseSuffix(model).ModelName))
	return ok
}
