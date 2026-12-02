package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"
)

const (
	// claudeUsageCacheTTL bounds how often one credential's usage is fetched,
	// however many callers (poller, management UI) ask for it.
	claudeUsageCacheTTL = 20 * time.Second
	// claudeUsagePollInterval is how often credentials in a cooldown are rechecked.
	claudeUsagePollInterval = time.Minute
	// claudeUsageUserAgent matches the Claude Code fingerprint used for requests;
	// the OAuth usage endpoint can reject requests without a Claude Code user agent.
	claudeUsageUserAgent = "claude-cli/2.1.280 (external, cli)"
)

// claudeUsageURL is a variable so tests can point it at a local server.
var claudeUsageURL = "https://api.anthropic.com/api/oauth/usage"

// ErrClaudeUsageUnsupported reports a Claude credential without an OAuth access
// token, such as an API key, which has no subscription usage to read.
var ErrClaudeUsageUnsupported = errors.New("credential has no Claude OAuth access token")

// ClaudeUsageWindow is one Claude subscription allowance.
type ClaudeUsageWindow struct {
	// ID is "five-hour", "weekly", or "weekly-<model slug>" for a model-scoped weekly limit.
	ID string
	// Label is a short display name.
	Label string
	// UsedPercent is the consumed share in percentage points (0-100).
	UsedPercent float64
	// ResetsAt is when the window resets; zero when Anthropic did not report it.
	ResetsAt time.Time
}

// ClaudeUsage is one read of Anthropic's OAuth usage endpoint for a credential.
type ClaudeUsage struct {
	CheckedAt time.Time
	Windows   []ClaudeUsageWindow
}

type claudeUsageCache struct {
	mu      sync.Mutex
	entries map[string]*claudeUsageEntry
}

type claudeUsageEntry struct {
	// mu serializes fetches for one credential so concurrent callers share a result.
	mu        sync.Mutex
	usage     ClaudeUsage
	err       error
	fetchedAt time.Time
}

func (c *claudeUsageCache) entry(authID string) *claudeUsageEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[string]*claudeUsageEntry)
	}
	e := c.entries[authID]
	if e == nil {
		e = &claudeUsageEntry{}
		c.entries[authID] = e
	}
	return e
}

// ClaudeUsage returns a Claude credential's subscription usage, fetching it from
// Anthropic when the cached read is older than claudeUsageCacheTTL. Every fresh
// read also lifts a 429 cooldown that the read shows is stale.
func (m *Manager) ClaudeUsage(ctx context.Context, authID string) (ClaudeUsage, error) {
	if m == nil {
		return ClaudeUsage{}, errors.New("auth manager unavailable")
	}
	e := m.claudeUsage.entry(authID)
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.fetchedAt.IsZero() && time.Since(e.fetchedAt) < claudeUsageCacheTTL {
		return e.usage, e.err
	}
	a, ok := m.GetByID(authID)
	if !ok || a == nil || !strings.EqualFold(a.Provider, "claude") {
		return ClaudeUsage{}, fmt.Errorf("claude credential %q not found", authID)
	}
	startedAt := time.Now()
	usage, err := fetchClaudeUsage(ctx, a)
	if err != nil && ctx.Err() != nil {
		// A canceled caller says nothing about the upstream; don't cache it.
		return ClaudeUsage{}, err
	}
	e.usage, e.err, e.fetchedAt = usage, err, time.Now()
	if err == nil {
		m.reconcileClaudeUsage(ctx, authID, usage, startedAt)
	}
	return usage, err
}

