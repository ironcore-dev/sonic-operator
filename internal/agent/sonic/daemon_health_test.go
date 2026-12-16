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

// A restart the agent does itself keeps the unit's ID, also when repeated. A
// restart by anyone else changes it.
func TestRunningDaemonsKeepsIDOverOwnRestart(t *testing.T) {
	id := "1"
	m := &SonicAgent{readDaemons: func(context.Context) (map[string]string, error) {
		return map[string]string{"bgp.service": id}, nil
	}}
	check := func(want string) {
		t.Helper()
		got, err := m.RunningDaemons(t.Context())
		if err != nil || got["bgp.service"] != want {
			t.Fatalf("got %v %v, want %s", got, err, want)
		}
	}
	for _, next := range []string{"2", "3"} {
		if err := m.restartDaemon(t.Context(), "bgp.service", func() error { id = next; return nil }); err != nil {
			t.Fatal(err)
		}
		check("1")
	}
	id = "4"
	check("4")
	want := errors.New("restart failed")
	if err := m.restartDaemon(t.Context(), "bgp.service", func() error { return want }); !errors.Is(err, want) {
		t.Fatalf("restart error lost: %v", err)
	}
}
