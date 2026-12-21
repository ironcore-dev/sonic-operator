// SPDX-License-Identifier: Apache-2.0
package artifact

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/kubermatic-labs/sonic-operator/internal/agent/host"
)

// goldenUnitService and goldenUnitTail are common to every generated agent
// unit.
const goldenUnitService = `[Service]
Type=simple
User=root
Group=root
UMask=0077
RuntimeDirectory=sonic-operator-agent
RuntimeDirectoryMode=0700
Environment=GOMEMLIMIT=384MiB
MemoryHigh=512M
MemoryMax=768M
`

const goldenUnitTail = `Restart=always
RestartSec=3
[Install]
WantedBy=multi-user.target
`

// goldenLegacyUnit is the unit earlier releases generated for a managed agent
// with network writes and the host guard. Switches run it today: a unit
// without the transaction options must stay byte for byte the same, or every
// switch would see a changed AgentUnit and restart its agent.
const goldenLegacyUnit = `[Unit]
Description=SONiC operator agent
After=network.target sonic-operator-artifact-supervisor.service
` + goldenUnitService + `ExecStart=/usr/local/sbin/sonic-operator-agent --bind-address=0.0.0.0 --port=50051 --read-only=false --tls-cert-file=/etc/sonic-operator-agent/tls.crt --tls-key-file=/etc/sonic-operator-agent/tls.key --tls-client-ca-file=/etc/sonic-operator-agent/ca.crt --allow-authoritative-vlans=false --vlan-authority-journal-dir=/host/sonic-operator-vlan-journal --allow-breakout=false --breakout-journal-dir=/host/sonic-operator-breakout-journal --allow-network-config=true --network-journal-dir=/host/sonic-operator-network-journal --allow-frr-migration=false --allow-traffic-policy=false --allow-redundancy=false --allow-artifacts=true --artifact-reservation-v1=true --allow-host-config=true --host-journal-dir=/host/sonic-operator-host-journal
` + goldenUnitTail

// goldenLegacyUnitSHA256 is the digest of the unit the generator of the
// previous release produced for legacyManagedOptions.
const goldenLegacyUnitSHA256 = "89f4081db69e298a6697d6d39027761ae3f845881429451b4e2193ae3b5bf93e"

// goldenTransactionUnit is the unit of a managed agent that runs SwitchConfig
// generations through the transaction engine.
const goldenTransactionUnit = `[Unit]
Description=SONiC operator agent
After=network.target sonic-operator-artifact-supervisor.service
RequiresMountsFor=/host
` + goldenUnitService + `ExecStartPre=/bin/mkdir -p -m 0700 /host/sonic-operator-switchconfig-ownership
ExecStart=/usr/local/sbin/sonic-operator-agent --bind-address=0.0.0.0 --port=50051 --read-only=false --tls-cert-file=/etc/sonic-operator-agent/tls.crt --tls-key-file=/etc/sonic-operator-agent/tls.key --tls-client-ca-file=/etc/sonic-operator-agent/ca.crt --allow-authoritative-vlans=false --vlan-authority-journal-dir=/host/sonic-operator-vlan-journal --allow-breakout=false --breakout-journal-dir=/host/sonic-operator-breakout-journal --allow-network-config=true --network-journal-dir=/host/sonic-operator-network-journal --allow-frr-migration=false --allow-traffic-policy=true --allow-redundancy=false --allow-artifacts=true --artifact-reservation-v1=true --allow-host-config=false --host-journal-dir=/host/sonic-operator-host-journal --switchconfig-transactions=true --transaction-journal-dir=/host/sonic-operator-transaction-journal --switchconfig-ownership-file=/host/sonic-operator-switchconfig-ownership/ownership.json --sonic-container-socket=/var/run/docker.sock --write-ceiling=base,network,traffic-policy,artifacts
` + goldenUnitTail

func legacyManagedOptions() AgentOptions {
	return AgentOptions{BindAddress: "0.0.0.0", Port: 50051, Network: true, Artifacts: true, HostGuard: true, HostConfig: true}
}

func transactionOptions() AgentOptions {
	return AgentOptions{BindAddress: "0.0.0.0", Port: 50051, Network: true, TrafficPolicy: true, Artifacts: true, HostGuard: true, Transactions: true, Ownership: true, ContainerAccess: true, WriteCeiling: []string{"artifacts", "network", "traffic-policy", "base"}}
}

