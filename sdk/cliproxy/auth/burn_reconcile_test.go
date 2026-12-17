package auth

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	exec "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestResetQuotaRefreshesRoutingBeforeFirstRetry(t *testing.T) {
	for _, tc := range []struct {
		name       string
		used       float64
		pollErr    error
		capPercent int
		wantReady  bool
	}{
		{name: "refill", wantReady: true},
		{name: "still exhausted", used: 100},
		{name: "poll failed", pollErr: context.Canceled},
		{name: "operator cap", used: 50, capPercent: 50},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now()
			b := NewBurnController()
			b.cfg.Enabled = true
			var waits []time.Duration
			b.wait = func(ctx context.Context, delay time.Duration) error {
				waits = append(waits, delay)
				return nil
			}
			selector := newRoutingSelectorForTest(now)
			selector.Controller = b
			m := NewManager(nil, selector, nil)
			oldReset := now.Add(48 * time.Hour)
			a := &Auth{ID: "reset-seat", Provider: "codex", Status: StatusError, Unavailable: true, NextRetryAfter: oldReset}
			a.Quota = burnTestQuota(now.Add(-time.Minute), 0, 100, now.Add(time.Hour), oldReset)
			a.Quota.Exceeded = true
			a.Quota.Reason = "credential_quota"
			a.Quota.NextRecoverAt = oldReset
			a.Quota.CooldownWindowMinutes = 10080
			if tc.capPercent > 0 {
				a.Metadata = map[string]any{"weekly_cap_percent": tc.capPercent}
			}
			b.Observe(a, a.Quota, now)
			if _, err := m.Register(t.Context(), a); err != nil {
				t.Fatal(err)
			}
			calls := 0
			b.pollQuota = func(ctx context.Context, auth *Auth) (QuotaState, error) {
				calls++
				if auth.ID != a.ID {
					t.Fatalf("polled %q instead of %q", auth.ID, a.ID)
				}
				return burnTestQuota(now, 0, tc.used, now.Add(5*time.Hour), now.Add(7*24*time.Hour)), tc.pollErr
			}
			updated, _, err := m.ResetQuota(t.Context(), a.ID)
			if err != nil || updated == nil || updated.Unavailable {
				t.Fatalf("reset failed: %v", err)
			}
			if tc.capPercent > 0 && b.CapPermits(updated, now) {
				t.Fatal("reset bypassed operator cap")
			}
			picked, err := selector.Pick(t.Context(), "codex", "model", exec.Options{}, m.List())
			if (picked != nil) != tc.wantReady || (err == nil) != tc.wantReady {
				t.Fatalf("first retry ready = %v, want %v: %v", picked != nil, tc.wantReady, err)
			}
			wantCalls := 1
			if !tc.wantReady {
				wantCalls += len(codexResetPollDelays)
				if len(waits) != len(codexResetPollDelays) {
					t.Fatalf("backoff waits = %v, want %v", waits, codexResetPollDelays)
				}
			} else if len(waits) != 0 {
				t.Fatalf("confirmed refill should not backoff, got %v", waits)
			}
			if calls != wantCalls {
				t.Fatalf("quota polls = %d, want %d", calls, wantCalls)
			}
		})
	}
}

