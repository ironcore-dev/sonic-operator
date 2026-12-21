// SPDX-License-Identifier: Apache-2.0

package agent_server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	agenterrors "github.com/kubermatic-labs/sonic-operator/internal/agent/errors"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/host"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/txn"
	pb "github.com/kubermatic-labs/sonic-operator/pkg/agent/proto"
)

// The installed watchdog must pass over the agent's transaction journal.
// Every other configuration is a refusal that names the cause, also when
// a heartbeat is present, and none of them writes anything.
func TestSwitchConfigTransactionNeedsWatchdogOfItsJournal(t *testing.T) {
	if _, err := (txn.SystemClock{}).Now(); err != nil {
		t.Skip("no boot clock:", err)
	}
	b := txConfigBackend{&txBackend{applied: map[string]bool{}}}
	dir := filepath.Join(t.TempDir(), "txn")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// One pass of the independent watchdog: a heartbeat is present.
	wd, err := txn.Open(dir, []txn.Group{txGroup{b.txBackend}}, txn.Options{Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wd.Watch(t.Context()); err != nil {
		t.Fatal(err)
	}
	fleetV1 := host.FleetRecoveryConfig()
	ours := fleetV1
	ours.TransactionJournalDir = dir
	other := fleetV1
	other.TransactionJournalDir = "/host/sonic-operator-transaction-journal"
	lab := host.RecoveryConfig{JournalDir: "/var/lib/sonic-operator-host-journal", RedisAddress: "127.0.0.1:6379", NetworkJournalDir: "/var/lib/sonic-operator-network"}
	installed := struct {
		cfg host.RecoveryConfig
		err error
	}{}
	s := &proxyServer{SwitchAgent: b}
	if err := configureTransactions(t.Context(), b, s, transactionOptions{Enabled: true, Dir: dir, Deadline: time.Minute, ConfirmSettle: -1, WatchdogConfig: func() (host.RecoveryConfig, error) { return installed.cfg, installed.err }}); err != nil {
		t.Fatal(err)
	}
	apply := func(connection string) *pb.ApplySwitchConfigResponse {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for {
			out, err := s.ApplySwitchConfig(onConnection(t.Context(), connection), switchConfigRequest([2]string{"VRF", "a"}))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out.GetStatus().GetMessage(), "not recovered") || time.Now().After(deadline) {
				return out
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	for _, c := range []struct {
		name string
		cfg  host.RecoveryConfig
		err  error
		want []string
	}{
		{"not installed", host.RecoveryConfig{}, os.ErrNotExist, []string{"no rollback watchdog is installed", host.RecoveryConfigFile, "FleetHostV2"}},
		{"unreadable", host.RecoveryConfig{}, host.ErrStorage, []string{"cannot be read safely", host.RecoveryConfigFile}},
		{"FleetHostV1", fleetV1, nil, []string{"journalLayout FleetHostV1", "need journalLayout FleetHostV2", "docs/usage/agent.md"}},
		{"no transaction journal", lab, nil, []string{"sets no transactionJournalDir", dir}},
		{"another journal", other, nil, []string{"watches the transaction journal /host/sonic-operator-transaction-journal", "--transaction-journal-dir=/host/sonic-operator-transaction-journal"}},
	} {
		installed.cfg, installed.err = c.cfg, c.err
		out := apply(c.name)
		if out.GetStatus().GetCode() != agenterrors.SERVER_ERROR || len(b.ensured) != 0 {
			t.Fatalf("%s: %+v ensured=%v", c.name, out.GetStatus(), b.ensured)
		}
		for _, w := range c.want {
			if !strings.Contains(out.GetStatus().GetMessage(), w) {
				t.Fatalf("%s: refusal %q does not name %q", c.name, out.GetStatus().GetMessage(), w)
			}
		}
	}
	installed.cfg, installed.err = ours, nil
	out := apply("ours")
	if out.GetStatus().GetCode() != agenterrors.CONFIRMATION_REQUIRED || len(b.ensured) != 1 {
		t.Fatalf("apply with the watchdog of its journal: %+v ensured=%v", out.GetStatus(), b.ensured)
	}
}

// On a switch with the fleet host bootstrap, an agent with SwitchConfig
// transactions requires the watchdog to pass over exactly its transaction
// journal; an agent without them runs beside either fleet layout.
func TestFleetRecoveryConfigOfAgent(t *testing.T) {
	saved := []any{*switchConfigTransactions, *transactionJournalDir, *hostJournalDir, *redisAddr, *vlanAuthorityJournalDir, *breakoutJournalDir, *networkJournalDir}
	t.Cleanup(func() {
		*switchConfigTransactions, *transactionJournalDir, *hostJournalDir = saved[0].(bool), saved[1].(string), saved[2].(string)
		*redisAddr, *vlanAuthorityJournalDir, *breakoutJournalDir, *networkJournalDir = saved[3].(string), saved[4].(string), saved[5].(string), saved[6].(string)
	})
	v1 := host.FleetRecoveryConfig()
	v2, err := host.FleetRecoveryConfigFor(host.FleetLayoutV2)
	if err != nil {
		t.Fatal(err)
	}
	*hostJournalDir, *redisAddr, *vlanAuthorityJournalDir, *breakoutJournalDir, *networkJournalDir = v1.JournalDir, v1.RedisAddress, v1.VLANJournalDir, v1.BreakoutJournalDir, v1.NetworkJournalDir
	for _, c := range []struct {
		name         string
		transactions bool
		dir          string
		installed    host.RecoveryConfig
		ok           bool
	}{
		{"V1 without transactions", false, "", v1, true},
		{"V2 without transactions", false, "", v2, true},
		{"V2 with its journal", true, host.FleetTransactionJournalDir, v2, true},
		{"V1 with transactions", true, host.FleetTransactionJournalDir, v1, false},
		{"V2 with another journal", true, "/var/lib/sonic-operator-txn", v2, false},
	} {
		*switchConfigTransactions, *transactionJournalDir = c.transactions, c.dir
		if got := fleetRecoveryConfigOfAgent(c.installed) == c.installed; got != c.ok {
			t.Fatalf("%s: accepted %t, want %t", c.name, got, c.ok)
		}
	}
	// Every other journal must still match.
	*switchConfigTransactions, *transactionJournalDir = false, ""
	*networkJournalDir = "/var/lib/sonic-operator-network"
	if fleetRecoveryConfigOfAgent(v2) == v2 {
		t.Fatal("a different network journal accepted")
	}
}
