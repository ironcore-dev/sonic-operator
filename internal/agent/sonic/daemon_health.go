// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/godbus/dbus/v5"
)

// coreDaemonUnits run the daemons that put CONFIG_DB into effect. SONiC runs
// each as a container under a systemd unit of the same name that ends with
// the container. dhcp_relay is missing on purpose: the agent restarts it to
// activate a relay.
var coreDaemonUnits = []string{"swss.service", "syncd.service", "teamd.service", "bgp.service"}

// RunningDaemons returns the core daemon units that are active, each with an
// ID that changes when the unit is started again. Units the switch does not
// have are left out.
func (m *SonicAgent) RunningDaemons(ctx context.Context) (map[string]string, error) {
	conn, err := dbus.ConnectSystemBus(dbus.WithContext(ctx))
	if err != nil {
		return nil, fmt.Errorf("connect to the system bus: %w", err)
	}
	defer func() { _ = conn.Close() }()
	return runningDaemons(ctx, func(ctx context.Context, path dbus.ObjectPath, method string, args []any, out any) error {
		return conn.Object("org.freedesktop.systemd1", path).CallWithContext(ctx, method, 0, args...).Store(out)
	})
}

type systemdCall func(ctx context.Context, path dbus.ObjectPath, method string, args []any, out any) error

func runningDaemons(ctx context.Context, call systemdCall) (map[string]string, error) {
	const unit = "org.freedesktop.systemd1.Unit"
	out := map[string]string{}
	for _, name := range coreDaemonUnits {
		var path dbus.ObjectPath
		if err := call(ctx, "/org/freedesktop/systemd1", "org.freedesktop.systemd1.Manager.GetUnit", []any{name}, &path); err != nil {
			var e dbus.Error
			if errors.As(err, &e) && e.Name == "org.freedesktop.systemd1.NoSuchUnit" {
				continue
			}
			return nil, fmt.Errorf("find %s: %w", name, err)
		}
		var state, invocation dbus.Variant
		if err := call(ctx, path, "org.freedesktop.DBus.Properties.Get", []any{unit, "ActiveState"}, &state); err != nil {
			return nil, fmt.Errorf("read the state of %s: %w", name, err)
		}
		if state.Value() != "active" {
			continue
		}
		if err := call(ctx, path, "org.freedesktop.DBus.Properties.Get", []any{unit, "InvocationID"}, &invocation); err != nil {
			return nil, fmt.Errorf("read the invocation of %s: %w", name, err)
		}
		id, ok := invocation.Value().([]byte)
		if !ok {
			return nil, fmt.Errorf("read the invocation of %s: unexpected type", name)
		}
		out[name] = hex.EncodeToString(id)
	}
	return out, nil
}
