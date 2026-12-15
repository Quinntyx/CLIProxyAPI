package auth

import (
	"context"
	"math"
	"math/rand/v2"
	"sync"
	"time"

	exec "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	log "github.com/sirupsen/logrus"
)

// A snapshot contains observations only. Scores cannot veto a credential or
// issue I/O. Keep correlated quota signals inside one bounded family.
type observations struct {
	pressure   float64
	urgent     bool
	preference int
	pending    int
}

var scorers = [...]struct {
	name   string
	weight float64
	value  func(observations) float64
}{
	{"capacity", .4, func(o observations) float64 {
		if o.urgent {
			return 1
		}
		return .5 * o.pressure / (1 + o.pressure)
	}},
	{"preference", .2, func(o observations) float64 { return 1 - float64(o.preference)/2 }},
	{"headroom", .4, func(o observations) float64 { return 1 / (1 + float64(o.pending)) }},
}

func score(o observations) float64 {
	total := 0.0
	for _, s := range scorers {
		total += s.weight * s.value(o)
	}
	return total
}

const (
	admissionGap = .15
	retentionGap = .24
)

// A draw is made only on admission. A retained binding never competes
// against noise. Log weights flatten the odds near the top of the band.
type lottery struct {
	weights map[string]float64
	draw    func() float64
}

func (l lottery) Pick(_ context.Context, _, _ string, _ exec.Options, pool []*Auth) (*Auth, error) {
	total := 0.0
	for _, a := range pool {
		total += l.weights[a.ID]
	}
	ticket := l.draw() * total
	var last *Auth
	for _, a := range pool {
		if w := l.weights[a.ID]; w > 0 {
			last = a
			ticket -= w
			if ticket < 0 {
				break
			}
		}
	}
	if last == nil {
		return nil, &Error{Code: "auth_unavailable", Message: "no competitive credential"}
	}
	return last, nil
}

// PolicySelector balances eligible credentials and retains competitive session bindings.
type PolicySelector struct {
	Controller *BurnController
	Affinity   *SessionAffinitySelector
	mu         sync.Mutex
	pending    map[string]int
	now        func() time.Time
	draw       func() float64
}

// dispatchLease is supplied only by an executor loop, never by inspection.
// The selector reserves under the same lock as the draw, before cap preflight.
type dispatchLease struct {
	release func()
	upgrade bool
}

type dispatchLeaseKey struct{}

func (l *dispatchLease) close() {
	l.upgrade = false
	if l.release != nil {
		l.release()
		l.release = nil
	}
}

func (l *dispatchLease) handoff() func() {
	release := l.release
	l.release = nil
	return release
}

func (s *PolicySelector) reserve(l *dispatchLease, id string) {
	if s.pending == nil {
		s.pending = map[string]int{}
	}
	s.pending[id]++
	l.release = func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.pending[id]--
		if s.pending[id] == 0 {
			delete(s.pending, id)
		}
	}
}

// Read both passive and polled quota under one telemetry lock. Return fresh
// snapshots, never manager-owned credentials. Caps fail closed even at startup.
func (b *BurnController) snapshots(pool []*Auth, now time.Time) ([]*Auth, map[string]bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	ready := make([]*Auth, 0, len(pool))
	urgent := map[string]bool{}
	tps, _ := b.rates(now)
	for _, a := range pool {
		if a.Provider == "codex" {
			b.ensureIdentity(a)
			state := b.account(a.ID)
			b.setPolicy(a, state)
			b.observeLocked(a.ID, state, a.Quota, now)
			if !b.capPermitsLocked(a, now) {
				continue
			}
			urgent[a.ID] = !b.urgentResetLocked(a, tps, now).IsZero()
			a = b.effectiveLocked(a, now)
		}
		ready = append(ready, a)
	}
	return ready, urgent
}

func (s *PolicySelector) Pick(ctx context.Context, provider, model string, opts exec.Options, auths []*Auth) (*Auth, error) {
	return s.pick(ctx, provider, model, opts, auths, auths, nil)
}

