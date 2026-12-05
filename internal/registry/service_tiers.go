package registry

import (
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/servicetier"
)

// claudeFastModeModels are the Claude models Claude Code 2.1.333 prices for
// fast mode (speed "fast"); other Claude models reject the field.
var claudeFastModeModels = map[string]struct{}{
	"claude-opus-4-6":  {},
	"claude-opus-4-7":  {},
	"claude-opus-4-8":  {},
	"claude-opus-5":    {},
	"claude-opus-5-5":  {},
	"claude-fable-5-2": {},
}

// codexServiceTiers caches the Codex client catalog's service tiers per slug
// for one catalog revision.
var codexServiceTiers struct {
	mu       sync.Mutex
	loaded   bool
	revision uint64
	bySlug   map[string][]any
}

// serviceTierEntry renders one tier in the catalog wire shape
// {"id", "name", "description"?}.
func serviceTierEntry(id, name, description string) map[string]any {
	entry := map[string]any{"id": id, "name": name}
	if description != "" {
		entry["description"] = description
	}
	return entry
}

// modelServiceTiers returns the speed tiers a registered model's upstream
// offers. Tiers are listed only when every provider serving the model honours
// them, so a request that lands on any of its credentials gets the tier.
func modelServiceTiers(modelID string, registration *ModelRegistration) []any {
	if registration == nil || registration.Info == nil {
		return nil
	}
	canonical := strings.TrimSpace(registration.Info.MetadataModelID)
	if canonical == "" {
		canonical = modelID
	}
	switch soleProvider(registration) {
	case "codex":
		return codexClientServiceTiers(canonical)
	case "claude":
		if ClaudeSupportsFastMode(canonical) {
			return []any{serviceTierEntry(servicetier.Fast, speedTierNames[servicetier.Fast], "")}
		}
	}
	return nil
}

// ModelOffersSpeedTiers reports whether a registered model lists any service tier.
func (r *ModelRegistry) ModelOffersSpeedTiers(modelID string) bool {
	r.mutex.RLock()
	defer r.mutex.RUnlock()
	return len(modelServiceTiers(modelID, r.models[modelID])) > 0
}

// ClaudeSupportsFastMode reports whether a Claude model accepts speed "fast".
func ClaudeSupportsFastMode(model string) bool {
	_, ok := claudeFastModeModels[strings.TrimSpace(model)]
	return ok
}

// CodexServiceTier returns the Codex service_tier value for a canonical tier:
// "ultrafast" where the Codex catalog lists it for the model, otherwise "priority".
func CodexServiceTier(model, tier string) string {
	if tier == servicetier.Ultrafast {
		for _, entry := range codexClientServiceTiers(strings.TrimSpace(model)) {
			if entryMap, _ := entry.(map[string]any); entryMap["id"] == servicetier.Ultrafast {
				return servicetier.Ultrafast
			}
		}
	}
	return "priority"
}

// soleProvider returns the only provider with active clients for a model, or "".
func soleProvider(registration *ModelRegistration) string {
	provider := ""
	for key, count := range registration.Providers {
		if count <= 0 {
			continue
		}
		if provider != "" {
			return ""
		}
		provider = key
	}
	return provider
}

// codexClientServiceTiers returns the service tiers the Codex client catalog
// lists for a slug. The catalog is the upstream's own statement of which
// tiers (priority, and ultrafast where offered) each model supports.
func codexClientServiceTiers(slug string) []any {
	revision := GetCodexClientModelsRevision()
	codexServiceTiers.mu.Lock()
	defer codexServiceTiers.mu.Unlock()
	if !codexServiceTiers.loaded || codexServiceTiers.revision != revision {
		data, snapshotRevision := GetCodexClientModelsSnapshot()
		codexServiceTiers.bySlug = parseCodexServiceTiers(data)
		codexServiceTiers.revision = snapshotRevision
		codexServiceTiers.loaded = true
	}
	tiers := codexServiceTiers.bySlug[slug]
	if len(tiers) == 0 {
		return nil
	}
	return cloneModelMapValue(tiers).([]any)
}

func parseCodexServiceTiers(data []byte) map[string][]any {
	var payload struct {
		Models []struct {
			Slug         string `json:"slug"`
			ServiceTiers []struct {
				ID          string `json:"id"`
				Name        string `json:"name"`
				Description string `json:"description"`
			} `json:"service_tiers"`
		} `json:"models"`
	}
	if errUnmarshal := json.Unmarshal(data, &payload); errUnmarshal != nil {
		return nil
	}
	bySlug := make(map[string][]any, len(payload.Models))
	for _, model := range payload.Models {
		slug := strings.TrimSpace(model.Slug)
		for _, tier := range model.ServiceTiers {
			id := strings.TrimSpace(tier.ID)
			if slug == "" || id == "" {
				continue
			}
			name := strings.TrimSpace(tier.Name)
			if name == "" {
				name = id
			}
			bySlug[slug] = append(bySlug[slug], serviceTierEntry(id, name, strings.TrimSpace(tier.Description)))
		}
	}
	return bySlug
}

// speedTierNames are the catalog display names of the canonical tiers.
var speedTierNames = map[string]string{servicetier.Fast: "Fast", servicetier.Ultrafast: "Ultrafast"}

// routeSpeedTiersLocked pairs "<alias>:<tier>" routes with their "<alias>"
// route. A paired tier alias is hidden from catalogs while its base alias is
// listed, and the base alias lists the tier while the tier route has an
// available target. Both stay routable.
func (r *ModelRegistry) routeSpeedTiersLocked(now time.Time) (map[string][]any, map[string]struct{}) {
	routes := make(map[string]ModelRoute, len(r.modelRoutes))
	for _, route := range r.modelRoutes {
		routes[route.Alias] = route
	}
	var tiers map[string][]any
	var hidden map[string]struct{}
	for _, route := range r.modelRoutes {
		if r.routeModelInfoLocked(route, now) == nil {
			continue
		}
		for _, tier := range servicetier.Tiers {
			tierRoute, paired := routes[servicetier.TierModel(route.Alias, tier)]
			if !paired {
				continue
			}
			if hidden == nil {
				hidden = make(map[string]struct{})
			}
			hidden[tierRoute.Alias] = struct{}{}
			if r.routeModelInfoLocked(tierRoute, now) == nil {
				continue
			}
			if tiers == nil {
				tiers = make(map[string][]any)
			}
			tiers[route.Alias] = append(tiers[route.Alias], serviceTierEntry(tier, speedTierNames[tier], ""))
		}
	}
	return tiers, hidden
}
