// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"errors"
	"maps"
	"testing"

	"github.com/godbus/dbus/v5"
)

func TestRunningDaemons(t *testing.T) {
	states := map[string]string{"swss.service": "active", "syncd.service": "active", "bgp.service": "failed"}
	var fail error
	call := func(_ context.Context, path dbus.ObjectPath, _ string, args []any, out any) error {
		if fail != nil {
			return fail
		}
		if p, ok := out.(*dbus.ObjectPath); ok {
			name := args[0].(string)
			if states[name] == "" {
				return dbus.Error{Name: "org.freedesktop.systemd1.NoSuchUnit"}
			}
			*p = dbus.ObjectPath(name)
			return nil
		}
		v := out.(*dbus.Variant)
		if args[1] == "ActiveState" {
			*v = dbus.MakeVariant(states[string(path)])
		} else {
			*v = dbus.MakeVariant([]byte(path[:2]))
		}
		return nil
	}
	got, err := runningDaemons(t.Context(), call)
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]string{"swss.service": "7377", "syncd.service": "7379"}; !maps.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	fail = errors.New("bus gone")
	if _, err := runningDaemons(t.Context(), call); !errors.Is(err, fail) {
		t.Fatalf("a failed read is not reported: %v", err)
	}
}