// StartClaudeUsagePoller rechecks Claude credentials that are in a cooldown once
// a minute, so a 429 cooldown is lifted soon after Anthropic refills the quota
// instead of when the proxy's own timer runs out.
func StartClaudeUsagePoller(ctx context.Context, m *Manager) func() {
	if m == nil {
		return func() {}
	}
	pollCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(claudeUsagePollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-pollCtx.Done():
				return
			case <-ticker.C:
				m.pollCooledClaudeUsage(pollCtx)
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

func (m *Manager) pollCooledClaudeUsage(ctx context.Context) {
	now := time.Now()
	for _, a := range m.List() {
		if ctx.Err() != nil {
			return
		}
		if a == nil || a.Disabled || !strings.EqualFold(a.Provider, "claude") || claudeOAuthToken(a) == "" || !hasActiveCooldown(a, now) {
			continue
		}
		if _, err := m.ClaudeUsage(ctx, a.ID); err != nil {
			log.WithField("auth_id", a.ID).WithError(err).Debug("claude usage poll unavailable")
		}
	}
}

func hasActiveCooldown(a *Auth, now time.Time) bool {
	if cooldownActive(a.NextRetryAfter, a.Quota, now) {
		return true
	}
	for _, s := range a.ModelStates {
		if s != nil && cooldownActive(s.NextRetryAfter, s.Quota, now) {
			return true
		}
	}
	return false
}

func cooldownActive(nextRetryAfter time.Time, q QuotaState, now time.Time) bool {
	return nextRetryAfter.After(now) || q.NextRecoverAt.After(now)
}

// reconcileClaudeUsage lifts the credential's cooldown when every reported usage
// window has headroom and every active cooldown came from a 429 recorded before
// the usage read started. It is deliberately coarse: a wrong guess costs one
// request that gets a fresh 429 and a fresh cooldown.
func (m *Manager) reconcileClaudeUsage(ctx context.Context, authID string, usage ClaudeUsage, startedAt time.Time) {
	if len(usage.Windows) == 0 {
		return
	}
	for _, w := range usage.Windows {
		if w.UsedPercent >= 100 {
			return
		}
	}
	now := time.Now()
	is429 := func(e *Error) bool { return e != nil && e.HTTPStatus == http.StatusTooManyRequests }
	lifted, _, err := m.resetQuotaGuarded(ctx, authID, func(current *Auth) bool {
		if current.Disabled || current.Status == StatusDisabled || hasUnauthorizedAuthFailure(current) {
			return false
		}
		if current.LastError != nil && !is429(current.LastError) {
			return false
		}
		stale := false
		for _, s := range current.ModelStates {
			if s == nil {
				continue
			}
			if s.Status == StatusDisabled || (s.LastError != nil && !is429(s.LastError)) {
				return false
			}
			if !cooldownActive(s.NextRetryAfter, s.Quota, now) {
				continue
			}
			if !is429(s.LastError) || !s.UpdatedAt.Before(startedAt) {
				return false
			}
			stale = true
		}
		if cooldownActive(current.NextRetryAfter, current.Quota, now) {
			// Without model states the credential-level cooldown must itself be a 429.
			if len(current.ModelStates) == 0 && !is429(current.LastError) {
				return false
			}
			if !current.UpdatedAt.Before(startedAt) {
				return false
			}
			stale = true
		}
		return stale
	})
	if err != nil {
		log.WithField("auth_id", authID).WithError(err).Warn("failed to persist lifted claude cooldown")
		return
	}
	if lifted != nil {
		log.WithField("auth_id", authID).Info("claude usage shows headroom; lifted stale 429 cooldown")
	}
}

func claudeOAuthToken(a *Auth) string {
	if a == nil {
		return ""
	}
	if a.Attributes != nil && strings.TrimSpace(a.Attributes["api_key"]) != "" {
		return ""
	}
	token, _ := a.Metadata["access_token"].(string)
	return strings.TrimSpace(token)
}

// fetchClaudeUsage reads Anthropic's OAuth usage endpoint with the credential's
// current token. Tokens and response bodies are never logged.
func fetchClaudeUsage(ctx context.Context, a *Auth) (ClaudeUsage, error) {
	token := claudeOAuthToken(a)
	if token == "" {
		return ClaudeUsage{}, ErrClaudeUsageUnsupported
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if a.ProxyURL != "" {
		proxy, err := url.Parse(a.ProxyURL)
		if err != nil {
			return ClaudeUsage{}, fmt.Errorf("parse credential proxy URL: %w", err)
		}
		transport.Proxy = http.ProxyURL(proxy)
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, claudeUsageURL, nil)
	if err != nil {
		return ClaudeUsage{}, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Anthropic-Beta", "oauth-2025-04-20")
	req.Header.Set("User-Agent", claudeUsageUserAgent)
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return ClaudeUsage{}, err
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.WithError(errClose).Debug("close claude usage response")
		}
	}()
	if resp.StatusCode != http.StatusOK {
		return ClaudeUsage{}, fmt.Errorf("claude usage endpoint returned HTTP %d", resp.StatusCode)
	}
	return decodeClaudeUsage(io.LimitReader(resp.Body, 1<<20), time.Now())
}

type claudeUsageWindowPayload struct {
	Utilization *float64 `json:"utilization"`
	ResetsAt    *string  `json:"resets_at"`
}

func decodeClaudeUsage(r io.Reader, checkedAt time.Time) (ClaudeUsage, error) {
	var payload struct {
		FiveHour *claudeUsageWindowPayload `json:"five_hour"`
		SevenDay *claudeUsageWindowPayload `json:"seven_day"`
		Limits   []struct {
			Kind     string   `json:"kind"`
			Percent  *float64 `json:"percent"`
			ResetsAt *string  `json:"resets_at"`
			Scope    *struct {
				Model *struct {
					DisplayName string `json:"display_name"`
				} `json:"model"`
			} `json:"scope"`
		} `json:"limits"`
	}
	if err := json.NewDecoder(r).Decode(&payload); err != nil {
		return ClaudeUsage{}, fmt.Errorf("decode claude usage: %w", err)
	}
	usage := ClaudeUsage{CheckedAt: checkedAt}
	add := func(id, label string, used *float64, resetsAt *string) {
		if used == nil || *used < 0 || *used != *used {
			return
		}
		w := ClaudeUsageWindow{ID: id, Label: label, UsedPercent: *used}
		if resetsAt != nil {
			if t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(*resetsAt)); err == nil {
				w.ResetsAt = t
			}
		}
		usage.Windows = append(usage.Windows, w)
	}
	if payload.FiveHour != nil {
		add("five-hour", "5-hour", payload.FiveHour.Utilization, payload.FiveHour.ResetsAt)
	}
	if payload.SevenDay != nil {
		add("weekly", "Weekly", payload.SevenDay.Utilization, payload.SevenDay.ResetsAt)
	}
	for _, limit := range payload.Limits {
		if limit.Kind != "weekly_scoped" || limit.Scope == nil || limit.Scope.Model == nil {
			continue
		}
		name := strings.TrimSpace(limit.Scope.Model.DisplayName)
		slug := claudeUsageSlug(name)
		if slug == "" {
			continue
		}
		add("weekly-"+slug, "Weekly · "+name, limit.Percent, limit.ResetsAt)
	}
	return usage, nil
}

func claudeUsageSlug(name string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(name) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			dash = false
		} else if !dash && b.Len() > 0 {
			b.WriteByte('-')
			dash = true
		}
	}
	return strings.TrimSuffix(b.String(), "-")
}
