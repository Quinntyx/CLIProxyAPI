package usageledger

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/responseid"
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

func TestPluginTakesAbortAndEndTimeFromTheAttempt(t *testing.T) {
	t.Cleanup(func() { Configure(nil) })
	t.Setenv("WRITABLE_PATH", t.TempDir())
	Configure(&config.Config{RequestLedger: config.RequestLedgerConfig{Enabled: true}})
	store, _ := Current()
	if store == nil {
		t.Fatal("ledger not opened")
	}

	attempt := responseid.WithCapture(context.Background())
	responseid.Handoff(attempt)
	responseid.Deliver(attempt, "claude", []byte(`{"type":"message_start","message":{"id":"msg_left"}}`))
	// The stream saw the client leave before message_stop.
	responseid.Abort(attempt)
	responseid.Finish(attempt)
	ended := make(chan responseid.Final, 1)
	responseid.AfterFinal(attempt, func(f responseid.Final) { ended <- f })
	final := <-ended

	// Usage was reported an hour before the attempt ended.
	started := final.EndedAt.Add(-2 * time.Hour)
	ledgerPlugin{}.HandleUsage(attempt, coreusage.Record{UsageTag: "t", RequestedAt: started, Latency: time.Hour, ResponseID: final.ID})
	page, err := store.Query(0, 10, "")
	if err != nil || len(page.Requests) != 1 {
		t.Fatalf("rows = %+v, %v", page.Requests, err)
	}
	row := page.Requests[0]
	if !row.Failed || row.StatusCode != nil {
		t.Fatalf("aborted attempt row failed=%v status=%v", row.Failed, row.StatusCode)
	}
	if want := formatTime(final.EndedAt); row.FinishedAt != want {
		t.Fatalf("finished_at = %s, want the attempt end %s", row.FinishedAt, want)
	}
}
