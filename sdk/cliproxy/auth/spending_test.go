package auth

import (
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	exec "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestBridgeCannotRenewOnRetryOrRestart(t *testing.T) {
	paid := &Auth{ID: "api", Provider: "compat", Attributes: map[string]string{"base_url": "https://openrouter.ai/api/v1"}}
	quota := &Auth{ID: "sub", Provider: "codex"}
	bundled := &Auth{ID: "gift", Provider: "claude"}
	opts := exec.Options{Headers: http.Header{"Session-Id": {"interactive"}}}
	cfg := &config.Config{AuthDir: t.TempDir()}
	m := NewManager(nil, &PolicySelector{}, nil)
	m.SetConfig(cfg)
	if m.reserveAttempt(t.Context(), paid, opts) == nil {
		t.Fatal("unapproved payment")
	}
	key := &Auth{ID: "metered", Provider: "other", Attributes: map[string]string{AttributeAPIKey: "fixture"}}
	if m.reserveAttempt(t.Context(), key, opts) == nil {
		t.Fatal("unclassified API key counted as quota")
	}
	cfg.Routing.Resources = map[string]string{"gift": "bundled"}
	cfg.Routing.Bridges = []config.BridgeGrant{{ID: "finish", Session: CanonicalSessionID(opts.Headers, nil, nil), Attempts: 3, Expires: time.Now().Add(time.Minute)}}
	m.SetConfig(cfg)
	if got := m.spendable([]*Auth{paid, bundled, quota}, opts); len(got) != 1 || got[0] != quota {
		t.Fatal("quota should win")
	}
	if got := m.spendable([]*Auth{paid, bundled}, opts); len(got) != 1 || got[0] != bundled {
		t.Fatal("bundled should win")
	}
	if m.reserveAttempt(t.Context(), paid, exec.Options{}) == nil {
		t.Fatal("unrelated request inherited bridge")
	}
	duplex := exec.WithWebsocketInput(t.Context(), make(chan exec.WebsocketInput))
	if m.reserveAttempt(duplex, paid, opts) == nil {
		t.Fatal("paid duplex can exceed request limit")
	}
	var wg sync.WaitGroup
	var accepted atomic.Int32
	for range 32 {
		wg.Go(func() {
			if m.reserveAttempt(t.Context(), paid, opts) == nil {
				accepted.Add(1)
			}
		})
	}
	wg.Wait()
	if accepted.Load() != 3 {
		t.Fatalf("accepted %d", accepted.Load())
	}
	fresh := NewManager(nil, &PolicySelector{}, nil)
	fresh.SetConfig(cfg)
	if fresh.reserveAttempt(t.Context(), paid, opts) == nil {
		t.Fatal("restart reset budget")
	}
}
