package usageledger

import (
	"context"
	"path/filepath"
	"strings"
	"sync"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	log "github.com/sirupsen/logrus"
)

func init() {
	coreusage.RegisterPlugin(ledgerPlugin{})
}

var (
	stateMu sync.RWMutex
	// enabled mirrors request-ledger.enabled; store is nil when disabled or when
	// opening the configured directory failed.
	enabled  bool
	storeDir string
	store    *Store
)

// Configure applies the request-ledger settings, opening, reopening or closing the
// store as needed. It is safe to call on every config reload.
func Configure(cfg *config.Config) {
	var settings config.RequestLedgerConfig
	if cfg != nil {
		settings = cfg.RequestLedger
	}
	stateMu.Lock()
	defer stateMu.Unlock()
	enabled = settings.Enabled
	dir, errDir := "", error(nil)
	if enabled {
		dir, errDir = resolveDir(cfg)
	}
	if store != nil && (!enabled || dir != storeDir) {
		if errClose := store.Close(); errClose != nil {
			log.WithError(errClose).Warn("usage ledger: close store")
		}
		store, storeDir = nil, ""
	}
	if !enabled {
		return
	}
	if errDir != nil {
		log.WithError(errDir).Error("usage ledger: disabled for this run; requests are unaffected")
		return
	}
	if store == nil {
		opened, errOpen := Open(dir, settings.RetentionDays, nil)
		if errOpen != nil {
			log.WithError(errOpen).Error("usage ledger: disabled for this run; requests are unaffected")
			return
		}
		store, storeDir = opened, dir
		log.Infof("usage ledger: recording tagged requests in %s", dir)
	}
	store.SetRetentionDays(settings.RetentionDays)
}

// Current reports whether the ledger is enabled and returns its store, which is
// nil when the enabled ledger could not be opened.
func Current() (*Store, bool) {
	stateMu.RLock()
	defer stateMu.RUnlock()
	return store, enabled
}

// resolveDir picks request-ledger.dir, then $WRITABLE_PATH/usage-ledger, then
// usage-ledger inside the auth directory.
func resolveDir(cfg *config.Config) (string, error) {
	if dir := strings.TrimSpace(cfg.RequestLedger.Dir); dir != "" {
		return util.ResolveAuthDir(dir)
	}
	if base := util.WritablePath(); base != "" {
		return filepath.Join(base, "usage-ledger"), nil
	}
	authDir, errAuthDir := util.ResolveAuthDir(cfg.AuthDir)
	if errAuthDir != nil {
		return "", errAuthDir
	}
	return filepath.Join(authDir, "usage-ledger"), nil
}

type ledgerPlugin struct{}

// HandleUsage appends records of tagged requests. Failures are logged and never
// reach the request that produced the record.
func (ledgerPlugin) HandleUsage(_ context.Context, record coreusage.Record) {
	if !coreusage.ValidAttributionValue(record.UsageTag) {
		return
	}
	current, _ := Current()
	if current == nil {
		return
	}
	if !coreusage.ValidAttributionValue(record.AgentID) {
		record.AgentID = ""
	}
	if !coreusage.ValidAttributionValue(record.ParentAgentID) {
		record.ParentAgentID = ""
	}
	if _, errAppend := current.AppendRecord(record); errAppend != nil {
		log.WithError(errAppend).Warn("usage ledger: record dropped")
	}
}
