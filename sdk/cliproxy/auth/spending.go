package auth

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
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

// RouteFunding returns each provider's distinct classes in spending order.
// The handler retains configured target order for ties. A pass only narrows
// the pool: selection and dispatch must still authorize the actual key.
func (m *Manager) RouteFunding() map[string][]FundingPass {
	if m == nil {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if _, managed := m.selector.(*PolicySelector); !managed {
		return nil
	}
	cfg := m.runtimeConfig.Load().(*config.Config)
	out := make(map[string][]FundingPass)
	for _, a := range m.auths {
		if a.Disabled {
			continue
		}
		key := executorKeyFromAuth(a)
		kind := funding(cfg, a, true)
		if !slices.Contains(out[key], kind) {
			out[key] = append(out[key], kind)
		}
	}
	return out
}

const (
	subscription FundingPass = iota + 1
	bundled
	purchased
)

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

func bridge(cfg *config.Config, opts exec.Options) *config.BridgeGrant {
	if len(cfg.Routing.Bridges) == 0 || !filepath.IsAbs(cfg.AuthDir) {
		return nil
	}
	identity, ok := session.ExtractSessionInfo(opts.Headers, opts.OriginalRequest, opts.Metadata)
	if !ok || identity.SessionID == "" || identity.ClientType == "lcp" || identity.IsFork || identity.ParentSessionID != "" {
		return nil
	}
	for i := range cfg.Routing.Bridges {
		g := &cfg.Routing.Bridges[i]
		if g.Session == session.BoundSessionIdentity(identity.SessionID) && g.ID != "" && g.Attempts > 0 && g.Attempts <= 100 && time.Now().Before(g.Expires) {
			return g
		}
	}
	return nil
}

// Only the least expensive eligible class participates, including on rebind.
func (m *Manager) spendable(pool []*Auth, opts exec.Options) []*Auth {
	cfg := m.runtimeConfig.Load().(*config.Config)
	_, managed := m.Selector().(*PolicySelector)
	pass, _ := opts.Metadata[fundingKey].(FundingPass)
	var classes [purchased + 1][]*Auth
	for _, a := range pool {
		kind := funding(cfg, a, managed)
		if pass != 0 && kind != pass {
			continue
		}
		classes[kind] = append(classes[kind], a)
	}
	for kind, choices := range classes {
		if len(choices) == 0 {
			continue
		}
		if FundingPass(kind) == purchased && bridge(cfg, opts) == nil {
			return nil
		}
		return choices
	}
	return nil
}

func spendingDenied() error {
	return &Error{Code: "spending_denied", Message: "paid route requires an unexpired session grant with remaining attempts", HTTPStatus: 402}
}

// Charge before each executor attempt, even on retries. Slot creation is
// exclusive across processes sharing the auth directory. Never refund an
// ambiguous failure: the provider may already have accepted the request.
func (m *Manager) reserveAttempt(ctx context.Context, a *Auth, opts exec.Options) error {
	cfg := m.runtimeConfig.Load().(*config.Config)
	_, managed := m.Selector().(*PolicySelector)
	kind := funding(cfg, a, managed)
	if pass, _ := opts.Metadata[fundingKey].(FundingPass); pass != 0 && pass != kind {
		return spendingDenied()
	}
	if kind != purchased {
		return nil
	}
	// A duplex executor could accept multiple turns after one dispatch.
	if exec.WebsocketInputFromContext(ctx) != nil {
		return spendingDenied()
	}
	g := bridge(cfg, opts)
	if g == nil {
		return spendingDenied()
	}
	dir := filepath.Join(cfg.AuthDir, ".bridges", fmt.Sprintf("%x", sha256.Sum256([]byte(g.ID))))
	if err := os.MkdirAll(dir, 0700); err != nil {
		return spendingDenied()
	}
	for i := range g.Attempts {
		err := os.Mkdir(filepath.Join(dir, fmt.Sprint(i)), 0700)
		if err == nil {
			return nil
		}
		if !errors.Is(err, os.ErrExist) {
			break
		}
	}
	return spendingDenied()
}

func (m *Manager) dispatch(ctx context.Context, e ProviderExecutor, a *Auth, r exec.Request, o exec.Options) (exec.Response, error) {
	if err := m.reserveAttempt(ctx, a, o); err != nil {
		return exec.Response{}, err
	}
	return e.Execute(ctx, a, r, o)
}
func (m *Manager) dispatchStream(ctx context.Context, e ProviderExecutor, a *Auth, r exec.Request, o exec.Options) (*exec.StreamResult, error) {
	if err := m.reserveAttempt(ctx, a, o); err != nil {
		return nil, err
	}
	return e.ExecuteStream(ctx, a, r, o)
}
