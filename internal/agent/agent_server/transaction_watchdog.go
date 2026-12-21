// SPDX-License-Identifier: Apache-2.0

package agent_server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/kubermatic-labs/sonic-operator/internal/agent/host"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/txn"
)

// readInstalledRecoveryConfig reads the installed recovery configuration of
// the rollback watchdog. A missing file is reported as os.ErrNotExist.
func readInstalledRecoveryConfig() (host.RecoveryConfig, error) {
	if _, err := os.Lstat(host.RecoveryConfigFile); err != nil {
		return host.RecoveryConfig{}, err
	}
	return host.ReadRecoveryConfig()
}

// installedWatchdog is the agent's view of the independent rollback
// watchdog. Before it reads the heartbeat it checks that the installed
// watchdog's configuration passes over this agent's transaction journal, so
// that a switch whose watchdog cannot watch it (a host bootstrap with the
// FleetHostV1 layout, another directory) is refused with the cause and the
// fix, not with a heartbeat that never appears. Every check runs again for
// every generation, and every failure is a refusal.
type installedWatchdog struct {
	*txn.HeartbeatWatchdog
	// config reads the installed recovery configuration.
	config func() (host.RecoveryConfig, error)
}

// Ready implements txn.Watchdog.
func (w *installedWatchdog) Ready(ctx context.Context) error {
	if err := w.installed(); err != nil {
		return err
	}
	return w.HeartbeatWatchdog.Ready(ctx)
}

// Arm implements txn.Watchdog.
func (w *installedWatchdog) Arm(ctx context.Context, e txn.Entry) error {
	if err := w.installed(); err != nil {
		return err
	}
	return w.HeartbeatWatchdog.Arm(ctx, e)
}

func (w *installedWatchdog) installed() error {
	cfg, err := w.config()
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("no rollback watchdog is installed (%s does not exist): bootstrap the host recovery with journalLayout %s (SwitchArtifact spec.bootstrap.hostRecovery), which watches %s", host.RecoveryConfigFile, host.FleetLayoutV2, host.FleetTransactionJournalDir)
	}
	if err != nil {
		return fmt.Errorf("the rollback watchdog's configuration %s cannot be read safely (it must be a valid JSON file owned by root with mode 0600): %w", host.RecoveryConfigFile, err)
	}
	if cfg.TransactionJournalDir == "" {
		if layout, ok := host.FleetLayout(cfg); ok {
			return fmt.Errorf("the rollback watchdog does not watch the transaction journal: this switch's host recovery was bootstrapped with journalLayout %s, which has none; SwitchConfig transactions need journalLayout %s, and a layout does not change in place (see the independent rollback watchdog in docs/usage/agent.md)", layout, host.FleetLayoutV2)
		}
		return fmt.Errorf("the rollback watchdog does not watch the transaction journal: %s sets no transactionJournalDir; set it to this agent's --transaction-journal-dir %s", host.RecoveryConfigFile, w.Dir)
	}
	if filepath.Clean(cfg.TransactionJournalDir) != filepath.Clean(w.Dir) {
		return fmt.Errorf("the rollback watchdog watches the transaction journal %s (%s), not this agent's --transaction-journal-dir %s; start the agent with --transaction-journal-dir=%s", cfg.TransactionJournalDir, host.RecoveryConfigFile, w.Dir, cfg.TransactionJournalDir)
	}
	return nil
}
