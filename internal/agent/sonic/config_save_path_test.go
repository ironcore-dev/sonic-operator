// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"

	"github.com/godbus/dbus/v5"

	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
)

// fakeBus answers NameHasOwner and ListActivatableNames of the bus daemon.
type fakeBus struct {
	owned       bool
	activatable []string
	fail        map[string]error
	calls       []string
}

func (b *fakeBus) call(_ context.Context, dest string, path dbus.ObjectPath, method string, args []any, out any) error {
	b.calls = append(b.calls, method)
	if dest != "org.freedesktop.DBus" || path != "/org/freedesktop/DBus" {
		return fmt.Errorf("unexpected object %s %s", dest, path)
	}
	if err := b.fail[method]; err != nil {
		return err
	}
	switch method {
	case "org.freedesktop.DBus.NameHasOwner":
		if len(args) != 1 || args[0] != hostServiceName {
			return fmt.Errorf("unexpected args %v", args)
		}
		*out.(*bool) = b.owned
	case "org.freedesktop.DBus.ListActivatableNames":
		*out.(*[]string) = b.activatable
	default:
		return fmt.Errorf("unexpected method %s", method)
	}
	return nil
}

func TestHostServiceReady(t *testing.T) {
	for _, tc := range []struct {
		name string
		bus  fakeBus
		want string // substring of the refusal; empty: ready
	}{
		{name: "owned", bus: fakeBus{owned: true}},
		{name: "activatable", bus: fakeBus{activatable: []string{"org.example", hostServiceName}}},
		{name: "absent", bus: fakeBus{activatable: []string{"org.example"}}, want: "sonic-hostservice.service"},
		{name: "owner query fails", bus: fakeBus{fail: map[string]error{"org.freedesktop.DBus.NameHasOwner": errors.New("access denied")}}, want: "/var/run/dbus"},
		{name: "activatable query fails", bus: fakeBus{fail: map[string]error{"org.freedesktop.DBus.ListActivatableNames": errors.New("timeout")}}, want: "/var/run/dbus"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := hostServiceReady(t.Context(), tc.bus.call)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("ready: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "nothing was written") {
				t.Fatalf("refusal %v, want it to name %q", err, tc.want)
			}
		})
	}
}

// Without the system D-Bus in the agent's container (no /var/run/dbus
// mount) the check refuses and names the mount.
func TestCheckConfigSavePathWithoutBus(t *testing.T) {
	t.Setenv("DBUS_SYSTEM_BUS_ADDRESS", "unix:path="+filepath.Join(t.TempDir(), "system_bus_socket"))
	m := &SonicAgent{}
	err := m.checkConfigSavePath(t.Context())
	if err == nil || !strings.Contains(err.Error(), "-v /var/run/dbus:/var/run/dbus:rw") {
		t.Fatalf("refusal %v", err)
	}
	// A replaced save (tests) replaces the check too.
	m.saveConfig = func(context.Context) *agent.Status { return nil }
	if err := m.checkConfigSavePath(t.Context()); err != nil {
		t.Fatalf("replaced save: %v", err)
	}
	m.configSaveReady = func(context.Context) error { return errors.New("seam") }
	if err := m.checkConfigSavePath(t.Context()); err == nil || err.Error() != "seam" {
		t.Fatalf("seam: %v", err)
	}
}

func TestSavedConfigError(t *testing.T) {
	for _, err := range []error{fs.ErrNotExist, fs.ErrPermission} {
		if got := savedConfigError(err); !errors.Is(got, err) || !strings.Contains(got.Error(), "-v /etc/sonic:/etc/sonic:ro") {
			t.Errorf("%v: %v", err, got)
		}
	}
	other := errors.New("size limit")
	if got := savedConfigError(other); !errors.Is(got, other) || strings.Contains(got.Error(), "mount") {
		t.Errorf("other: %v", got)
	}
}