func TestAgentUnitWithoutNewOptionsIsUnchanged(t *testing.T) {
	unit, err := AgentUnit(legacyManagedOptions())
	if err != nil {
		t.Fatal(err)
	}
	if string(unit) != goldenLegacyUnit {
		t.Fatalf("unit without the transaction options changed:\n%s", unit)
	}
	if Digest(unit) != goldenLegacyUnitSHA256 {
		t.Fatalf("unit digest changed: %s", Digest(unit))
	}
	// Explicitly unset (false, nil) options render nothing either.
	o := legacyManagedOptions()
	o.Transactions, o.Ownership, o.ContainerAccess, o.WriteCeiling = false, false, false, nil
	if again, _ := AgentUnit(o); !bytes.Equal(again, unit) {
		t.Fatal("unset options changed the unit")
	}
	// Bundle identity of a declaration without the new options is unchanged:
	// the fields are omitted from its JSON.
	data, err := json.Marshal(o)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"switchConfig", "writeCeiling", "sonicContainer"} {
		if strings.Contains(string(data), field) {
			t.Fatalf("unset option %s is serialized into the bundle identity: %s", field, data)
		}
	}
}

func TestAgentUnitRunsTransactionEngine(t *testing.T) {
	unit, err := AgentUnit(transactionOptions())
	if err != nil {
		t.Fatal(err)
	}
	if string(unit) != goldenTransactionUnit {
		t.Fatalf("transaction unit:\n%s\nwant:\n%s", unit, goldenTransactionUnit)
	}
	// Every switch path is fixed and on /host, which survives an image change.
	for _, p := range []string{host.FleetTransactionJournalDir, OwnershipDir, OwnershipFile} {
		if !strings.HasPrefix(p, "/host/") {
			t.Fatalf("durable path %s is not on /host", p)
		}
	}
}

func TestAgentUnitRejectsInvalidTransactionOptions(t *testing.T) {
	for name, change := range map[string]func(*AgentOptions){
		"transactions without network":     func(o *AgentOptions) { o.Network, o.TrafficPolicy, o.WriteCeiling = false, false, nil },
		"transactions read-only":           func(o *AgentOptions) { o.ReadOnly, o.WriteCeiling = true, nil },
		"transactions without host guard":  func(o *AgentOptions) { o.HostGuard = false },
		"transactions without network cap": func(o *AgentOptions) { o.WriteCeiling = []string{"base", "artifacts"} },
		"transactions without base cap":    func(o *AgentOptions) { o.WriteCeiling = []string{"network", "artifacts"} },
		"ownership without transactions":   func(o *AgentOptions) { o.Transactions = false },
		"ceiling wider than options":       func(o *AgentOptions) { o.WriteCeiling = append(o.WriteCeiling, "breakout") },
		"ceiling with reboot":              func(o *AgentOptions) { o.WriteCeiling = append(o.WriteCeiling, "reboot") },
		"ceiling with unknown group":       func(o *AgentOptions) { o.WriteCeiling = append(o.WriteCeiling, "everything") },
		"ceiling with duplicate group":     func(o *AgentOptions) { o.WriteCeiling = append(o.WriteCeiling, "base") },
		"ceiling observe-only":             func(o *AgentOptions) { o.WriteCeiling = []string{"observe-only"} },
		"ceiling empty":                    func(o *AgentOptions) { o.WriteCeiling = []string{} },
		"ceiling injects flags": func(o *AgentOptions) {
			o.WriteCeiling = []string{"base", "network --allow-transactions-without-watchdog"}
		},
		"ceiling injects a group list":      func(o *AgentOptions) { o.WriteCeiling = []string{"base,network"} },
		"ceiling injects unit lines":        func(o *AgentOptions) { o.WriteCeiling = []string{"base\nExecStart=/bin/sh"} },
		"ceiling group without requirement": func(o *AgentOptions) { o.WriteCeiling = []string{"base", "traffic-policy", "artifacts"} },
	} {
		t.Run(name, func(t *testing.T) {
			o := transactionOptions()
			change(&o)
			if unit, err := AgentUnit(o); err == nil {
				t.Fatalf("accepted:\n%s", unit)
			}
		})
	}
	// Each option alone is valid where its prerequisites hold.
	o := legacyManagedOptions()
	o.ContainerAccess = true
	if _, err := AgentUnit(o); err != nil {
		t.Fatalf("container access alone: %v", err)
	}
	o = legacyManagedOptions()
	o.WriteCeiling = []string{"base", "artifacts"}
	if _, err := AgentUnit(o); err != nil {
		t.Fatalf("narrowing ceiling: %v", err)
	}
}

func TestBundleRequiresFleetHostV2ForTransactions(t *testing.T) {
	o := transactionOptions()
	b := testBundle()
	b.Agent = &o
	if err := b.Validate(false); err == nil || !strings.Contains(err.Error(), "journalLayout FleetHostV2") {
		t.Fatalf("transactions without the host recovery baseline: %v", err)
	}
	// FleetHostV1's watchdog does not watch the transaction journal.
	b, _ = bootstrapFixture(t)
	b.Bootstrap.HostRecovery = hostBootstrapFixture(t)
	b.Agent = &o
	if err := b.Validate(false); err == nil || !strings.Contains(err.Error(), "journalLayout FleetHostV2") || !strings.Contains(err.Error(), "cannot enable transactions in place") {
		t.Fatalf("transactions on FleetHostV1: %v", err)
	}
	b, _ = hostBootstrapV2Fixture(t)
	b.Agent = &o
	if err := b.Validate(false); err != nil {
		t.Fatalf("transactions on FleetHostV2: %v", err)
	}
	// Without transactions either layout is valid.
	legacy := legacyManagedOptions()
	b.Agent = &legacy
	if err := b.Validate(false); err != nil {
		t.Fatalf("FleetHostV2 without transactions: %v", err)
	}
}

