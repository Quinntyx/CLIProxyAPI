package cliproxy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/servicetier"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/proxyutil"
	log "github.com/sirupsen/logrus"
)

const codexModelsEndpoint = "https://chatgpt.com/backend-api/codex/models"

type codexSnapshot struct {
	account string
	models  []*registry.ModelInfo
}

func (s *Service) startAccountDiscovery(ctx context.Context, endpoint string) <-chan struct{} {
	done := make(chan struct{})
	if !registry.RemoteDiscoveryEnabled() {
		log.Info("Codex account discovery disabled by local-model mode")
		close(done)
		return done
	}
	go func() { defer close(done); s.runCodexDiscovery(ctx, endpoint) }()
	return done
}

// One in-flight read per account, so a slow upstream cannot stall discovery
// for other accounts. Reconcile periodically to pick up late logins as well.
func (s *Service) runCodexDiscovery(ctx context.Context, endpoint string) {
	var inFlight sync.WaitGroup
	defer inFlight.Wait()
	log.Info("Codex account discovery started")
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	type result struct {
		id  string
		err error
	}
	done := make(chan result)
	next := map[string]time.Time{}
	for {
		now := time.Now()
		for _, a := range s.coreManager.List() {
			if a.Disabled || a.Provider != "codex" || a.AuthKind() != coreauth.AuthKindOAuth || a.Attributes["base_url"] != "" {
				continue
			}
			if due, ok := next[a.ID]; ok && (due.IsZero() || now.Before(due)) {
				continue
			}
			next[a.ID] = time.Time{}
			inFlight.Go(func() {
				err := s.refreshCodex(ctx, a, endpoint)
				select {
				case done <- result{a.ID, err}:
				case <-ctx.Done():
				}
			})
		}
	wait:
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				break wait
			case r := <-done:
				if r.err != nil {
					log.WithError(r.err).Warn("Codex discovery failed; retaining previous catalog and retrying next minute")
					delete(next, r.id)
				} else {
					next[r.id] = time.Now().Add(registry.ModelsRefreshInterval)
				}
			}
		}
	}
}

func (s *Service) refreshCodex(ctx context.Context, a *coreauth.Auth, endpoint string) error {
	token, _ := a.Metadata["access_token"].(string)
	account, _ := a.Metadata["account_id"].(string)
	if token == "" {
		return fmt.Errorf("missing Codex access token")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"?client_version=0.159.0", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Originator", "codex_cli_rs")
	req.Header.Set("User-Agent", "codex_cli_rs/0.159.0")
	if account != "" {
		req.Header.Set("Chatgpt-Account-Id", account)
	}
	proxy := a.ProxyURL
	if proxy == "" {
		s.cfgMu.RLock()
		proxy = s.cfg.ProxyURL
		s.cfgMu.RUnlock()
	}
	tr, _, errProxy := proxyutil.BuildHTTPTransport(proxy)
	if errProxy != nil {
		return fmt.Errorf("invalid discovery proxy")
	}
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if tr != nil {
		client.Transport = tr
		defer tr.CloseIdleConnections()
	}
	resp, errDo := client.Do(req)
	if errDo != nil {
		return fmt.Errorf("Codex catalog request failed")
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Debug("Codex discovery response close failed")
		}
	}()
	if resp.StatusCode != 200 {
		return fmt.Errorf("Codex catalog HTTP %d", resp.StatusCode)
	}
	const limit = 8 << 20
	data, errRead := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if errRead != nil || len(data) > limit {
		return fmt.Errorf("invalid Codex catalog body")
	}
	models := parseDiscoveredCodex(data)
	if len(models) == 0 {
		return fmt.Errorf("no usable Codex models")
	}
	latest, ok := s.coreManager.GetByID(a.ID)
	if !ok {
		return fmt.Errorf("Codex credential removed")
	}
	latestAccount, _ := latest.Metadata["account_id"].(string)
	if ctx.Err() != nil || latest.Disabled || latest.Provider != "codex" || latest.Metadata["access_token"] != token || latestAccount != account {
		return fmt.Errorf("stale Codex discovery")
	}
	snapshot := codexSnapshot{account, models}
	if old, ok := s.codexCatalogs.Load(a.ID); ok && reflect.DeepEqual(old, snapshot) {
		return nil
	}
	s.codexCatalogs.Store(a.ID, snapshot)
	if !s.refreshModelRegistrationForAuthWithContext(ctx, latest, nil) {
		s.codexCatalogs.Delete(a.ID)
		return fmt.Errorf("Codex model registration interrupted")
	}
	log.WithField("models", len(models)).Info("refreshed Codex account models")
	return nil
}

func parseDiscoveredCodex(data []byte) []*registry.ModelInfo {
	var catalog struct {
		Models []struct {
			Slug        string
			Visibility  string
			DisplayName string                    `json:"display_name"`
			Context     int                       `json:"context_window"`
			Tiers       []struct{ ID string }     `json:"service_tiers"`
			Reasoning   []struct{ Effort string } `json:"supported_reasoning_levels"`
		}
	}
	if json.Unmarshal(data, &catalog) != nil {
		return nil
	}
	var models []*registry.ModelInfo
	seen := map[string]bool{}
	for _, item := range catalog.Models {
		id := strings.TrimSpace(item.Slug)
		if item.Visibility != "list" || id == "" || seen[id] || strings.ContainsAny(id, "/:() \t\r\n") {
			continue
		}
		seen[id] = true
		info := &registry.ModelInfo{ID: id, Type: "codex", OwnedBy: "openai", Object: "model", DisplayName: item.DisplayName, ContextLength: item.Context}
		for _, level := range item.Reasoning {
			if level.Effort != "" {
				if info.Thinking == nil {
					info.Thinking = &registry.ThinkingSupport{}
				}
				info.Thinking.Levels = append(info.Thinking.Levels, level.Effort)
			}
		}
		info.CodexTiers.Known = item.Tiers != nil
		for _, tier := range item.Tiers {
			switch servicetier.FromServiceTier(tier.ID) {
			case servicetier.Fast:
				info.CodexTiers.Fast = true
			case servicetier.Ultrafast:
				info.CodexTiers.Ultrafast = true
			}
		}
		models = append(models, info)
	}
	return models
}

// Preserve curated model metadata. Discovery adds slugs and provides the
// account's tier capabilities before normal exclusions, aliases and prefixes.
func (s *Service) withCodexDiscovery(a *coreauth.Auth, models []*registry.ModelInfo) []*registry.ModelInfo {
	value, ok := s.codexCatalogs.Load(a.ID)
	if !ok {
		return models
	}
	snapshot := value.(codexSnapshot)
	account, _ := a.Metadata["account_id"].(string)
	if snapshot.account != account {
		return models
	}
	index := map[string]int{}
	for i, m := range models {
		index[m.ID] = i
	}
	for _, m := range snapshot.models {
		copyModel := *m
		if i, ok := index[m.ID]; ok {
			copyModel = *models[i]
			copyModel.CodexTiers = m.CodexTiers
			models[i] = &copyModel
		} else {
			models = append(models, &copyModel)
		}
	}
	return models
}
