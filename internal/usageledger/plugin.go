package usageledger

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/usageattempt"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	log "github.com/sirupsen/logrus"
)

func init() {
	coreusage.RegisterPlugin(ledgerPlugin{})
}

var (
	// configureMu serializes Configure; stateMu guards the published state and is
	// never held while a store is opened or closed, so usage delivery is not stalled.
	configureMu sync.Mutex
	stateMu     sync.RWMutex
	// enabled mirrors request-ledger.enabled; store is nil when disabled or when
	// opening the ledger directory failed.
	enabled  bool
	storeDir string
	store    *Store

	dropMu       sync.Mutex
	dropLoggedAt time.Time
	dropCount    int
)

// dropLogInterval limits how often a persistent append failure is logged.
const dropLogInterval = time.Minute

var errUnavailable = errors.New("usage ledger: store unavailable")

// Configure applies the request-ledger settings, opening, reopening or closing the
// store as needed. It is safe to call on every config reload.
func Configure(cfg *config.Config) {
	configureMu.Lock()
	defer configureMu.Unlock()
	var settings config.RequestLedgerConfig
	if cfg != nil {
		settings = cfg.RequestLedger
	}
	dir, errDir := "", error(nil)
	if settings.Enabled {
		dir, errDir = resolveDir()
	}
	current, currentDir := Current()
	if current != nil && (!settings.Enabled || errDir != nil || dir != currentDir) {
		setState(nil, "", settings.Enabled)
		if errClose := current.Close(); errClose != nil {
			log.WithError(errClose).Warn("usage ledger: close store")
		}
		current = nil
	}
	if !settings.Enabled {
		setState(nil, "", false)
		return
	}
	if errDir != nil {
		setState(nil, "", true)
		log.WithError(errDir).Error("usage ledger: disabled for this run; requests are unaffected")
		return
	}
	if current == nil {
		opened, errOpen := Open(dir, settings.RetentionDays, nil)
		if errOpen != nil {
			setState(nil, "", true)
			log.WithError(errOpen).Error("usage ledger: disabled for this run; requests are unaffected")
			return
		}
		current = opened
		log.Infof("usage ledger: recording tagged requests in %s", dir)
	}
	current.SetRetentionDays(settings.RetentionDays)
	setState(current, dir, true)
}

func setState(s *Store, dir string, on bool) {
	stateMu.Lock()
	store, storeDir, enabled = s, dir, on
	stateMu.Unlock()
}

// Current returns the open store and its directory; the store is nil when the
// ledger is disabled or could not be opened.
func Current() (*Store, string) {
	stateMu.RLock()
	defer stateMu.RUnlock()
	return store, storeDir
}

// State returns the open store and whether request-ledger.enabled is set, read
// together so a concurrent reload cannot mix two configurations.
func State() (*Store, bool) {
	stateMu.RLock()
	defer stateMu.RUnlock()
	return store, enabled
}

// Enabled reports whether request-ledger.enabled is set.
func Enabled() bool {
	stateMu.RLock()
	defer stateMu.RUnlock()
	return enabled
}

// resolveDir keeps the ledger with the proxy's writable state outside any checkout
// or credential mirror: $WRITABLE_PATH/usage-ledger, else the user's state
// directory. An auth directory is avoided because database and object stores
// rebuild it on start.
func resolveDir() (string, error) {
	if base := util.WritablePath(); base != "" {
		return filepath.Join(base, "usage-ledger"), nil
	}
	base, errState := userStateDir()
	if errState != nil {
		return "", errState
	}
	return filepath.Join(base, "cli-proxy-api", "usage-ledger"), nil
}

// userStateDir follows the XDG base directory spec on Unix, uses %LocalAppData%
// on Windows and the user configuration directory on macOS.
func userStateDir() (string, error) {
	if dir := os.Getenv("XDG_STATE_HOME"); filepath.IsAbs(dir) {
		return dir, nil
	}
	switch runtime.GOOS {
	case "windows":
		// %LocalAppData%: machine-local, unlike the roaming configuration directory.
		return os.UserCacheDir()
	case "darwin", "ios", "plan9":
		return os.UserConfigDir()
	}
	home, errHome := os.UserHomeDir()
	if errHome != nil {
		return "", errHome
	}
	return filepath.Join(home, ".local", "state"), nil
}

type ledgerPlugin struct{}

// HandleUsage appends records of tagged requests. Failures are logged and never
// reach the request that produced the record.
func (ledgerPlugin) HandleUsage(ctx context.Context, record coreusage.Record) {
	if !coreusage.ValidAttributionValue(record.UsageTag) || !Enabled() {
		return
	}
	if !coreusage.ValidAttributionValue(record.AgentID) {
		record.AgentID = ""
	}
	if !coreusage.ValidAttributionValue(record.ParentAgentID) {
		record.ParentAgentID = ""
	}
	// A row is appended once its attempt has ended, so it can report a client
	// abort and the end time. Records of an untracked or websocket attempt are
	// appended at once.
	usageattempt.AfterEnd(ctx, func(outcome usageattempt.Outcome) {
		appendRecord(record, outcome)
	})
}

func appendRecord(record coreusage.Record, outcome usageattempt.Outcome) {
	if outcome.Aborted && !record.Failed {
		// The client left before the response finished; usage accounting keeps its
		// own classification, but the ledger reports the attempt as aborted.
		record.Failed = true
		record.Fail = coreusage.Failure{}
	}
	current, _ := Current()
	if current == nil {
		logDroppedRecord(errUnavailable)
		return
	}
	if _, errAppend := current.append(record, outcome.EndedAt); errAppend != nil {
		logDroppedRecord(errAppend)
	}
}

// logDroppedRecord logs the first failure and then at most one summary per interval.
func logDroppedRecord(err error) {
	dropMu.Lock()
	defer dropMu.Unlock()
	dropCount++
	now := time.Now()
	if !dropLoggedAt.IsZero() && now.Sub(dropLoggedAt) < dropLogInterval {
		return
	}
	log.WithError(err).WithField("dropped", dropCount).Warn("usage ledger: records dropped")
	dropLoggedAt, dropCount = now, 0
}
