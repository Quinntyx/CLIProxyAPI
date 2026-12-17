package auth

import (
	"context"
	"math"
	"strconv"
	"strings"
	"time"

	log "github.com/sirupsen/logrus"
)

// codexCooldownWindow identifies the failed window from its reset deadline.
// Retry-After is rounded to seconds. Ambiguous deadlines prove neither window.
func codexCooldownWindow(signals map[string]string, recoverAt time.Time) int {
	if recoverAt.IsZero() || len(signals) == 0 {
		return 0
	}
	h := make(map[string]string, len(signals))
	for k, v := range signals {
		h[strings.ToLower(k)] = v
	}
	window := 0
	for _, prefix := range []string{"x-codex-primary-", "x-codex-secondary-"} {
		reset, err := strconv.ParseInt(h[prefix+"reset-at"], 10, 64)
		if err != nil || reset <= 0 || math.Abs(float64(recoverAt.Unix()-reset)) > 2 {
			continue
		}
		minutes, err := strconv.Atoi(h[prefix+"window-minutes"])
		if err != nil || (minutes != 300 && minutes != 10080) || window != 0 {
			return 0
		}
		window = minutes
	}
	return window
}

// isCodexQuotaLimitError reports whether an error represents an exhausted Codex quota window.
func isCodexQuotaLimitError(e *Error) bool {
	return e != nil && e.HTTPStatus == 429 && (strings.Contains(e.Message, "usage_limit_reached") || e.Code == "usage_limit_reached")
}

// codexQuotaObservationResets validates a fresh Codex usage snapshot and returns
// the reset deadline for each observed quota window in minutes.
func codexQuotaObservationResets(a *Auth, q QuotaState, now time.Time) (map[int]int64, bool) {
	if a == nil || a.Provider != "codex" {
		return nil, false
	}
	h := make(map[string]string, len(q.Signals))
	for k, v := range q.Signals {
		h[strings.ToLower(k)] = v
	}
	if q.ObservedAt.IsZero() || q.ObservedAt.Before(now.Add(-time.Minute)) || q.ObservedAt.After(now.Add(time.Minute)) || h["x-codex-allowed"] == "false" || h["x-codex-limit-reached"] == "true" {
		return nil, false
	}
	resets := map[int]int64{}
	for _, prefix := range []string{"x-codex-primary-", "x-codex-secondary-"} {
		minutes, err := strconv.Atoi(h[prefix+"window-minutes"])
		if err != nil || resets[minutes] != 0 {
			return nil, false
		}
		capKey := ""
		switch minutes {
		case 300:
			capKey = "five_hour_cap_percent"
		case 10080:
			capKey = "weekly_cap_percent"
		default:
			return nil, false
		}
		used, err := strconv.ParseFloat(h[prefix+"used-percent"], 64)
		if err != nil || math.IsNaN(used) || math.IsInf(used, 0) || used < 0 {
			return nil, false
		}
		cap, _ := capValue(a, capKey)
		if used >= cap {
			return nil, false
		}
		reset, err := strconv.ParseInt(h[prefix+"reset-at"], 10, 64)
		if err != nil || !time.Unix(reset, 0).After(now) {
			return nil, false
		}
		resets[minutes] = reset
	}
	return resets, true
}

// codexQuotaRefillConfirmed reports whether the observed windows prove that a
// previously exhausted Codex quota window advanced to a new reset cycle.
func codexQuotaRefillConfirmed(a *Auth, resets map[int]int64) bool {
	if a == nil || len(resets) == 0 {
		return false
	}
	confirmed := func(q QuotaState) bool {
		minutes := q.CooldownWindowMinutes
		if minutes == 0 {
			minutes = codexCooldownWindow(a.Quota.Signals, q.NextRecoverAt)
		}
		return minutes != 0 && !q.NextRecoverAt.IsZero() && resets[minutes] > q.NextRecoverAt.Unix()+2
	}
	if confirmed(a.Quota) {
		return true
	}
	if a.Quota.Exceeded && a.Quota.Reason == "credential_quota" {
		return false
	}
	// A different model's window cannot release a credential-wide block.
	for _, s := range a.ModelStates {
		if s != nil && isCodexQuotaLimitError(s.LastError) && confirmed(s.Quota) {
			return true
		}
	}
	return false
}