func TestReleaseFloorRecognisesTransactionUnit(t *testing.T) {
	unit, err := AgentUnit(transactionOptions())
	if err != nil {
		t.Fatal(err)
	}
	o, err := releaseAgentOptions(unit)
	if err != nil {
		t.Fatalf("generated transaction unit is not protected for rollback: %v", err)
	}
	want := transactionOptions()
	want.WriteCeiling = []string{"base", "network", "traffic-policy", "artifacts"}
	if !reflect.DeepEqual(o, want) {
		t.Fatalf("parsed options %+v, want %+v", o, want)
	}
	if _, err := releaseAgentOptions([]byte(goldenLegacyUnit)); err != nil {
		t.Fatalf("legacy unit: %v", err)
	}
	for _, moved := range []string{
		strings.Replace(string(unit), "--transaction-journal-dir="+host.FleetTransactionJournalDir, "--transaction-journal-dir=/var/lib/sonic-operator-txn", 1),
		strings.Replace(string(unit), "--switchconfig-ownership-file="+OwnershipFile, "--switchconfig-ownership-file=/var/lib/ownership.json", 1),
		strings.Replace(string(unit), "--sonic-container-socket="+ContainerSocket, "--sonic-container-socket=/tmp/docker.sock", 1),
		strings.Replace(string(unit), " --write-ceiling=base,network,traffic-policy,artifacts", " --write-ceiling=base,network,traffic-policy", 1),
		strings.Replace(string(unit), "--switchconfig-transactions=true", "--switchconfig-transactions=true --allow-transactions-without-watchdog", 1),
	} {
		if _, err := releaseAgentOptions([]byte(moved)); err == nil {
			t.Fatalf("accepted unit that is not generated:\n%s", moved)
		}
	}
}

func TestAgentUnitTransitionKeepsTransactionJournal(t *testing.T) {
	next := transactionOptions()
	current, _ := AgentUnit(next)
	if err := agentUnitTransition(&next, current); err != nil {
		t.Fatalf("same unit: %v", err)
	}
	legacy := legacyManagedOptions()
	if err := agentUnitTransition(&next, []byte(goldenLegacyUnit)); err != nil {
		t.Fatalf("enabling transactions: %v", err)
	}
	// Turning the engine off keeps the journal where it is; the writer fence
	// refuses while a transaction is in flight.
	if err := agentUnitTransition(&legacy, current); err != nil {
		t.Fatalf("disabling transactions: %v", err)
	}
	for _, hand := range []string{
		"ExecStart=/usr/local/sbin/sonic-operator-agent --transaction-journal-dir=/var/lib/sonic-operator-txn --switchconfig-transactions=true",
		"ExecStart=/usr/local/sbin/sonic-operator-agent --switchconfig-ownership-file=/var/lib/sonic-operator/ownership.json",
	} {
		if err := agentUnitTransition(&next, []byte(hand)); err == nil || !strings.Contains(err.Error(), "move the agent to the fixed path by hand") {
			t.Fatalf("unit with a journal at another path replaced: %v", err)
		}
	}
	narrowed := transactionOptions()
	narrowed.WriteCeiling = []string{"base", "network"}
	if err := agentUnitTransition(&narrowed, current); err == nil || !strings.Contains(err.Error(), "writeCeiling must include artifacts") {
		t.Fatalf("ceiling without artifacts accepted: %v", err)
	}
}

// The rollback watchdog of the FleetHostV2 host recovery baseline must watch
// the journal the generated unit names, and the unit's own directories must
// not overlap any fleet journal.
func TestTransactionJournalMatchesFleetWatchdog(t *testing.T) {
	fleet, err := host.FleetRecoveryConfigFor(host.FleetLayoutV2)
	if err != nil {
		t.Fatal(err)
	}
	unit, err := AgentUnit(transactionOptions())
	if err != nil {
		t.Fatal(err)
	}
	if fleet.TransactionJournalDir == "" || !strings.Contains(string(unit), " --transaction-journal-dir="+fleet.TransactionJournalDir+" ") {
		t.Fatalf("FleetHostV2 watchdog watches %q; the generated agent unit:\n%s", fleet.TransactionJournalDir, unit)
	}
	if err := host.ValidateJournalPaths(fleet.JournalDir, fleet.VLANJournalDir, fleet.BreakoutJournalDir, fleet.NetworkJournalDir, fleet.TransactionJournalDir, OwnershipDir); err != nil {
		t.Fatal("ownership directory overlaps a fleet journal")
	}
}
