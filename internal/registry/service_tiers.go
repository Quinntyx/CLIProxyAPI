package registry

import (
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/servicetier"
)

// claudeFastModeModels are the Claude models Anthropic documents as accepting
// speed "fast" (platform.claude.com/docs/en/build-with-claude/fast-mode).
// Others reject the field, or, like claude-opus-4-6, run at standard speed.
var claudeFastModeModels = map[string]struct{}{
	"claude-fable-5-2":  {},
	"claude-mythos-5-2": {},
	"claude-opus-5":     {},
	"claude-opus-5-5":   {},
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

// Account discovery is asynchronous. Advertise the union for a single
// provider, then enforce the requested tier against each account at dispatch.
func (r *ModelRegistry) modelServiceTiersLocked(modelID string, registration *ModelRegistration) []any {
	if registration == nil || registration.Info == nil {
		return nil
	}
	canonical := strings.TrimSpace(registration.Info.MetadataModelID)
	if canonical == "" {
		canonical = modelID
	}
	switch soleProvider(registration) {
	case "codex":
		var fast, ultra, useCatalog bool
		for id, models := range r.clientModelInfos {
			info := models[modelID]
			if info == nil || r.clientProviders[id] != "codex" {
				continue
			}
			if reason, suspended := registration.SuspendedClients[id]; suspended && !strings.EqualFold(reason, "quota") {
				continue
			}
			caps := info.CodexTiers
			if !caps.Known {
				useCatalog = true
				continue
			}
			fast = fast || caps.Fast
			ultra = ultra || caps.Ultrafast
		}
		var entries []any
		if useCatalog {
			entries = codexClientServiceTiers(canonical)
		}
		if fast && !catalogHasTier(entries, servicetier.Fast) {
			entries = append([]any{serviceTierEntry("priority", "Fast", "")}, entries...)
		}
		if ultra && !catalogHasTier(entries, servicetier.Ultrafast) {
			entries = append(entries, serviceTierEntry("ultrafast", "Ultrafast", ""))
		}
		return entries
	case "claude":
		if ClaudeSupportsFastMode(canonical) {
			return []any{serviceTierEntry(servicetier.Fast, speedTierNames[servicetier.Fast], "")}
		}
	}
	return nil
}

// ClaudeSupportsFastMode reports whether a Claude model accepts speed "fast".
func ClaudeSupportsFastMode(model string) bool {
	_, ok := claudeFastModeModels[strings.TrimSpace(model)]
	return ok
}

// CodexTiers distinguishes absent account data from a standard-only model.
type CodexTiers struct{ Known, Fast, Ultrafast bool }

func (t CodexTiers) supports(tier string) bool {
	return tier == servicetier.Fast && t.Fast || tier == servicetier.Ultrafast && t.Ultrafast
}

// ClientSupportsCodexTier prefers model discovery over the shared catalog.
func (r *ModelRegistry) ClientSupportsCodexTier(client, model, tier string) bool {
	r.mutex.RLock()
	info := r.clientModelInfos[client][model]
	if info != nil && info.CodexTiers.Known {
		ok := info.CodexTiers.supports(tier)
		r.mutex.RUnlock()
		return ok
	}
	r.mutex.RUnlock()
	return CodexSupportsTier(model, tier)
}

// CodexSupportsTier tests the catalog before translating to a wire value.
func CodexSupportsTier(model, tier string) bool {
	return catalogHasTier(codexClientServiceTiers(strings.TrimSpace(model)), tier)
}

func catalogHasTier(entries []any, tier string) bool {
	for _, entry := range entries {
		value, _ := entry.(map[string]any)
		id, _ := value["id"].(string)
		if servicetier.FromServiceTier(id) == tier {
			return true
		}
	}
	return false
}

// CodexServiceTier serializes an already validated tier. An account can
// advertise a capability before the shared catalog knows about it.
func CodexServiceTier(_ string, tier string) string {
	if tier == servicetier.Ultrafast {
		return tier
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
var speedTierNames = map[string]string{servicetier.Free: "Free", servicetier.Normal: "Normal", servicetier.Fast: "Fast", servicetier.Ultrafast: "Ultrafast"}

// routeSpeedTiersLocked pairs "<alias>:<tier>" routes with their "<alias>"
// route. A paired tier alias is hidden from catalogs, and the base alias lists
// the tier while the tier route has an available target. Both stay routable.
func (r *ModelRegistry) routeSpeedTiersLocked(now time.Time) (map[string][]any, map[string]struct{}) {
	routes := make(map[string]ModelRoute, len(r.modelRoutes))
	for _, route := range r.modelRoutes {
		routes[route.Alias] = route
	}
	var tiers map[string][]any
	var hidden map[string]struct{}
	for _, route := range r.modelRoutes {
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
