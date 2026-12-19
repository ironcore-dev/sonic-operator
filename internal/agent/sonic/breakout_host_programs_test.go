// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	agenterrors "github.com/kubermatic-labs/sonic-operator/internal/agent/errors"
)

// Breakout runs no program on the switch: without python3 or the config CLI
// on PATH it still works. Only the platform files must be mounted; without
// them observation says so instead of failing inside the resolver.
func TestBreakoutObservationRefusesWithoutPlatformFiles(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	m := &SonicAgent{breakoutDeviceRoot: filepath.Join(t.TempDir(), "missing")}
	_, st := m.GetPortBreakout(t.Context(), "Ethernet0")
	if st == nil || st.Code != agenterrors.BAD_REQUEST || !strings.Contains(st.Message, "platform files") || !strings.Contains(st.Message, ":ro") || strings.Contains(st.Message, "python3") {
		t.Fatalf("observation: %+v", st)
	}
}

// Without the platform files a layout change is refused before anything is
// recorded or written.
func TestBreakoutChangeRefusesWithoutPlatformFiles(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	m, db, calls, saves := breakoutFixture(t)
	m.resolveBreakout = nil
	m.breakoutDeviceRoot = filepath.Join(t.TempDir(), "missing")
	before := cloneBreakoutDB(*db)
	_, st := m.ReconcilePortBreakout(t.Context(), splitRequest())
	if st == nil || !strings.Contains(st.Message, "platform files") || !strings.Contains(st.Message, "nothing was changed") {
		t.Fatalf("change: %+v", st)
	}
	if *calls != 0 || *saves != 0 || !reflect.DeepEqual(before, *db) {
		t.Fatalf("configuration touched: calls=%d saves=%d", *calls, *saves)
	}
	if _, err := os.Stat(filepath.Join(m.breakoutJournalDir, "breakout.json")); !os.IsNotExist(err) {
		t.Fatalf("a pending record was written: %v", err)
	}
}

// With the platform files mounted and no program on PATH, the agent splits
// and merges a port from platform.json and hwsku.json alone.
func TestBreakoutWithoutHostProgramsFromPlatformFiles(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	m, db, calls, saves := breakoutFixture(t)
	m.resolveBreakout = nil
	m.breakoutDeviceRoot = breakoutTestDeviceRoot(t, "dvs")
	(*db)["DEVICE_METADATA|localhost"]["platform"] = "x86_64-kvm_x86_64-r0"
	(*db)["DEVICE_METADATA|localhost"]["hwsku"] = "Force10-S6000"
	delete(*db, "PORT|Ethernet4")
	(*db)["PORT|Ethernet0"] = map[string]string{"alias": "fortyGigE0/0", "lanes": "25,26,27,28", "speed": "100000", "index": "0", "subport": "0", "admin_status": "up", "mtu": "9100"}
	(*db)["BREAKOUT_CFG|Ethernet0"] = map[string]string{"brkout_mode": "1x100G[40G]"}
	got, st := m.ReconcilePortBreakout(t.Context(), splitRequest())
	if st != nil || !got.PersistenceVerified || *calls != 1 || *saves != 1 {
		t.Fatalf("split without host programs: %+v %+v", got, st)
	}
	want := map[string]map[string]string{
		"Ethernet0": {"alias": "fortyGigE0/0", "lanes": "25", "speed": "25000", "index": "0", "subport": "1", "admin_status": "up", "mtu": "9100"},
		"Ethernet1": {"alias": "fortyGigE0/1", "lanes": "26", "speed": "25000", "index": "0", "subport": "2", "admin_status": "down", "mtu": "9100"},
		"Ethernet2": {"alias": "fortyGigE0/2", "lanes": "27", "speed": "25000", "index": "0", "subport": "3", "admin_status": "down", "mtu": "9100"},
		"Ethernet3": {"alias": "fortyGigE0/3", "lanes": "28", "speed": "25000", "index": "0", "subport": "4", "admin_status": "down", "mtu": "9100"},
	}
	for name, fields := range want {
		if !reflect.DeepEqual((*db)["PORT|"+name], fields) {
			t.Errorf("%s: got %v want %v", name, (*db)["PORT|"+name], fields)
		}
	}
}
