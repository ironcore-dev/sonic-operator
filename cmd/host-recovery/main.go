// SPDX-License-Identifier: Apache-2.0
// The host recovery binary is independently installed from the agent. Its local
// systemd timer remains operational when the agent or cluster connection stops.
// Every run recovers expired management transactions and, when the recovery
// configuration names a transaction journal, is one pass of the independent
// rollback watchdog of the agent's transaction engine.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"log"
	"os"
	"time"

	"github.com/kubermatic-labs/sonic-operator/internal/agent/host"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/releaseinfo"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/sonic"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/txn"
	"github.com/kubermatic-labs/sonic-operator/internal/version"
)

func main() {
	if releaseinfo.PrintRequested() || version.PrintRequested("sonic-operator-host-recovery") {
		return
	}
	boot := flag.Bool("apply-boot-mac", false, "Apply only the typed persisted management MAC at local interface startup")
	check := flag.Bool("check-installation", false, "Read-only local immutable installation qualification")
	imported := flag.String("apply-imported-boot-mac", "", "Apply a qualified fixed imported boot adapter")
	flag.Parse()
	if flag.NArg() != 0 || (*check && (*boot || *imported != "")) || (*boot && *imported != "") {
		log.Fatal("invalid local recovery mode")
	}
	if os.Geteuid() != 0 {
		log.Fatal("host recovery requires root")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	if *boot {
		if (&host.Native{Programs: host.StartPrograms}).ApplyBootMAC(ctx) != nil {
			log.Fatal("management boot MAC could not be verified")
		}
		return
	}
	cfg, err := host.ReadRecoveryConfig()
	if err != nil {
		log.Fatal("host recovery configuration unavailable")
	}
	if *check {
		if _, err := (&host.Native{}).InstallationReceipt(false); err != nil {
			log.Fatal("host installation storage unavailable")
		}
	}
	m, err := sonic.NewSonicRedisAgent(cfg.RedisAddress)
	if err != nil {
		log.Fatal("host recovery backend unavailable")
	}
	n, err := host.NewRecoveryNative(cfg, m)
	if err != nil {
		log.Fatal("host recovery journal unavailable")
	}
	// The recovery runs on the host, where its programs are: it starts
	// them as before instead of the agent's D-Bus, netlink and Docker API.
	n.Programs = host.StartPrograms
	if *check {
		if _, ok := host.FleetLayout(cfg); !ok {
			log.Fatal("unqualified recovery layout")
		}
		p, err := n.QualifyInstalledProfile(ctx)
		if err != nil || n.VerifyRecoveryUnits(ctx) != nil || n.QualifyImportedAdoption(ctx, p) != nil {
			log.Fatal("host installation qualification failed")
		}
		r, err := n.InstallationReceipt(false)
		if err != nil {
			log.Fatal("host installation identity unavailable")
		}
		_ = json.NewEncoder(os.Stdout).Encode(host.PublicInstallationCheck(r))
		return
	}
	if *imported != "" {
		if n.ApplyImportedBootMAC(ctx, *imported) != nil {
			log.Fatal("imported boot MAC could not be verified")
		}
		return
	}
	e, err := host.NewEngine(cfg.JournalDir, n)
	if err != nil {
		log.Fatal("host recovery journal unavailable")
	}
	failed := false
	if e.RecoverExpired(ctx) != nil {
		log.Print("host management recovery remains pending")
		failed = true
	}
	if cfg.TransactionJournalDir != "" {
		if err := watchTransactions(ctx, cfg.TransactionJournalDir, m, e); err != nil {
			// No heartbeat is written: the agent refuses SwitchConfig
			// transactions until a pass succeeds.
			log.Printf("transaction rollback watchdog over %s (transactionJournalDir of %s) failed; the agent refuses SwitchConfig transactions until a pass succeeds: %v", cfg.TransactionJournalDir, host.RecoveryConfigFile, err)
			failed = true
		}
	}
	if failed {
		os.Exit(1)
	}
}

// watchTransactions is one pass of the independent rollback watchdog: it
// restores the snapshot of a generation that passed its deadline without
// confirmation, with the same journal code and table group drivers as the
// agent (network, and the management and system groups of the host engine
// h), and then refreshes the heartbeat the agent requires before it
// applies.
func watchTransactions(ctx context.Context, dir string, m *sonic.SonicAgent, h *host.Engine) error {
	group, err := m.NetworkTransactionGroup()
	if err != nil {
		return err
	}
	hostGroups, err := h.TransactionGroups()
	if err != nil {
		return err
	}
	engine, err := txn.Open(dir, append([]txn.Group{group}, hostGroups...), txn.Options{})
	if err != nil {
		return err
	}
	_, err = engine.Watch(ctx)
	return err
}