func (s *PolicySelector) pick(ctx context.Context, provider, model string, opts exec.Options, auths, candidates []*Auth, m *Manager) (*Auth, error) {
	var lease *dispatchLease
	if ctx != nil {
		lease, _ = ctx.Value(dispatchLeaseKey{}).(*dispatchLease)
	}
	if lease != nil {
		lease.close()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	if s.now != nil {
		now = s.now()
	} else if s.Controller != nil {
		now = s.Controller.now()
	}
	available, err := getSelectorAvailableAuthsAcrossPriorities(ctx, auths, provider, model, now)
	if err != nil {
		return nil, err
	}
	b := s.Controller
	if b == nil {
		b = DefaultBurnController
	}
	available, urgent := b.snapshots(positiveWeightAuths(available), now)
	ready := available[:0]
	var earliest time.Time
	scores := make(map[string]float64, len(available))
	for _, a := range available {
		weight, until := resetPressureWeight(a, provider, now)
		if weight == 0 {
			if earliest.IsZero() || until.Before(earliest) {
				earliest = until
			}
			continue
		}
		pressure := weight - 1
		// No observation: neutral, not exhausted.
		if weight == 1 {
			pressure = 1
		}
		o := observations{pressure, urgent[a.ID], codexIdlePreference(a), s.pending[a.ID]}
		scores[a.ID] = score(o)
		if log.IsLevelEnabled(log.DebugLevel) {
			fields := log.Fields{"index": a.Index, "score": scores[a.ID]}
			for _, sc := range scorers {
				fields[sc.name] = sc.value(o)
			}
			log.WithFields(fields).Debug("routing candidate")
		}
		ready = append(ready, a)
	}
	if len(ready) == 0 {
		if !earliest.IsZero() {
			quotaLimited := true
			if len(candidates) > len(available) {
				earliest, quotaLimited = b.earliestRecovery(m, candidates, model, opts, now, earliest)
			}
			if provider == "mixed" {
				provider = ""
			}
			cooldown := newModelCooldownError(model, provider, earliest.Sub(now))
			if quotaLimited {
				cooldown.quotaReset = earliest
			}
			return nil, cooldown
		}
		return nil, &Error{Code: "auth_unavailable", Message: "no credential within quota caps"}
	}
	if m != nil {
		ready = m.spendable(ready, opts)
		if len(ready) == 0 {
			return nil, spendingDenied()
		}
	}
	ready = preferCodexWebsocketAuths(ctx, provider, highestPriorityAuths(ready))
	best := 0.0
	for _, a := range ready {
		best = max(best, scores[a.ID])
	}
	l := lottery{map[string]float64{}, s.draw}
	if l.draw == nil {
		l.draw = rand.Float64
	}
	retained := ready[:0]
	for _, a := range ready {
		gap := best - scores[a.ID]
		if gap <= retentionGap {
			retained = append(retained, a)
		}
		if gap <= admissionGap {
			l.weights[a.ID] = math.Log1p(9 * scores[a.ID])
		}
	}
	var pick Selector = l
	if s.Affinity != nil {
		// Copy only the handle: session memory is shared, the lottery is per decision.
		memory := *s.Affinity
		memory.fallback = l
		pick = &memory
	}
	chosen, err := pick.Pick(ctx, provider, model, opts, retained)
	if err == nil && lease != nil {
		s.reserve(lease, chosen.ID)
		if chance := upgradeChance(chosen, now); chance > 0 && !exec.DownstreamWebsocket(ctx) && (m == nil || m.subscriptionFunded(chosen)) {
			lease.upgrade = l.draw() < chance
		}
	}
	return chosen, err
}

// The availability pass may have excluded a credential that will recover
// before the remaining credentials regain quota. Each credential must clear
// both its local cooldown and any exhausted quota windows before use.
func (b *BurnController) earliestRecovery(m *Manager, candidates []*Auth, model string, opts exec.Options, now, earliest time.Time) (time.Time, bool) {
	quotaLimited := true
	if m != nil {
		m.mu.RLock()
		candidates = cloneAuthSlice(candidates)
		m.mu.RUnlock()
	}
	snapshots, _ := b.snapshots(positiveWeightAuths(candidates), now)
	for _, a := range snapshots {
		checkModel := model
		if m != nil {
			checkModel = m.selectionModelForAuth(a, model)
		}
		blocked, _, next := isAuthBlockedForModelState(a, checkModel, now)
		if !blocked || !next.After(now) || !next.Before(earliest) {
			continue
		}
		if m != nil && len(m.spendable([]*Auth{a}, opts)) == 0 {
			continue
		}
		_, reset := resetPressureWeight(a, a.Provider, now)
		if reset.After(next) {
			next = reset
		}
		if next.Before(earliest) {
			earliest = next
			quotaLimited = reset.After(now) || hasUsageLimit(a, checkModel, now)
		}
	}
	return earliest, quotaLimited
}

func (s *PolicySelector) Stop() {
	if s.Affinity != nil {
		s.Affinity.Stop()
	}
}

func (s *PolicySelector) LookupAffinity(provider, model, session string, filters ...func(string) bool) (string, string) {
	if s.Affinity == nil {
		return "", "unsupported"
	}
	return s.Affinity.LookupAffinity(provider, model, session, filters...)
}

func (s *PolicySelector) OnResult(result Result) {
	if s.Affinity != nil {
		s.Affinity.OnResult(result)
	}
}

// Cached deltas are nonportable. Only hard eligibility can break their lease.
func (m *Manager) CanContinue(ctx context.Context, current *Auth, model string) bool {
	if current == nil {
		return false
	}
	if current.Provider != "codex" {
		return true
	}
	now := time.Now()
	if blocked, _, _ := isAuthBlockedForModel(current, model, now); blocked {
		return false
	}
	if !DefaultBurnController.RefreshCaps(ctx, current) {
		return false
	}
	snapshot, _ := DefaultBurnController.snapshots([]*Auth{current}, now)
	if len(snapshot) == 0 {
		return false
	}
	w, _ := resetPressureWeight(snapshot[0], current.Provider, now)
	return w > 0
}

func (s *PolicySelector) InvalidateAuth(id string) {
	if s.Affinity != nil {
		s.Affinity.InvalidateAuth(id)
	}
}