func TestResetQuotaBacksOffUntilObservedRefillIsConfirmed(t *testing.T) {
	now := time.Now()
	b := NewBurnController()
	b.cfg.Enabled = true
	var waits []time.Duration
	b.wait = func(ctx context.Context, delay time.Duration) error {
		waits = append(waits, delay)
		return nil
	}
	selector := newRoutingSelectorForTest(now)
	selector.Controller = b
	m := NewManager(nil, selector, nil)
	oldReset := now.Add(48 * time.Hour)
	a := &Auth{ID: "reset-race-seat", Provider: "codex", Status: StatusError, Unavailable: true, NextRetryAfter: oldReset}
	a.Quota = burnTestQuota(now.Add(-time.Minute), 0, 100, now.Add(time.Hour), oldReset)
	a.Quota.Exceeded = true
	a.Quota.Reason = "credential_quota"
	a.Quota.NextRecoverAt = oldReset
	a.Quota.CooldownWindowMinutes = 10080
	b.Observe(a, a.Quota, now)
	if _, err := m.Register(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	calls := 0
	b.pollQuota = func(ctx context.Context, auth *Auth) (QuotaState, error) {
		calls++
		if calls < 3 {
			// The reset endpoint still serves the pre-reset window with the old deadline.
			return burnTestQuota(now, 0, 0, now.Add(5*time.Hour), oldReset), nil
		}
		return burnTestQuota(now, 0, 0, now.Add(5*time.Hour), now.Add(7*24*time.Hour)), nil
	}
	updated, _, err := m.ResetQuota(t.Context(), a.ID)
	if err != nil || updated == nil || updated.Unavailable {
		t.Fatalf("reset failed: %v", err)
	}
	if calls != 3 {
		t.Fatalf("quota polls = %d, want 3", calls)
	}
	if len(waits) != 2 || waits[0] != codexResetPollDelays[0] || waits[1] != codexResetPollDelays[1] {
		t.Fatalf("backoff waits = %v, want %v", waits, codexResetPollDelays[:2])
	}
	picked, err := selector.Pick(t.Context(), "codex", "model", exec.Options{}, m.List())
	if picked == nil || err != nil {
		t.Fatalf("confirmed seat not ready: picked=%v err=%v", picked, err)
	}
}

func TestReconcilePolledQuotaConfirmedRefillRestoresRouting(t *testing.T) {
	now := time.Now()
	oldReset := now.Add(48 * time.Hour)
	model := "refill-model"
	manager := NewManager(nil, nil, nil)
	id := "confirmed-refill-auth"
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(id, "codex", []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() { reg.UnregisterClient(id) })
	e := &Error{HTTPStatus: 429, Code: "usage_limit_reached", Message: "usage_limit_reached"}
	oldQuota := burnTestQuota(now.Add(-time.Minute), 0, 100, now.Add(time.Hour), oldReset)
	oldQuota.Exceeded = true
	oldQuota.Reason = "credential_quota"
	oldQuota.NextRecoverAt = oldReset
	auth := &Auth{ID: id, Provider: "codex", Status: StatusError, Unavailable: true, LastError: e, Quota: oldQuota, NextRetryAfter: oldReset, ModelStates: map[string]*ModelState{model: {Status: StatusError, Unavailable: true, LastError: e, NextRetryAfter: oldReset, Quota: QuotaState{Exceeded: true, Reason: "quota", NextRecoverAt: oldReset}}}}
	a, err := manager.Register(context.Background(), auth)
	if err != nil {
		t.Fatal(err)
	}
	reg.SetModelQuotaExceeded(id, model)
	reg.SuspendClientModel(id, model, "quota")
	fresh := burnTestQuota(now, 3, 0, now.Add(5*time.Hour), now.Add(7*24*time.Hour))
	manager.ReconcilePolledQuota(context.Background(), a, fresh)
	got, _ := manager.GetByID(id)
	if got.Unavailable || got.Quota.Exceeded || got.Status != StatusActive || !got.NextRetryAfter.IsZero() {
		t.Fatalf("refill did not restore credential: %+v", got)
	}
	if s := got.ModelStates[model]; s.Unavailable || s.Quota.Exceeded || s.LastError != nil {
		t.Fatalf("refill did not restore model: %+v", s)
	}
	if reg.GetModelCount(model) != 1 {
		t.Fatalf("registry remains blocked")
	}
	if got.Quota.Signals["X-Codex-Secondary-Used-Percent"] != "0" {
		t.Fatalf("fresh observations not applied")
	}
}

func TestReconcilePolledQuotaRestoresPropagatedSibling(t *testing.T) {
	withQuotaCooldownEnabled(t)
	for _, mode := range []string{"live", "retry_after_only", "restart"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			id := "refill-" + mode
			const source, sibling = "refill-source", "refill-sibling"
			reg := registry.GetGlobalRegistry()
			reg.RegisterClient(id, "codex", []*registry.ModelInfo{{ID: source}, {ID: sibling}})
			t.Cleanup(func() { reg.UnregisterClient(id) })
			store := NewFileCooldownStateStore(t.TempDir())
			newManager := func(q QuotaState) *Manager {
				m := NewManager(nil, nil, nil)
				if _, err := m.Register(ctx, &Auth{ID: id, Provider: "codex", Status: StatusActive, Quota: q}); err != nil {
					t.Fatal(err)
				}
				m.SetCooldownStateStore(store)
				return m
			}
			now := time.Now()
			retry := 48 * time.Hour
			m := newManager(burnTestQuota(now, 3, 100, now.Add(time.Hour), now.Add(retry)))
			m.MarkResult(ctx, Result{AuthID: id, Provider: "codex", Model: sibling, Success: true})
			if mode == "retry_after_only" {
				ctx = internallogging.WithResponseHeadersHolder(ctx)
				internallogging.SetResponseHeaders(ctx, http.Header{"Retry-After": {"172800"}})
			}
			m.MarkResult(ctx, Result{
				AuthID: id, Provider: "codex", Model: source, CredentialScope: true, RetryAfter: &retry,
				Error: &Error{HTTPStatus: 429, Code: "usage_limit_reached", Message: "usage_limit_reached"},
			})
			if mode == "restart" {
				m = newManager(QuotaState{})
				if err := m.RestoreCooldownStates(ctx); err != nil {
					t.Fatal(err)
				}
			}
			blocked, _ := m.GetByID(id)
			if s := blocked.ModelStates[sibling]; s == nil || !s.Unavailable || s.Quota.Reason != "credential_quota" || s.LastError != nil {
				t.Fatalf("expected propagated cooldown without a local error: %+v", s)
			}
			if blocked.Quota.CooldownWindowMinutes != 10080 {
				t.Fatalf("lost weekly cooldown identity: %d", blocked.Quota.CooldownWindowMinutes)
			}
			// Only the five-hour window advanced. Even a below-cap week is not a refill.
			m.ReconcilePolledQuota(ctx, blocked, burnTestQuota(now, 0, 20, now.Add(5*time.Hour), now.Add(retry)))
			if stillBlocked, _ := m.GetByID(id); stillBlocked.Generation != blocked.Generation {
				t.Fatal("five-hour reset released a weekly cooldown")
			}
			fresh := burnTestQuota(now, 3, 0, now.Add(5*time.Hour), now.Add(7*24*time.Hour))
			m.ReconcilePolledQuota(ctx, blocked, fresh)
			got, _ := m.GetByID(id)
			for _, model := range []string{source, sibling} {
				if blocked, _, _ := isAuthBlockedForModel(got, model, time.Now()); blocked || reg.GetModelCount(model) != 1 {
					t.Errorf("%s still blocked after confirmed refill", model)
				}
			}
			if records, err := store.Load(ctx); err != nil || len(records) != 0 {
				t.Fatalf("cooldowns after refill: count=%d err=%v", len(records), err)
			}
		})
	}
}

