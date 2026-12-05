package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRequestLedgerConfigV8Path(t *testing.T) {
	for name, tc := range map[string]struct {
		yaml string
		want RequestLedgerConfig
	}{
		"default": {"config-version: 8\nport: 8317\n", RequestLedgerConfig{RetentionDays: 30}},
		"enabled": {
			"config-version: 8\nport: 8317\nobservability:\n  usage:\n    request-ledger:\n      enabled: true\n      retention-days: 7\n      dir: /tmp/ledger\n",
			RequestLedgerConfig{Enabled: true, RetentionDays: 7, Dir: "/tmp/ledger"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(tc.yaml), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadConfig(path)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.RequestLedger != tc.want {
				t.Fatalf("RequestLedger = %+v, want %+v", cfg.RequestLedger, tc.want)
			}
		})
	}
}
