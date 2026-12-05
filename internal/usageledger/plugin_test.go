package usageledger

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

func TestPluginRecordsOnlyTaggedRequestsWhileEnabled(t *testing.T) {
	t.Cleanup(func() { Configure(nil) })
	t.Setenv("WRITABLE_PATH", "")
	stateHome := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateHome)
	cfg := &config.Config{AuthDir: t.TempDir(), RequestLedger: config.RequestLedgerConfig{Enabled: true}}
	Configure(cfg)
	store, dir := Current()
	if store == nil || !Enabled() {
		t.Fatalf("Current() = %v, enabled %v after enabling", store, Enabled())
	}
	if want := filepath.Join(stateHome, "cli-proxy-api", "usage-ledger"); dir != want {
		t.Fatalf("ledger dir = %s, want %s", dir, want)
	}

	plugin := ledgerPlugin{}
	plugin.HandleUsage(context.Background(), coreusage.Record{Model: "untagged"})
	plugin.HandleUsage(context.Background(), coreusage.Record{Model: "bad-tag", UsageTag: "has space"})
	plugin.HandleUsage(context.Background(), coreusage.Record{Model: "tagged", UsageTag: "t3:1:x", AgentID: "bad id"})
	page, err := store.Query(0, 10, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Requests) != 1 || *page.Requests[0].Model != "tagged" || page.Requests[0].AgentID != nil {
		t.Fatalf("rows = %+v", page.Requests)
	}

	// Reloading the same settings keeps the open store.
	Configure(cfg)
	if again, _ := Current(); again != store {
		t.Fatal("reload with unchanged settings reopened the store")
	}

	Configure(&config.Config{})
	if store, _ = Current(); store != nil || Enabled() {
		t.Fatalf("Current() = %v, enabled %v after disabling", store, Enabled())
	}
	plugin.HandleUsage(context.Background(), coreusage.Record{UsageTag: "t3:1:x"})
}

func TestLedgerDirFollowsWritablePath(t *testing.T) {
	base := t.TempDir()
	t.Setenv("WRITABLE_PATH", base)
	dir, err := resolveDir()
	if err != nil || dir != filepath.Join(base, "usage-ledger") {
		t.Fatalf("resolveDir() = %q, %v", dir, err)
	}
}
