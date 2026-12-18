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

// The published agent image has no python3 and no platform files. Observing
// a breakout must say so instead of failing inside the resolver.
func TestBreakoutObservationRefusesWithoutHostPrograms(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	m := &SonicAgent{}
	_, st := m.GetPortBreakout(t.Context(), "Ethernet0")
	if st == nil || st.Code != agenterrors.BAD_REQUEST || !strings.Contains(st.Message, "python3") || strings.Contains(st.Message, "config CLI") {
		t.Fatalf("observation: %+v", st)
	}
}

// Without the config CLI a layout change is refused before anything is
// recorded or written.
func TestBreakoutChangeRefusesWithoutConfigCLI(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	m, db, calls, saves := breakoutFixture(t)
	m.runBreakout = nil
	before := cloneBreakoutDB(*db)
	_, st := m.ReconcilePortBreakout(t.Context(), splitRequest())
	if st == nil || !strings.Contains(st.Message, "config CLI (sonic-utilities)") || !strings.Contains(st.Message, "nothing was changed") {
		t.Fatalf("change: %+v", st)
	}
	if *calls != 0 || *saves != 0 || !reflect.DeepEqual(before, *db) {
		t.Fatalf("configuration touched: calls=%d saves=%d", *calls, *saves)
	}
	if _, err := os.Stat(filepath.Join(m.breakoutJournalDir, "breakout.json")); !os.IsNotExist(err) {
		t.Fatalf("a pending record was written: %v", err)
	}
}