func TestReconcilePolledQuotaRejectsUnprovenSiblingCooldown(t *testing.T) {
	for _, tc := range []string{"no_error", "no_window", "model_only", "longer_retry", "different_deadline", "unrelated_error", "disabled"} {
		t.Run(tc, func(t *testing.T) {
			now := time.Now()
			reset := now.Add(48 * time.Hour)
			q := burnTestQuota(now, 3, 100, now.Add(time.Hour), reset)
			q.Exceeded, q.Reason, q.NextRecoverAt = true, "credential_quota", reset
			sibling := &ModelState{Status: StatusError, Unavailable: true, Quota: cooldownFieldsOf(q), NextRetryAfter: reset}
			a := &Auth{
				ID: "refill-guard-" + tc, Provider: "codex", Status: StatusError, Unavailable: true,
				Quota: q, NextRetryAfter: reset, LastError: &Error{HTTPStatus: 429, Code: "usage_limit_reached"},
				ModelStates: map[string]*ModelState{"sibling": sibling},
			}
			switch tc {
			case "no_error":
				a.LastError = nil
			case "no_window":
				a.Quota.ClearObservationSignals()
			case "model_only":
				sibling.Quota.Reason = "quota"
			case "longer_retry":
				sibling.NextRetryAfter = reset.Add(time.Hour)
			case "different_deadline":
				sibling.Quota.NextRecoverAt = reset.Add(time.Hour)
			case "unrelated_error":
				sibling.LastError = &Error{HTTPStatus: 429, Message: "requests per minute"}
			case "disabled":
				sibling.Status = StatusDisabled
			}
			m := NewManager(nil, nil, nil)
			before, err := m.Register(context.Background(), a)
			if err != nil {
				t.Fatal(err)
			}
			m.ReconcilePolledQuota(context.Background(), before, burnTestQuota(now, 3, 0, now.Add(5*time.Hour), now.Add(7*24*time.Hour)))
			if got, _ := m.GetByID(a.ID); got.Generation != before.Generation || !got.ModelStates["sibling"].Unavailable {
				t.Fatal("refill cleared an unproven sibling cooldown")
			}
		})
	}
}

