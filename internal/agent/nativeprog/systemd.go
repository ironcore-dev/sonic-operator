// SPDX-License-Identifier: Apache-2.0

package nativeprog

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"strings"

	"github.com/godbus/dbus/v5"
)

const (
	systemdDest    = "org.freedesktop.systemd1"
	systemdPath    = dbus.ObjectPath("/org/freedesktop/systemd1")
	managerIface   = "org.freedesktop.systemd1.Manager"
	unitIface      = "org.freedesktop.systemd1.Unit"
	propertiesGet  = "org.freedesktop.DBus.Properties.Get"
	propertiesAll  = "org.freedesktop.DBus.Properties.GetAll"
	jobRemovedName = managerIface + ".JobRemoved"
)

// Bus is the part of a D-Bus connection the systemd calls use.
type Bus interface {
	AddMatchSignalContext(ctx context.Context, options ...dbus.MatchOption) error
	Signal(ch chan<- *dbus.Signal)
	Object(dest string, object dbus.ObjectPath) dbus.BusObject
}

func systemBus(ctx context.Context) (Bus, func(), error) {
	conn, err := dbus.ConnectSystemBus(dbus.WithContext(ctx))
	if err != nil {
		return nil, nil, fmt.Errorf("system bus: %w", err)
	}
	return conn, func() { _ = conn.Close() }, nil
}

func withBus(ctx context.Context, env Env, fn func(Bus) error) error {
	bus, closeBus, err := env.Bus(ctx)
	if err != nil {
		return err
	}
	defer closeBus()
	return fn(bus)
}

// UnitJob starts a job of method (RestartUnit, StartUnit, StopUnit) for
// unit in mode replace and waits for it to finish, as systemctl does. A job
// that does not end in "done" is an error, as systemctl's exit status is.
func UnitJob(ctx context.Context, conn Bus, method, unit string) error {
	verb := strings.ToLower(strings.TrimSuffix(method, "Unit"))
	signals := make(chan *dbus.Signal, 64)
	conn.Signal(signals)
	if err := conn.AddMatchSignalContext(ctx, dbus.WithMatchInterface(managerIface), dbus.WithMatchMember("JobRemoved")); err != nil {
		return fmt.Errorf("systemd job signal: %w", err)
	}
	manager := conn.Object(systemdDest, systemdPath)
	// systemd sends JobRemoved only while a client is subscribed.
	if err := manager.CallWithContext(ctx, managerIface+".Subscribe", 0).Err; err != nil {
		return fmt.Errorf("systemd subscribe: %w", err)
	}
	var job dbus.ObjectPath
	if err := manager.CallWithContext(ctx, managerIface+"."+method, 0, unit, "replace").Store(&job); err != nil {
		return fmt.Errorf("systemd %s of %s: %w", verb, unit, err)
	}
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("systemd %s of %s: %w", verb, unit, ctx.Err())
		case s, ok := <-signals:
			if !ok {
				return fmt.Errorf("systemd %s of %s: system bus closed", verb, unit)
			}
			if s == nil || s.Name != jobRemovedName || len(s.Body) != 4 {
				continue
			}
			removed, _ := s.Body[1].(dbus.ObjectPath)
			result, _ := s.Body[3].(string)
			if removed != job {
				continue
			}
			if result != "done" {
				return fmt.Errorf("systemd %s of %s: job result %s", verb, unit, result)
			}
			return nil
		}
	}
}

// UnitPath is the object path of unit, as systemd's
// unit_dbus_path_from_name builds it. Reading it loads the unit, as
// `systemctl show` does.
func UnitPath(unit string) dbus.ObjectPath {
	var b strings.Builder
	b.WriteString("/org/freedesktop/systemd1/unit/")
	if unit == "" {
		b.WriteString("_")
	}
	for i := 0; i < len(unit); i++ {
		c := unit[i]
		alpha := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
		digit := c >= '0' && c <= '9'
		if alpha || digit && i > 0 {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "_%02x", c)
		}
	}
	return dbus.ObjectPath(b.String())
}

// typeInterface is the D-Bus interface of unit's type, which holds the
// properties of that type (ExecStart of a service, TimersMonotonic of a
// timer).
func typeInterface(unit string) string {
	ext := strings.TrimPrefix(path.Ext(unit), ".")
	if ext == "" {
		return ""
	}
	return "org.freedesktop.systemd1." + strings.ToUpper(ext[:1]) + ext[1:]
}

