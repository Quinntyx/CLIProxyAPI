package auth

import (
	"context"
	"net/http"
	"testing"
	"time"

	exec "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestBurstAdmissionReservesBeforeDispatch(t *testing.T) {
	s := newRoutingSelectorForTest(time.Now())
	s.draw = func() float64 { return 0 }
	pool := []*Auth{{ID: "a"}, {ID: "b"}}
	var first, second dispatchLease
	for i, l := range []*dispatchLease{&first, &second} {
		a, err := s.Pick(context.WithValue(t.Context(), dispatchLeaseKey{}, l), "mixed", "m", exec.Options{}, pool)
		if err != nil || a.ID != pool[i].ID {
			t.Fatalf("attempt %d: %v %v", i, a, err)
		}
	}
	first.handoff()()
	second.close()
	if len(s.pending) != 0 {
		t.Fatal("leaked load")
	}
}

func TestSurplusRequiresFreshHeadroomInBothWindows(t *testing.T) {
	now := time.Now()
	a := pressureTestAuth("upgrade", now, "10", time.Minute)
	a.Metadata = map[string]any{"access_token": "fixture"}
	if upgradeChance(a, now) != 0 {
		t.Fatal("no weekly data")
	}
	q := a.Quota.Signals
	q["X-Codex-Secondary-Window-Minutes"] = "10080"
	q["X-Codex-Secondary-Used-Percent"] = "20"
	q["X-Codex-Secondary-Reset-After-Seconds"] = "600"
	if p := upgradeChance(a, now); p < .6 || p > .8 {
		t.Fatalf("surplus probability %v", p)
	}
	if upgradeChance(a, now.Add(6*time.Minute)) != 0 {
		t.Fatal("stale quota")
	}
	q["X-Codex-Primary-Used-Percent"] = "99"
	if upgradeChance(a, now) != 0 {
		t.Fatal("scarce short window")
	}
}

func TestAdaptiveRouting(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	low := pressureTestAuth("high-priority", now, "100", time.Hour)
	low.Attributes = map[string]string{"priority": "99"}
	ready := pressureTestAuth("ready", now, "0", time.Hour)
	s := newRoutingSelectorForTest(now)
	choice, err := s.Pick(context.Background(), "codex", "m", exec.Options{}, []*Auth{low, ready})
	if err != nil || choice.ID != ready.ID {
		t.Fatalf("exhaustion before priority: %v %v", choice, err)
	}
}

func newRoutingSelectorForTest(now time.Time) *PolicySelector {
	return &PolicySelector{now: func() time.Time { return now }}
}

func TestAdaptiveBindingDoesNotDrawAgain(t *testing.T) {
	s := newRoutingSelectorForTest(time.Now())
	s.Affinity = NewSessionAffinitySelector(nil)
	defer s.Stop()
	draws := 0
	s.draw = func() float64 { draws++; return .7 }
	pool := []*Auth{{ID: "a"}, {ID: "b"}}
	opts := exec.Options{Headers: http.Header{"Session-Id": {"session"}}}
	for range 5 {
		got, err := s.Pick(context.Background(), "mixed", "m", opts, pool)
		if err != nil || got.ID != "b" {
			t.Fatalf("pick %v %v", got, err)
		}
	}
	if draws != 1 {
		t.Fatalf("sticky session drew %d times", draws)
	}
}