func TestReconcilePolledQuotaDoesNotClearOtherFailuresOrBypassCaps(t *testing.T) {
	for _, tc := range []string{"same_window", "weekly_exhausted", "five_hour_exhausted", "cap", "unauthorized", "generic_429", "newer_generation", "disabled", "denied", "missing_window", "stale", "model_auth_error"} {
		t.Run(tc, func(t *testing.T) {
			now := time.Now()
			reset := now.Add(48 * time.Hour)
			manager := NewManager(nil, nil, nil)
			q := burnTestQuota(now.Add(-time.Minute), 0, 100, now.Add(time.Hour), reset)
			q.Exceeded = true
			q.NextRecoverAt = reset
			e := &Error{HTTPStatus: 429, Code: "usage_limit_reached", Message: "usage_limit_reached"}
			auth := &Auth{ID: fmt.Sprint("guard-", tc), Provider: "codex", Status: StatusError, Unavailable: true, LastError: e, Quota: q, NextRetryAfter: reset, Metadata: map[string]any{}}
			if tc == "unauthorized" {
				auth.LastError = &Error{HTTPStatus: 401, Message: "bad token"}
			}
			if tc == "generic_429" {
				auth.LastError = &Error{HTTPStatus: 429, Message: "requests per minute"}
			}
			if tc == "disabled" {
				auth.Disabled = true
			}
			if tc == "cap" {
				auth.Metadata["weekly_cap_percent"] = 50
			}
			if tc == "model_auth_error" {
				auth.ModelStates = map[string]*ModelState{"other": {Status: StatusError, Unavailable: true, LastError: &Error{HTTPStatus: 403, Message: "forbidden"}}}
			}
			a, err := manager.Register(context.Background(), auth)
			if err != nil {
				t.Fatal(err)
			}
			fresh := burnTestQuota(now, 3, 0, now.Add(5*time.Hour), now.Add(7*24*time.Hour))
			switch tc {
			case "same_window":
				fresh = burnTestQuota(now, 3, 20, now.Add(5*time.Hour), reset)
			case "weekly_exhausted":
				fresh = burnTestQuota(now, 3, 100, now.Add(5*time.Hour), now.Add(7*24*time.Hour))
			case "five_hour_exhausted":
				fresh = burnTestQuota(now, 100, 0, now.Add(5*time.Hour), now.Add(7*24*time.Hour))
			case "cap":
				fresh = burnTestQuota(now, 3, 50, now.Add(5*time.Hour), now.Add(7*24*time.Hour))
			case "newer_generation":
				a.Generation--
			case "denied":
				fresh.Signals["X-Codex-Allowed"] = "false"
			case "missing_window":
				delete(fresh.Signals, "X-Codex-Primary-Used-Percent")
			case "stale":
				fresh.ObservedAt = now.Add(-time.Hour)
			}
			before, _ := manager.GetByID(a.ID)
			manager.ReconcilePolledQuota(context.Background(), a, fresh)
			got, _ := manager.GetByID(a.ID)
			if got.Generation != before.Generation || got.Unavailable != before.Unavailable || got.Quota.Exceeded != before.Quota.Exceeded {
				t.Fatalf("unsafe reset for %s", tc)
			}
		})
	}
}