// unitProperties reads every property of unit, as `systemctl show` does:
// those of the Unit interface and those of the unit's type.
func unitProperties(ctx context.Context, conn Bus, unit string) (map[string]dbus.Variant, error) {
	object := conn.Object(systemdDest, UnitPath(unit))
	out := map[string]dbus.Variant{}
	for _, iface := range []string{unitIface, typeInterface(unit)} {
		if iface == "" {
			continue
		}
		call := object.CallWithContext(ctx, propertiesAll, 0, iface)
		// The body keeps each value's D-Bus signature; Store would
		// rebuild the variants from the Go values and lose it.
		props, ok := map[string]dbus.Variant(nil), false
		err := call.Err
		if err == nil && len(call.Body) == 1 {
			props, ok = call.Body[0].(map[string]dbus.Variant)
		}
		if err == nil && !ok {
			err = fmt.Errorf("unexpected answer: %w", ErrUnsupported)
		}
		if err != nil {
			var e dbus.Error
			// A type without properties of its own (target) has no interface.
			if iface != unitIface && errors.As(err, &e) && e.Name == "org.freedesktop.DBus.Error.UnknownInterface" {
				continue
			}
			return nil, fmt.Errorf("systemd properties of %s: %w", unit, err)
		}
		for name, value := range props {
			if _, ok := out[name]; !ok {
				out[name] = value
			}
		}
	}
	return out, nil
}

// showUnit writes the properties of unit like `systemctl show -p P...
// [--value] UNIT`. A requested property that unit does not have is left
// out, as systemctl leaves it out.
func showUnit(w io.Writer, props map[string]dbus.Variant, names []string, value bool) error {
	for _, name := range names {
		v, ok := props[name]
		if !ok {
			continue
		}
		lines, err := FormatProperty(name, v)
		if err != nil {
			return err
		}
		for _, line := range lines {
			if !value {
				line = name + "=" + line
			}
			if _, err := io.WriteString(w, line+"\n"); err != nil {
				return err
			}
		}
	}
	return nil
}

// listUnits returns the units systemd has loaded whose name matches
// pattern, as `systemctl show --all PATTERN` expands it.
func listUnits(ctx context.Context, conn Bus, pattern string) ([]string, error) {
	var units []struct {
		Name, Description, LoadState, ActiveState, SubState, Following string
		Path                                                           dbus.ObjectPath
		JobID                                                          uint32
		JobType                                                        string
		JobPath                                                        dbus.ObjectPath
	}
	if err := conn.Object(systemdDest, systemdPath).CallWithContext(ctx, managerIface+".ListUnitsByPatterns", 0, []string{}, []string{pattern}).Store(&units); err != nil {
		return nil, fmt.Errorf("systemd units %s: %w", pattern, err)
	}
	names := make([]string, 0, len(units))
	for _, u := range units {
		names = append(names, u.Name)
	}
	slices.Sort(names)
	return slices.Compact(names), nil
}

func activeState(ctx context.Context, conn Bus, unit string) (string, error) {
	var s string
	if err := conn.Object(systemdDest, UnitPath(unit)).CallWithContext(ctx, propertiesGet, 0, unitIface, "ActiveState").Store(&s); err != nil {
		return "", fmt.Errorf("systemd state of %s: %w", unit, err)
	}
	ok := s != ""
	if !ok {
		return "", fmt.Errorf("systemd state of %s: %w", unit, ErrUnsupported)
	}
	return s, nil
}

func unitFileState(ctx context.Context, conn Bus, unit string) (string, error) {
	var s string
	if err := conn.Object(systemdDest, systemdPath).CallWithContext(ctx, managerIface+".GetUnitFileState", 0, unit).Store(&s); err != nil {
		return "", fmt.Errorf("systemd unit file state of %s: %w", unit, err)
	}
	return s, nil
}

type showArgs struct {
	props []string
	value bool
	all   bool
	types []string
	units []string
}

