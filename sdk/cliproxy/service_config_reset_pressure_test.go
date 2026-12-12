package cliproxy

import (
	"testing"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestServiceAlwaysUsesRoutingPolicy(t *testing.T) {
	for _, input := range []string{"", "round-robin", "wrr", "fill-first", "reset-pressure"} {
		state := normalizedRoutingRuntimeState(&internalconfig.Config{Routing: internalconfig.RoutingConfig{Strategy: input}})
		if _, ok := newRoutingSelector(state).(*coreauth.PolicySelector); !ok {
			t.Fatalf("selector = %T, want *auth.PolicySelector", newRoutingSelector(state))
		}
		state.sessionAffinity = true
		if p, ok := newRoutingSelector(state).(*coreauth.PolicySelector); !ok || p.Affinity == nil {
			t.Fatalf("affinity wrapper = %T", newRoutingSelector(state))
		}
	}
}
