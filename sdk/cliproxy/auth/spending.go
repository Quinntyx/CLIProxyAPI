package auth

import (
	"context"
	"crypto/sha256"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	exec "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
)

// FundingPass keeps a mixed-key provider inside one resource class while
// the handler works through the targets of a model alias.
type FundingPass uint8

const fundingKey = "routing_funding_class"

func (p FundingPass) Apply(meta map[string]any) {
	if p != 0 {
		meta[fundingKey] = p
	}
}

const (
	subscription FundingPass = iota + 1
	bundled
	purchased
	includedOnly // Direct requests can use subscription and bundled credentials.
)

func (p FundingPass) Paid() bool { return p == purchased }

func (p FundingPass) allows(kind FundingPass) bool {
	return p == 0 || p == kind || p == includedOnly && !kind.Paid()
}

// ModelFunding checks model and tier support before cooldowns, quota, and
// previous attempts remove candidates. Exhaustion must never enable billing.
func (m *Manager) ModelFunding(providers []string, model string, opts exec.Options) []FundingPass {
	if m == nil || m.HomeEnabled() {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	_, managed := m.selector.(*PolicySelector)
	cfg := m.runtimeConfigSnapshot()
	req := requestFor(model, opts)
	reg := registry.GetGlobalRegistry()
	var passes []FundingPass
	for _, a := range m.auths {
		if a == nil || !slices.Contains(providers, canonicalSchedulingProvider(executorKeyFromAuth(a))) {
			continue
		}
		if !m.authSupportsRouteModel(reg, a, model) || !m.supportsRequest(a, req) {
			continue
		}
		kind := funding(cfg, a, managed)
		if !slices.Contains(passes, kind) {
			passes = append(passes, kind)
		}
	}
	// A configured included provider can temporarily have no registered
	// models (for example during reload). Keep that route inside its budget.
	if len(passes) == 0 && len(providers) == 1 && (req.floor == "" || req.routeTier != "") {
		for _, key := range registry.ModelRouteProviderKeys(providers[0]) {
			switch cfg.Routing.Resources[key] {
			case "subscription":
				return []FundingPass{subscription}
			case "bundled":
				return []FundingPass{bundled}
			}
		}
	}
	slices.Sort(passes)
	return passes
}

func funding(cfg *config.Config, a *Auth, managed bool) FundingPass {
	// A compatibility endpoint can have an arbitrary local name. Do not
	// let an alias or a stale resource override demote a cash account.
	endpoint, _ := url.Parse(strings.TrimSpace(a.Attributes["base_url"]))
	if strings.Contains(strings.ToLower(a.Provider), "openrouter") || (endpoint != nil && strings.HasSuffix("."+strings.TrimSuffix(strings.ToLower(endpoint.Hostname()), "."), ".openrouter.ai")) {
		return purchased
	}
	class, ok := cfg.Routing.Resources[a.ID]
	if !ok {
		class, ok = cfg.Routing.Resources[a.Provider]
	}
	if !ok && a.AuthKind() == AuthKindAPIKey {
		// Standalone SDK callers supplying their own selector own the spending
		// policy for their keys. The service never assumes API credit is free.
		if !managed {
			return bundled
		}
		return purchased
	}
	if !ok || class == "subscription" {
		return subscription
	}
	if class == "bundled" {
		return bundled
	}
	return purchased
}

func (m *Manager) subscriptionFunded(a *Auth) bool {
	return funding(m.runtimeConfig.Load().(*config.Config), a, true) == subscription
}

// Bind the request once, before any selection or retry round.
func (m *Manager) bindFunding(providers []string, model string, opts exec.Options) (exec.Options, error) {
	pass, _ := opts.Metadata[fundingKey].(FundingPass)
	if pass == 0 {
		passes := m.ModelFunding(providers, authSelectionModelFromOptions(opts, model), opts)
		if len(passes) == 0 {
			return opts, nil
		}
		pass = includedOnly
		if passes[0].Paid() {
			pass = purchased
		}
		opts.Metadata = cloneRequestMetadata(opts.Metadata)
		pass.Apply(opts.Metadata)
	}
	if pass.Paid() && m.failedTurns.contains(opts, time.Now()) {
		return opts, spendingDenied()
	}
	return opts, nil
}

func (m *Manager) rememberFailure(opts exec.Options, err error) {
	pass, _ := opts.Metadata[fundingKey].(FundingPass)
	if err != nil && pass != 0 && !pass.Paid() {
		m.failedTurns.remember(opts, time.Now())
	}
}

// Only the least expensive eligible class participates, including on rebind.
func (m *Manager) spendable(pool []*Auth, opts exec.Options) []*Auth {
	cfg := m.runtimeConfig.Load().(*config.Config)
	_, managed := m.Selector().(*PolicySelector)
	pass, _ := opts.Metadata[fundingKey].(FundingPass)
	var classes [purchased + 1][]*Auth
	for _, a := range pool {
		kind := funding(cfg, a, managed)
		if !pass.allows(kind) {
			continue
		}
		classes[kind] = append(classes[kind], a)
	}
	for _, choices := range classes {
		if len(choices) == 0 {
			continue
		}
		return choices
	}
	return nil
}

func spendingDenied() error {
	return &Error{Code: "spending_denied", Message: "automatic fallback from included capacity to a paid endpoint is disabled", HTTPStatus: 402}
}

// Guard the actual credential too, including refresh and stream retries.
func (m *Manager) checkFunding(a *Auth, opts exec.Options) error {
	pass, _ := opts.Metadata[fundingKey].(FundingPass)
	_, managed := m.Selector().(*PolicySelector)
	if !pass.allows(funding(m.runtimeConfigSnapshot(), a, managed)) {
		return spendingDenied()
	}
	return nil
}

func (m *Manager) dispatch(ctx context.Context, e ProviderExecutor, a *Auth, r exec.Request, o exec.Options) (exec.Response, error) {
	if err := m.checkFunding(a, o); err != nil {
		return exec.Response{}, err
	}
	return e.Execute(ctx, a, r, o)
}
func (m *Manager) dispatchStream(ctx context.Context, e ProviderExecutor, a *Auth, r exec.Request, o exec.Options) (*exec.StreamResult, error) {
	if err := m.checkFunding(a, o); err != nil {
		return nil, err
	}
	return e.ExecuteStream(ctx, a, r, o)
}

// A harness can retry a failed turn as a new request with a different model,
// tier or protocol. Keep only hashes, scoped to this caller and conversation.
type failedTurns struct {
	mu    sync.Mutex
	until map[[32]byte]time.Time
}

func retryKey(opts exec.Options) ([32]byte, bool) {
	scope, _ := opts.Metadata[exec.CallerScopeMetadataKey].(string)
	id, _ := opts.Metadata[exec.CanonicalSessionIDMetadataKey].(string)
	if info, ok := session.ExtractSessionInfo(opts.Headers, opts.OriginalRequest, opts.Metadata); ok {
		id = info.SessionID
	}
	// Request IDs change on a new HTTP attempt.
	if strings.HasPrefix(id, "clientreq:") || strings.HasPrefix(id, "execution:") || strings.HasPrefix(id, "lcp:") {
		id = ""
	}
	turn := ""
	turns := session.ExtractCanonicalTurns(opts.SourceFormat, opts.OriginalRequest)
	if len(turns) > 0 {
		turn = session.FastTurnFingerprint(turns[len(turns)-1])
	} else {
		turn = opts.Headers.Get("Idempotency-Key")
	}
	return sha256.Sum256([]byte(scope + "\x00" + id + "\x00" + turn)), id != "" || turn != ""
}

func (f *failedTurns) remember(opts exec.Options, now time.Time) {
	key, ok := retryKey(opts)
	if !ok {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.until == nil {
		f.until = make(map[[32]byte]time.Time)
	}
	if len(f.until) >= 4096 {
		var oldest [32]byte
		var first time.Time
		for k, t := range f.until {
			if !t.After(now) {
				delete(f.until, k)
			} else if first.IsZero() || t.Before(first) {
				oldest, first = k, t
			}
		}
		if len(f.until) >= 4096 {
			delete(f.until, oldest)
		}
	}
	f.until[key] = now.Add(2 * time.Minute)
}

func (f *failedTurns) contains(opts exec.Options, now time.Time) bool {
	key, ok := retryKey(opts)
	if !ok {
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return now.Before(f.until[key])
}
