// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
)

// fakeSystemd answers Subscribe and RestartUnit and then sends the given
// JobRemoved signals.
type fakeSystemd struct {
	dbus.BusObject
	t       *testing.T
	signals chan<- *dbus.Signal
	removed []*dbus.Signal
	calls   []string
	fail    error
}

func (f *fakeSystemd) AddMatchSignalContext(context.Context, ...dbus.MatchOption) error { return nil }
func (f *fakeSystemd) Signal(ch chan<- *dbus.Signal)                                    { f.signals = ch }
func (f *fakeSystemd) Object(dest string, path dbus.ObjectPath) dbus.BusObject {
	if dest != "org.freedesktop.systemd1" || path != "/org/freedesktop/systemd1" {
		f.t.Fatalf("object %s %s", dest, path)
	}
	return f
}

func (f *fakeSystemd) CallWithContext(_ context.Context, method string, _ dbus.Flags, args ...any) *dbus.Call {
	f.calls = append(f.calls, method)
	switch method {
	case "org.freedesktop.systemd1.Manager.Subscribe":
		return &dbus.Call{}
	case "org.freedesktop.systemd1.Manager.RestartUnit":
		if len(args) != 2 || args[0] != "dhcp_relay.service" || args[1] != "replace" {
			f.t.Fatalf("RestartUnit %v", args)
		}
		if f.fail != nil {
			return &dbus.Call{Err: f.fail}
		}
		for _, s := range f.removed {
			f.signals <- s
		}
		return &dbus.Call{Body: []any{dbus.ObjectPath("/org/freedesktop/systemd1/job/7")}}
	}
	f.t.Fatalf("method %s", method)
	return nil
}

func jobRemoved(job dbus.ObjectPath, result string) *dbus.Signal {
	return &dbus.Signal{Name: "org.freedesktop.systemd1.Manager.JobRemoved", Body: []any{uint32(7), job, "dhcp_relay.service", result}}
}

func TestRestartSystemdUnit(t *testing.T) {
	t.Parallel()
	const job = dbus.ObjectPath("/org/freedesktop/systemd1/job/7")
	for _, tc := range []struct {
		name    string
		removed []*dbus.Signal
		fail    error
		ok      bool
	}{
		{"done", []*dbus.Signal{jobRemoved("/org/freedesktop/systemd1/job/6", "failed"), jobRemoved(job, "done")}, nil, true},
		{"failed", []*dbus.Signal{jobRemoved(job, "failed")}, nil, false},
		{"refused", nil, errors.New("access denied"), false},
		{"never finishes", nil, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bus := &fakeSystemd{t: t, removed: tc.removed, fail: tc.fail}
			ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
			defer cancel()
			err := restartUnitOn(ctx, bus, "dhcp_relay.service")
			if (err == nil) != tc.ok {
				t.Fatalf("err=%v", err)
			}
			if len(bus.calls) == 0 || bus.calls[0] != "org.freedesktop.systemd1.Manager.Subscribe" {
				t.Fatalf("not subscribed before the restart: %v", bus.calls)
			}
		})
	}
}
