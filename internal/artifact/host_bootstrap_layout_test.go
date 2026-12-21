// SPDX-License-Identifier: Apache-2.0
package artifact

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kubermatic-labs/sonic-operator/internal/agent/host"
)

// fleetV2Config is the FleetHostV2 recovery configuration as installed,
// spelled out so that the tests pin its bytes.
func fleetV2Config() []byte {
	return []byte(`{"journalDir":"/host/sonic-operator-host-journal","redisAddress":"127.0.0.1:6379","vlanJournalDir":"/host/sonic-operator-vlan-journal","breakoutJournalDir":"/host/sonic-operator-breakout-journal","networkJournalDir":"/host/sonic-operator-network-journal","transactionJournalDir":"/host/sonic-operator-transaction-journal"}`)
}

const fleetTransactionJournal = "host/sonic-operator-transaction-journal"

func hostBootstrapV2Fixture(t *testing.T) (Bundle, string) {
	t.Helper()
	b, root := bootstrapFixture(t)
	b.Bootstrap.HostRecovery = hostBootstrapFixture(t)
	b.Agent = &AgentOptions{BindAddress: "0.0.0.0", Port: 50051, HostGuard: true}
	b.Bootstrap.HostRecovery.Binary = b.Bootstrap.Supervisor
	b.Bootstrap.HostRecovery.BinarySHA256 = b.Bootstrap.SupervisorSHA256
	b.Bootstrap.HostRecovery.JournalLayout = "FleetHostV2"
	b.Bootstrap.HostRecovery.ConfigSHA256 = Digest(fleetV2Config())
	return b, root
}

func TestHostBootstrapLayoutValidation(t *testing.T) {
	v1, _ := host.EncodeRecoveryConfig(host.FleetRecoveryConfig())
	for name, c := range map[string]struct {
		layout, config string
		ok             bool
	}{
		"FleetHostV1":               {"FleetHostV1", Digest(v1), true},
		"FleetHostV2":               {"FleetHostV2", Digest(fleetV2Config()), true},
		"V1 layout with V2 config":  {"FleetHostV1", Digest(fleetV2Config()), false},
		"V2 layout with V1 config":  {"FleetHostV2", Digest(v1), false},
		"unknown layout":            {"FleetHostV3", Digest(fleetV2Config()), false},
		"V2 layout, foreign config": {"FleetHostV2", Digest([]byte(`{"transactionJournalDir":"/var/lib/sonic-operator-txn"}`)), false},
	} {
		t.Run(name, func(t *testing.T) {
			h := hostBootstrapFixture(t)
			h.JournalLayout, h.ConfigSHA256 = c.layout, c.config
			if err := h.Validate(true); (err == nil) != c.ok {
				t.Fatalf("validation: %v, want ok=%t", err, c.ok)
			}
		})
	}
}

// FleetHostV2 installs the configuration that names the transaction journal
// and creates that journal as a private directory on /host, so that the
// installed watchdog passes over it from its first run.
func TestHostBootstrapFleetHostV2InstallsTransactionJournal(t *testing.T) {
	b, root := hostBootstrapV2Fixture(t)
	if err := EnsureHostBootstrap(t.Context(), root, b, &hostInstallFence{}, func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	installed, err := os.ReadFile(filepath.Join(root, host.RecoveryConfigFile))
	if err != nil || !bytes.Equal(installed, fleetV2Config()) {
		t.Fatalf("installed configuration %s %v", installed, err)
	}
	info, err := os.Lstat(filepath.Join(root, fleetTransactionJournal))
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
		t.Fatalf("transaction journal %v %v", info, err)
	}
	read := func(path string) ([]byte, error) { return os.ReadFile(filepath.Join(root, path)) }
	if _, err := host.CheckInstallationReceipt(read, true); err != nil {
		t.Fatal(err)
	}
	// Again with the same declaration: nothing to change.
	if err := EnsureHostBootstrap(t.Context(), root, b.WithoutContent(), &hostInstallFence{}, func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
}

// A switch keeps the layout it was bootstrapped with. A declaration of the
// other layout is refused with both layouts named, and nothing changes.
func TestHostBootstrapLayoutCannotChangeInPlace(t *testing.T) {
	b, root := hostBootstrapV2Fixture(t)
	v1 := b
	h := *b.Bootstrap.HostRecovery
	s := *b.Bootstrap
	v1.Bootstrap = &s
	v1.Bootstrap.HostRecovery = &h
	cfg, _ := host.EncodeRecoveryConfig(host.FleetRecoveryConfig())
	h.JournalLayout, h.ConfigSHA256 = "FleetHostV1", Digest(cfg)
	if err := EnsureHostBootstrap(t.Context(), root, v1, &hostInstallFence{}, func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(filepath.Join(root, host.RecoveryReceiptFile))
	activated := false
	err := EnsureHostBootstrap(t.Context(), root, b, &hostInstallFence{}, func(context.Context) error { activated = true; return nil })
	if err == nil || activated || !strings.Contains(err.Error(), "bootstrapped with FleetHostV1") || !strings.Contains(err.Error(), "declares FleetHostV2") {
		t.Fatalf("layout change in place: %v (activated %t)", err, activated)
	}
	after, _ := os.ReadFile(filepath.Join(root, host.RecoveryReceiptFile))
	installed, _ := os.ReadFile(filepath.Join(root, host.RecoveryConfigFile))
	if !bytes.Equal(before, after) || !bytes.Equal(installed, cfg) {
		t.Fatal("refused layout change modified the installation")
	}
	if _, err := os.Lstat(filepath.Join(root, fleetTransactionJournal)); !os.IsNotExist(err) {
		t.Fatal("refused layout change created the transaction journal:", err)
	}
}

// An existing transaction journal directory that the watchdog and the agent
// would refuse (not private) is refused before anything is installed.
func TestHostBootstrapRefusesSharedTransactionJournal(t *testing.T) {
	b, root := hostBootstrapV2Fixture(t)
	if err := os.MkdirAll(filepath.Join(root, fleetTransactionJournal), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(root, fleetTransactionJournal), 0750); err != nil {
		t.Fatal(err)
	}
	activated := false
	err := EnsureHostBootstrap(t.Context(), root, b, &hostInstallFence{}, func(context.Context) error { activated = true; return nil })
	if err == nil || activated || !strings.Contains(err.Error(), "/host/sonic-operator-transaction-journal") {
		t.Fatalf("shared transaction journal: %v (activated %t)", err, activated)
	}
	for _, p := range []string{host.RecoveryReceiptFile, host.RecoveryConfigFile} {
		if _, err := os.Lstat(filepath.Join(root, p)); !os.IsNotExist(err) {
			t.Fatalf("%s written: %v", p, err)
		}
	}
	// An existing private journal, with its entries, is adopted as it is.
	if err := os.Chmod(filepath.Join(root, fleetTransactionJournal), 0700); err != nil {
		t.Fatal(err)
	}
	journal, _ := json.Marshal(map[string]any{"version": 1})
	if err := os.WriteFile(filepath.Join(root, fleetTransactionJournal, "journal.json"), journal, 0600); err != nil {
		t.Fatal(err)
	}
	if err := EnsureHostBootstrap(t.Context(), root, b, &hostInstallFence{}, func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if kept, _ := os.ReadFile(filepath.Join(root, fleetTransactionJournal, "journal.json")); !bytes.Equal(kept, journal) {
		t.Fatal("existing transaction journal changed")
	}
}