func parseShow(args []string) (showArgs, bool) {
	var s showArgs
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--value":
			s.value = true
		case a == "--all" || a == "-a":
			s.all = true
		case strings.HasPrefix(a, "--type="):
			s.types = append(s.types, strings.Split(strings.TrimPrefix(a, "--type="), ",")...)
		case strings.HasPrefix(a, "--property="):
			s.props = append(s.props, strings.Split(strings.TrimPrefix(a, "--property="), ",")...)
		case a == "-p" || a == "--property":
			if i+1 >= len(args) {
				return s, false
			}
			s.props = append(s.props, strings.Split(args[i+1], ",")...)
			i++
		case strings.HasPrefix(a, "-"):
			return s, false
		default:
			s.units = append(s.units, a)
		}
	}
	// Without named properties systemctl prints all of them; the agent
	// always names them.
	if len(s.props) == 0 || len(s.units) == 0 || slices.Contains(s.props, "") {
		return s, false
	}
	return s, true
}

func glob(name string) bool { return strings.ContainsAny(name, "*?[") }

func (s showArgs) run(ctx context.Context, env Env, w io.Writer) error {
	return withBus(ctx, env, func(conn Bus) error {
		var units []string
		for _, u := range s.units {
			if !glob(u) {
				units = append(units, u)
				continue
			}
			// A pattern names the loaded units; --all keeps the inactive.
			if !s.all {
				return ErrUnsupported
			}
			matched, err := listUnits(ctx, conn, u)
			if err != nil {
				return err
			}
			for _, name := range matched {
				if len(s.types) == 0 || slices.Contains(s.types, strings.TrimPrefix(path.Ext(name), ".")) {
					units = append(units, name)
				}
			}
		}
		for i, unit := range units {
			props, err := unitProperties(ctx, conn, unit)
			if err != nil {
				return err
			}
			// systemctl separates the units it shows by an empty line.
			if i > 0 {
				if _, err := io.WriteString(w, "\n"); err != nil {
					return err
				}
			}
			if err := showUnit(w, props, s.props, s.value); err != nil {
				return err
			}
		}
		return nil
	})
}

func parseSystemctl(args []string) (runFunc, bool) {
	if len(args) == 0 {
		return nil, false
	}
	verb, rest := args[0], args[1:]
	oneUnit := len(rest) == 1 && rest[0] != "" && !strings.HasPrefix(rest[0], "-") && !glob(rest[0])
	switch verb {
	case "restart", "start", "stop":
		if !oneUnit {
			return nil, false
		}
		method := strings.ToUpper(verb[:1]) + verb[1:] + "Unit"
		return func(ctx context.Context, env Env, _ io.Writer) error {
			return withBus(ctx, env, func(conn Bus) error { return UnitJob(ctx, conn, method, rest[0]) })
		}, true
	case "daemon-reload":
		if len(rest) != 0 {
			return nil, false
		}
		return func(ctx context.Context, env Env, _ io.Writer) error {
			return withBus(ctx, env, func(conn Bus) error {
				// Reload returns when systemd has reloaded, as systemctl waits.
				if err := conn.Object(systemdDest, systemdPath).CallWithContext(ctx, managerIface+".Reload", 0).Err; err != nil {
					return fmt.Errorf("systemd daemon-reload: %w", err)
				}
				return nil
			})
		}, true
	case "is-active":
		if !oneUnit {
			return nil, false
		}
		return func(ctx context.Context, env Env, w io.Writer) error {
			return withBus(ctx, env, func(conn Bus) error {
				state, err := activeState(ctx, conn, rest[0])
				if err != nil {
					return err
				}
				if _, err := io.WriteString(w, state+"\n"); err != nil {
					return err
				}
				if state != "active" && state != "reloading" {
					return &ExitError{Code: 3}
				}
				return nil
			})
		}, true
	case "is-enabled":
		if !oneUnit {
			return nil, false
		}
		return func(ctx context.Context, env Env, w io.Writer) error {
			return withBus(ctx, env, func(conn Bus) error {
				state, err := unitFileState(ctx, conn, rest[0])
				if err != nil {
					return err
				}
				if _, err := io.WriteString(w, state+"\n"); err != nil {
					return err
				}
				if !slices.Contains([]string{"enabled", "enabled-runtime", "static", "indirect", "generated", "transient", "alias"}, state) {
					return &ExitError{Code: 1}
				}
				return nil
			})
		}, true
	case "show":
		s, ok := parseShow(rest)
		if !ok {
			return nil, false
		}
		return s.run, true
	}
	return nil, false
}
