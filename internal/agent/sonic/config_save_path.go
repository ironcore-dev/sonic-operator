// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/godbus/dbus/v5"
)

// hostServiceName is SONiC's host service (sonic-hostservice.service). The
// agent saves the running configuration through it (config.save); the agent
// image has no `config` CLI.
const hostServiceName = "org.SONiC.HostService"

// configSavePathTimeout bounds the check of the save path.
const configSavePathTimeout = 5 * time.Second

// busCall calls method on the D-Bus object path of dest and stores the
// reply in out.
type busCall func(ctx context.Context, dest string, path dbus.ObjectPath, method string, args []any, out any) error

// checkConfigSavePath checks, before a transaction writes anything, that the
// configuration can be saved after confirmation: the system D-Bus answers
// and SONiC's host service is on it (or the bus can start it). Without that
// every generation would be written, verified and confirmed, and only then
// fail to save and roll back. It only reads; a failure refuses the
// transaction before its journal entry, naming the mount or the service.
// When the save is replaced (tests), so is the check.
func (m *SonicAgent) checkConfigSavePath(ctx context.Context) error {
	if m.configSaveReady != nil {
		return m.configSaveReady(ctx)
	}
	if m.saveConfig != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, configSavePathTimeout)
	defer cancel()
	conn, err := dbus.ConnectSystemBus(dbus.WithContext(ctx))
	if err != nil {
		return configSaveBusError(err)
	}
	defer func() { _ = conn.Close() }()
	return hostServiceReady(ctx, func(ctx context.Context, dest string, path dbus.ObjectPath, method string, args []any, out any) error {
		return conn.Object(dest, path).CallWithContext(ctx, method, 0, args...).Store(out)
	})
}

// configSaveBusError is the refusal when the system D-Bus does not answer.
func configSaveBusError(err error) error {
	return fmt.Errorf("the configuration could not be saved after confirmation: the system D-Bus does not answer (%v); "+
		"mount the host's /var/run/dbus into the agent container at the same path (-v /var/run/dbus:/var/run/dbus:rw) and run the agent as root; nothing was written", err)
}

// hostServiceReady reports through call whether the host service owns its
// name on the bus, or the bus can start it. Any error, and a reply of an
// unexpected type, is a refusal: an unknown answer is not "ready".
func hostServiceReady(ctx context.Context, call busCall) error {
	const (
		busName = "org.freedesktop.DBus"
		busPath = dbus.ObjectPath("/org/freedesktop/DBus")
	)
	var owned bool
	if err := call(ctx, busName, busPath, busName+".NameHasOwner", []any{hostServiceName}, &owned); err != nil {
		return configSaveBusError(err)
	}
	if owned {
		return nil
	}
	var activatable []string
	if err := call(ctx, busName, busPath, busName+".ListActivatableNames", nil, &activatable); err != nil {
		return configSaveBusError(err)
	}
	if slices.Contains(activatable, hostServiceName) {
		return nil
	}
	return fmt.Errorf("the configuration could not be saved after confirmation: SONiC's host service (%s) is not on the system D-Bus; "+
		"start it on the switch (systemctl start sonic-hostservice.service) and check its log (journalctl -u sonic-hostservice.service); nothing was written", hostServiceName)
}

// savedConfigError is the refusal when the saved configuration
// (/etc/sonic/config_db.json) cannot be read for a snapshot.
func savedConfigError(err error) error {
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) {
		return fmt.Errorf("read the saved configuration: %w; mount the host's /etc/sonic into the agent container at the same path (read-only is enough: -v /etc/sonic:/etc/sonic:ro) and run the agent as root; nothing was written", err)
	}
	return fmt.Errorf("read the saved configuration: %w", err)
}
