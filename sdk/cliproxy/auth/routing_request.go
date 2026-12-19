package auth

import (
	"maps"
	"slices"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/servicetier"
	exec "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// routingRequest is independent of the provider payload. The original bytes
// stay with the translator, even when different attempts take different tiers.
type routingRequest struct {
	model     string
	floor     string
	routeTier string
}

func requestFor(model string, opts exec.Options) routingRequest {
	tier, _ := opts.Metadata[exec.SpeedTierMetadataKey].(string)
	if tier == "" {
		return routingRequest{model: model}
	}
	params, _ := opts.Metadata[exec.ModelRouteParamsMetadataKey].(map[string]any)
	routeTier, _ := params["service_tier"].(string)
	return routingRequest{model: model, floor: tier, routeTier: servicetier.FromServiceTier(routeTier)}
}

func allowedModels(a *Auth, opts exec.Options, models []string) []string {
	if requestFor("", opts).floor == "" {
		return models
	}
	return slices.DeleteFunc(slices.Clone(models), func(model string) bool { return !requestFor(model, opts).supports(a) })
}

func (r routingRequest) supports(a *Auth) bool {
	if r.floor == "" {
		return true
	}
	model := canonicalModelKey(r.model)
	_, tier := servicetier.SplitModel(model)
	// A free request must resolve to a free upstream ID, even inside a model pool.
	if r.floor == servicetier.Free {
		return tier == servicetier.Free
	}
	if r.floor == servicetier.Normal {
		return (tier == "" || tier == servicetier.Normal) && (r.routeTier == "" || r.routeTier == servicetier.Normal)
	}
	// A client's tier field alone cannot establish upstream support.
	if r.routeTier != "" && isConfiguredOpenAICompatAuth(a) {
		return r.routeTier == r.floor || r.routeTier == servicetier.Ultrafast
	}
	if tier != "" {
		return tier == r.floor || tier == servicetier.Ultrafast
	}
	switch a.Provider {
	case "codex":
		return registry.GetGlobalRegistry().ClientSupportsCodexTier(a.ID, model, r.floor)
	case "claude":
		return r.floor == servicetier.Fast && registry.ClaudeSupportsFastMode(model)
	case "openai-compatible-opencode-go":
		// OpenCode Go selects Fast by upstream model ID.
		return r.floor == servicetier.Fast && model == "deepseek-v4.1-flash-fast"
	}
	return false
}

func (m *Manager) supportsRequest(a *Auth, r routingRequest) bool {
	if r.floor == "" {
		return true
	}
	// Do not advance the round-robin cursor while probing a model pool.
	r.model = m.selectionModelForAuth(a, r.model)
	if pool := m.resolveOpenAICompatUpstreamModelPool(a, r.model); len(pool) > 0 {
		for _, model := range pool {
			r.model = model
			if r.supports(a) {
				return true
			}
		}
		return false
	}
	r.model = m.applyAPIKeyModelAlias(a, r.model)
	return r.supports(a)
}

// Only upgrade when both windows have headroom. A nearly expired week
// does not make a scarce five-hour allowance disposable (or vice versa).
func upgradeChance(a *Auth, now time.Time) float64 {
	if a.Provider != "codex" || a.AuthKind() != AuthKindOAuth || hasBurnCaps(a) || now.Sub(a.Quota.ObservedAt) > 5*time.Minute || a.Quota.ObservedAt.After(now) {
		return 0
	}
	windows, _ := observedQuotaWindows(a, a.Provider, now)
	var short, week float64
	for _, w := range windows {
		surplus := 1 - w.used - w.reset.Sub(now).Seconds()/w.period.Seconds()
		if w.period == 5*time.Hour {
			short = surplus
		} else if w.period == 7*24*time.Hour {
			week = surplus
		}
	}
	return min(.8, max(0, min(short, week)-.1))
}

func (l *dispatchLease) options(opts exec.Options, a *Auth, model string) exec.Options {
	if !l.upgrade || a.Provider != "codex" || !registry.GetGlobalRegistry().ClientSupportsCodexTier(a.ID, canonicalModelKey(model), servicetier.Fast) {
		return opts
	}
	if tier, _ := opts.Metadata[exec.ServiceTierMetadataKey].(string); tier != "" && tier != "auto" && tier != "default" {
		return opts
	}
	if requestFor(model, opts).floor != "" {
		return opts
	}
	opts.Metadata = maps.Clone(opts.Metadata)
	opts.EnsureMetadata()
	opts.Metadata[exec.SpeedTierMetadataKey] = servicetier.Fast
	return opts
}
