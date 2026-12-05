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
	authDir := t.TempDir()
	cfg := &config.Config{AuthDir: authDir, RequestLedger: config.RequestLedgerConfig{Enabled: true}}
	Configure(cfg)
	store, enabled := Current()
	if store == nil || !enabled {
		t.Fatalf("Current() = %v, %v after enabling", store, enabled)
	}
	if want := filepath.Join(authDir, "usage-ledger"); store.dir != want {
		t.Fatalf("ledger dir = %s, want %s", store.dir, want)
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
	if store, enabled = Current(); store != nil || enabled {
		t.Fatalf("Current() = %v, %v after disabling", store, enabled)
	}
	plugin.HandleUsage(context.Background(), coreusage.Record{UsageTag: "t3:1:x"})
}
