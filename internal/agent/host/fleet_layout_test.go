// SPDX-License-Identifier: Apache-2.0
package host

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// fleetV2ConfigForTest is the FleetHostV2 configuration, spelled out so that
// the tests pin the layout's paths and do not derive them from the code under
// test.
func fleetV2ConfigForTest() RecoveryConfig {
	return RecoveryConfig{JournalDir: "/host/sonic-operator-host-journal", RedisAddress: "127.0.0.1:6379", VLANJournalDir: "/host/sonic-operator-vlan-journal", BreakoutJournalDir: "/host/sonic-operator-breakout-journal", NetworkJournalDir: "/host/sonic-operator-network-journal", TransactionJournalDir: "/host/sonic-operator-transaction-journal"}
}

// The fleet layouts are exactly FleetHostV1 and FleetHostV2; FleetHostV2's
// transaction journal is on /host, which survives a change of the SONiC
// image.
func TestFleetLayoutsAreFixed(t *testing.T) {
	v2 := fleetV2ConfigForTest()
	if _, err := EncodeRecoveryConfig(v2); err != nil {
		t.Fatal("FleetHostV2 configuration refused:", err)
	}
	if _, err := EncodeRecoveryConfig(FleetRecoveryConfig()); err != nil {
		t.Fatal("FleetHostV1 configuration refused:", err)
	}
	for layout, want := range map[string]RecoveryConfig{"FleetHostV1": FleetRecoveryConfig(), "FleetHostV2": v2} {
		cfg, err := FleetRecoveryConfigFor(layout)
		if err != nil || cfg != want {
			t.Fatalf("%s: %+v %v", layout, cfg, err)
		}
		if got, ok := FleetLayout(cfg); !ok || got != layout {
			t.Fatalf("%s recognised as %q %t", layout, got, ok)
		}
		raw, _ := EncodeFleetRecoveryConfig(layout)
		if got, ok := FleetLayoutOfConfigSHA256(digestForTest(string(raw))); !ok || got != layout {
			t.Fatalf("%s config digest recognised as %q %t", layout, got, ok)
		}
	}
	if !strings.HasPrefix(v2.TransactionJournalDir, "/host/") || v2.TransactionJournalDir != FleetTransactionJournalDir {
		t.Fatal("the fleet transaction journal must be on /host:", v2.TransactionJournalDir)
	}
	if err := ValidateJournalPaths(v2.JournalDir, v2.VLANJournalDir, v2.BreakoutJournalDir, v2.NetworkJournalDir, v2.TransactionJournalDir); err != nil {
		t.Fatal("FleetHostV2 journals overlap:", err)
	}
	for name, cfg := range map[string]RecoveryConfig{
		"overlay transaction journal": func() RecoveryConfig { c := v2; c.TransactionJournalDir = "/var/lib/sonic-operator-txn"; return c }(),
		"nested transaction journal": func() RecoveryConfig {
			c := v2
			c.TransactionJournalDir = "/host/sonic-operator-network-journal/txn"
			return c
		}(),
		"transactions without network": func() RecoveryConfig {
			c := v2
			c.NetworkJournalDir = ""
			return c
		}(),
		"foreign redis": func() RecoveryConfig { c := v2; c.RedisAddress = "remote:6379"; return c }(),
	} {
		if _, err := EncodeRecoveryConfig(cfg); err == nil {
			t.Fatalf("%s accepted as a fleet layout", name)
		}
		if _, ok := FleetLayout(cfg); ok {
			t.Fatalf("%s recognised as a fleet layout", name)
		}
	}
	for _, layout := range []string{"", "FleetHostV3", "fleethostv2"} {
		if _, err := FleetRecoveryConfigFor(layout); err == nil {
			t.Fatalf("layout %q accepted", layout)
		}
	}
	if _, ok := FleetLayoutOfConfigSHA256(digestForTest(`{"journalDir":"/host/sonic-operator-host-journal"}`)); ok {
		t.Fatal("foreign configuration recognised as a fleet layout")
	}
}

// The installation receipt pins the configuration's bytes. Each fleet
// layout's configuration qualifies under a receipt that pins it, and nothing
// else does: not the other layout's bytes, and not a configuration that is
// not a fleet layout even when the receipt pins it.
func TestInstallationReceiptQualifiesEachFleetLayout(t *testing.T) {
	v1, _ := json.Marshal(FleetRecoveryConfig())
	v2, _ := json.Marshal(fleetV2ConfigForTest())
	lab, _ := json.Marshal(RecoveryConfig{JournalDir: "/var/lib/sonic-operator-host-journal", RedisAddress: "127.0.0.1:6379", NetworkJournalDir: "/var/lib/sonic-operator-network", TransactionJournalDir: "/var/lib/sonic-operator-txn"})
	for name, c := range map[string]struct {
		pinned, installed []byte
		ok                bool
	}{
		"FleetHostV1":                {v1, v1, true},
		"FleetHostV2":                {v2, v2, true},
		"V1 receipt, V2 config":      {v1, v2, false},
		"V2 receipt, V1 config":      {v2, v1, false},
		"pinned non-fleet config":    {lab, lab, false},
		"V2 receipt, missing config": {v2, nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			files := map[string][]byte{}
			p := NativeProfile{ImageSHA256: digestForTest("image"), SNMPSHA256: digestForTest("snmp"), ConsumerSHA256: map[string]string{}}
			for _, c := range consumerPaths("snmp") {
				p.ConsumerSHA256[c.key] = digestForTest(c.key)
			}
			installFixtureSuite(files, p)
			var r InstallationReceipt
			if err := json.Unmarshal(files[RecoveryReceiptFile], &r); err != nil {
				t.Fatal(err)
			}
			r.Files[RecoveryConfigFile] = digestForTest(string(c.pinned))
			files[RecoveryReceiptFile], _ = json.Marshal(r)
			files[RecoveryConfigFile] = c.installed
			if c.installed == nil {
				delete(files, RecoveryConfigFile)
			}
			read := func(path string) ([]byte, error) {
				b, ok := files[path]
				if !ok {
					return nil, os.ErrNotExist
				}
				return b, nil
			}
			if _, err := CheckInstallationReceipt(read, true); (err == nil) != c.ok {
				t.Fatalf("receipt check: %v, want ok=%t", err, c.ok)
			}
			n := &Native{ReadFile: read, Run: func(_ context.Context, args []string, _ []byte) ([]byte, error) {
				if b, ok := fixtureRecoveryUnit(args); ok {
					return b, nil
				}
				return nil, ErrNative
			}}
			if err := n.WatchdogReady(t.Context()); (err == nil) != c.ok {
				t.Fatalf("watchdog readiness: %v, want ok=%t", err, c.ok)
			}
		})
	}
}
