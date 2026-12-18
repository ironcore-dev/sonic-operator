// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"fmt"

	"github.com/godbus/dbus/v5"
)

// restartSystemdUnit restarts unit through systemd's D-Bus API and waits for
// the job to finish, as `systemctl restart` does. The agent image has no
// systemctl; the system bus is the one the agent already uses to save the
// configuration.
func restartSystemdUnit(ctx context.Context, unit string) error {
	conn, err := dbus.ConnectSystemBus(dbus.WithContext(ctx))
	if err != nil {
		return fmt.Errorf("system bus: %w", err)
	}
	defer func() { _ = conn.Close() }()
	return restartUnitOn(ctx, conn, unit)
}

type systemdBus interface {
	AddMatchSignalContext(ctx context.Context, options ...dbus.MatchOption) error
	Signal(ch chan<- *dbus.Signal)
	Object(dest string, path dbus.ObjectPath) dbus.BusObject
}

func restartUnitOn(ctx context.Context, conn systemdBus, unit string) error {
	signals := make(chan *dbus.Signal, 64)
	conn.Signal(signals)
	if err := conn.AddMatchSignalContext(ctx, dbus.WithMatchInterface("org.freedesktop.systemd1.Manager"), dbus.WithMatchMember("JobRemoved")); err != nil {
		return fmt.Errorf("systemd job signal: %w", err)
	}
	manager := conn.Object("org.freedesktop.systemd1", "/org/freedesktop/systemd1")
	// systemd sends JobRemoved only while a client is subscribed.
	if err := manager.CallWithContext(ctx, "org.freedesktop.systemd1.Manager.Subscribe", 0).Err; err != nil {
		return fmt.Errorf("systemd subscribe: %w", err)
	}
	var job dbus.ObjectPath
	if err := manager.CallWithContext(ctx, "org.freedesktop.systemd1.Manager.RestartUnit", 0, unit, "replace").Store(&job); err != nil {
		return fmt.Errorf("systemd restart of %s: %w", unit, err)
	}
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("systemd restart of %s: %w", unit, ctx.Err())
		case s, ok := <-signals:
			if !ok {
				return fmt.Errorf("systemd restart of %s: system bus closed", unit)
			}
			if s == nil || s.Name != "org.freedesktop.systemd1.Manager.JobRemoved" || len(s.Body) != 4 {
				continue
			}
			path, _ := s.Body[1].(dbus.ObjectPath)
			result, _ := s.Body[3].(string)
			if path != job {
				continue
			}
			if result != "done" {
				return fmt.Errorf("systemd restart of %s: job result %s", unit, result)
			}
			return nil
		}
	}
}
