//go:build integration

// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kubermatic-labs/sonic-operator/internal/agent/txn"
)

// openNetworkEngine opens a transaction engine over the network group of m.
func openNetworkEngine(t *testing.T, m *SonicAgent) *txn.Engine {
	t.Helper()
	group, err := m.NetworkTransactionGroup()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "txn")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	engine, err := txn.Open(dir, []txn.Group{group}, txn.Options{Clock: &transactionClock{seconds: 100}, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Recover(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.SetTransactionGuard(engine.Guard)
	return engine
}

// A generation is refused before anything is written when the agent cannot
// save after confirmation (no system D-Bus in its container) or cannot read
// the saved configuration (no /etc/sonic). Before, it was written, verified
// and confirmed, and only the save failed, or the refusal named no mount.
func TestNetworkTransactionRefusedWithoutSavePath(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, m *SonicAgent)
		want  string
	}{
		{name: "no system bus", want: "-v /var/run/dbus:/var/run/dbus:rw", setup: func(t *testing.T, m *SonicAgent) {
			t.Setenv("DBUS_SYSTEM_BUS_ADDRESS", "unix:path="+filepath.Join(t.TempDir(), "system_bus_socket"))
			m.saveConfig = nil
		}},
		{name: "no saved configuration", want: "-v /etc/sonic:/etc/sonic:ro", setup: func(t *testing.T, m *SonicAgent) {
			m.readSavedPortConfig = func() ([]byte, error) {
				return nil, &fs.PathError{Op: "open", Path: "/etc/sonic/config_db.json", Err: fs.ErrNotExist}
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, db, req, saves := networkEngineFixture(t)
			withSavedFile(m, saves)
			tc.setup(t, m)
			engine := openNetworkEngine(t, m)
			ctx := t.Context()
			applied := false
			sum := sha256.Sum256(req.Spec)
			plan := txn.Plan{
				Generation: txn.Generation{UID: "sc", Number: 1, Digest: hex.EncodeToString(sum[:])},
				Groups:     []string{NetworkTableGroup},
				Apply: func(ctx context.Context) error {
					applied = true
					_, st := m.EnsureNetworkResource(ctx, req)
					if st != nil {
						t.Errorf("write: %s", st.Message)
					}
					return nil
				},
				Verify: func(context.Context) error { return nil },
			}
			r, err := engine.Apply(ctx, plan, "c1")
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "nothing was written") {
				t.Fatalf("apply: %+v %v, want a refusal naming %q", r, err, tc.want)
			}
			if applied || db.Exists(ctx, "VRF|VrfTest").Val() != 0 || *saves != 0 {
				t.Fatalf("written although refused: applied=%v saves=%d", applied, *saves)
			}
			// Nothing in flight: writers are not frozen, the generation is
			// not latched, and it applies once the path is back.
			if err := engine.Guard(ctx); err != nil {
				t.Fatalf("guard after refusal: %v", err)
			}
		})
	}
}