// codexQuotaResetNeedsConfirmation reports whether the pre-reset snapshot still
// identifies a failed Codex window whose replacement must be observed upstream.
func codexQuotaResetNeedsConfirmation(a *Auth) bool {
	if a == nil || a.Provider != "codex" {
		return false
	}
	hasWindow := func(q QuotaState) bool {
		return q.CooldownWindowMinutes != 0 || codexCooldownWindow(a.Quota.Signals, q.NextRecoverAt) != 0
	}
	if hasWindow(a.Quota) {
		return true
	}
	for _, s := range a.ModelStates {
		if s != nil && hasWindow(s.Quota) {
			return true
		}
	}
	return false
}

// ReconcilePolledQuota restores quota-blocked routing after an authoritative
// refill. It does not clear authentication errors, unrelated rate limits, caps,
// disabled credentials, newer failures, or model restrictions.
func (m *Manager) ReconcilePolledQuota(ctx context.Context, polled *Auth, q QuotaState) {
	if m == nil || polled == nil || polled.Provider != "codex" {
		return
	}
	now := time.Now()
	h := map[string]string{}
	for k, v := range q.Signals {
		h[strings.ToLower(k)] = v
	}
	if q.ObservedAt.IsZero() || q.ObservedAt.Before(now.Add(-time.Minute)) || q.ObservedAt.After(now.Add(time.Minute)) || h["x-codex-allowed"] == "false" || h["x-codex-limit-reached"] == "true" {
		return
	}
	_, _, err := m.resetQuotaGuarded(ctx, polled.ID, func(current *Auth) bool {
		if current.Disabled || current.Status == StatusDisabled || current.Generation != polled.Generation || current.RegistrationEpoch != polled.RegistrationEpoch || hasUnauthorizedAuthFailure(current) {
			return false
		}
		quotaError := isCodexQuotaLimitError
		hasQuotaFailure := quotaError(current.LastError)
		if current.LastError != nil && !hasQuotaFailure {
			return false
		}
		credentialCooldown := current.Quota.Exceeded && current.Quota.Reason == "credential_quota"
		for _, s := range current.ModelStates {
			if s == nil {
				continue
			}
			if s.Status == StatusDisabled || (s.LastError != nil && !quotaError(s.LastError)) {
				return false
			}
			// The reset clears every model, so it must not shorten a separate retry.
			if credentialCooldown && (s.NextRetryAfter.After(current.Quota.NextRecoverAt) || s.Quota.NextRecoverAt.After(current.Quota.NextRecoverAt)) {
				return false
			}
			if s.LastError != nil {
				hasQuotaFailure = true
			} else if s.Unavailable || s.Quota.Exceeded {
				// MarkResult propagates a credential block without a local error.
				if !credentialCooldown || !s.Unavailable || !s.Quota.Exceeded || s.Quota.Reason != "credential_quota" ||
					!s.Quota.NextRecoverAt.Equal(current.Quota.NextRecoverAt) || !s.NextRetryAfter.Equal(current.Quota.NextRecoverAt) {
					return false
				}
			}
		}
		if !hasQuotaFailure {
			return false
		}
		// Both windows must be explicitly observed, below their operator cap, and
		// valid. A genuine refill must have advanced the failed window's deadline.
		resets, valid := codexQuotaObservationResets(current, q, now)
		if !valid || !codexQuotaRefillConfirmed(current, resets) {
			return false
		}
		current.Quota.Signals = q.Clone().Signals
		current.Quota.ObservedAt = q.ObservedAt
		return true
	})
	if err != nil {
		log.WithError(err).Warn("failed to persist confirmed quota refill")
	}
}
