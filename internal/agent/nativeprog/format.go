// SPDX-License-Identifier: Apache-2.0

package nativeprog

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/godbus/dbus/v5"
)

// FormatProperty returns the lines `systemctl show --value -p NAME` prints
// for a property: one line for most, one per entry for the Exec* commands
// and the timers, none for an empty list of those. It is the one place that
// turns a systemd D-Bus value into systemctl's text, after systemd's
// bus_print_property and systemctl's print_property (systemd 247 to 257).
// A type it does not know is ErrUnsupported, so the caller fails closed.
//
//nolint:gocyclo // One flat switch over the D-Bus signatures systemctl prints.
func FormatProperty(name string, v dbus.Variant) ([]string, error) {
	sig := v.Signature().String()
	value := v.Value()
	bad := func() ([]string, error) {
		return nil, fmt.Errorf("systemd property %s of type %s: %w", name, sig, ErrUnsupported)
	}
	switch sig {
	case "s", "o":
		s, ok := asString(value)
		if !ok {
			return bad()
		}
		// A single value must not break the line.
		if strings.Contains(s, "\n") {
			s = "[unprintable]"
		}
		return []string{s}, nil
	case "b":
		b, ok := value.(bool)
		if !ok {
			return bad()
		}
		return []string{yesNo(b)}, nil
	case "y", "n", "q", "i", "x":
		n, ok := asInt(value)
		if !ok {
			return bad()
		}
		return []string{strconv.FormatInt(n, 10)}, nil
	case "u":
		u, ok := value.(uint32)
		if !ok {
			return bad()
		}
		if name == "UMask" {
			return []string{fmt.Sprintf("%04o", u)}, nil
		}
		return []string{strconv.FormatUint(uint64(u), 10)}, nil
	case "t":
		u, ok := value.(uint64)
		if !ok {
			return bad()
		}
		switch {
		case strings.HasSuffix(name, "Timestamp") || name == "NextElapseUSecRealtime" || name == "LastTriggerUSec" || name == "TimeUSec" || name == "RTCTimeUSec":
			return []string{formatTimestamp(u)}, nil
		case strings.Contains(name, "USec"):
			return []string{FormatTimespan(u)}, nil
		case name == "CoredumpFilter" || name == "RestrictNamespaces" || name == "MountFlags" || strings.HasPrefix(name, "Memory") || strings.HasSuffix(name, "Weight") || strings.HasSuffix(name, "Max") || strings.HasSuffix(name, "Limit"):
			// systemd prints these with special forms; none is read here.
			return bad()
		}
		return []string{strconv.FormatUint(u, 10)}, nil
	case "as":
		list, ok := value.([]string)
		if !ok {
			return bad()
		}
		// The list is space separated, so neither space nor newline can be
		// in a value.
		out := make([]string, len(list))
		for i, s := range list {
			if strings.ContainsAny(s, " \n") {
				s = "[unprintable]"
			}
			out[i] = s
		}
		return []string{strings.Join(out, " ")}, nil
	case "ay":
		b, ok := value.([]byte)
		if !ok {
			return bad()
		}
		return []string{fmt.Sprintf("%x", b)}, nil
	case "a(sasbttttuii)":
		if !strings.HasPrefix(name, "Exec") {
			return bad()
		}
		return formatExec(value)
	case "a(stt)":
		if name != "TimersMonotonic" {
			return bad()
		}
		return formatTimers(value)
	case "a(sst)":
		// TimersCalendar: only the empty list is printed without a clock.
		if entries, ok := value.([][]any); ok && len(entries) == 0 {
			return nil, nil
		}
		return bad()
	case "a(sb)":
		if name != "EnvironmentFiles" {
			return bad()
		}
		entries, ok := value.([][]any)
		if !ok {
			return bad()
		}
		var out []string
		for _, e := range entries {
			path, ok1 := asField[string](e, 0, 2)
			ignore, ok2 := asField[bool](e, 1, 2)
			if !ok1 || !ok2 {
				return bad()
			}
			out = append(out, fmt.Sprintf("%s (ignore_errors=%s)", path, yesNo(ignore)))
		}
		return out, nil
	}
	return bad()
}

func asString(v any) (string, bool) {
	switch s := v.(type) {
	case string:
		return s, true
	case dbus.ObjectPath:
		return string(s), true
	}
	return "", false
}

func asInt(v any) (int64, bool) {
	switch n := v.(type) {
	case byte:
		return int64(n), true
	case int16:
		return int64(n), true
	case uint16:
		return int64(n), true
	case int32:
		return int64(n), true
	case int64:
		return n, true
	}
	return 0, false
}

func asField[T any](entry []any, i, n int) (T, bool) {
	var zero T
	if len(entry) != n {
		return zero, false
	}
	v, ok := entry[i].(T)
	return v, ok
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

// formatExec prints an Exec* command list as systemctl prints the non-Ex
// properties.
func formatExec(value any) ([]string, error) {
	entries, ok := value.([][]any)
	if !ok {
		return nil, fmt.Errorf("systemd command list: %w", ErrUnsupported)
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		path, ok1 := asField[string](e, 0, 10)
		argv, ok2 := asField[[]string](e, 1, 10)
		ignore, ok3 := asField[bool](e, 2, 10)
		start, ok4 := asField[uint64](e, 3, 10)
		exit, ok5 := asField[uint64](e, 5, 10)
		pid, ok6 := asField[uint32](e, 7, 10)
		code, ok7 := asField[int32](e, 8, 10)
		status, ok8 := asField[int32](e, 9, 10)
		if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 || !ok6 || !ok7 || !ok8 {
			return nil, fmt.Errorf("systemd command: %w", ErrUnsupported)
		}
		suffix := ""
		if code != cldExited {
			suffix = "/" + signalName(status)
		}
		out = append(out, fmt.Sprintf("{ path=%s ; argv[]=%s ; ignore_errors=%s ; start_time=[%s] ; stop_time=[%s] ; pid=%d ; code=%s ; status=%d%s }",
			orNA(path), orNA(strings.Join(argv, " ")), yesNo(ignore), formatTimestamp(start), formatTimestamp(exit), pid, sigchldCode(code), status, suffix))
	}
	return out, nil
}

func formatTimers(value any) ([]string, error) {
	entries, ok := value.([][]any)
	if !ok {
		return nil, fmt.Errorf("systemd timers: %w", ErrUnsupported)
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		base, ok1 := asField[string](e, 0, 3)
		v, ok2 := asField[uint64](e, 1, 3)
		next, ok3 := asField[uint64](e, 2, 3)
		if !ok1 || !ok2 || !ok3 {
			return nil, fmt.Errorf("systemd timer: %w", ErrUnsupported)
		}
		out = append(out, fmt.Sprintf("{ %s=%s ; next_elapse=%s }", base, FormatTimespan(v), FormatTimespan(next)))
	}
	return out, nil
}

func orNA(s string) string {
	if s == "" {
		return "n/a"
	}
	return s
}

const cldExited = 1

// sigchldCode is systemd's sigchld_code_to_string; glibc prints the NULL it
// returns for other codes as "(null)".
func sigchldCode(code int32) string {
	names := map[int32]string{1: "exited", 2: "killed", 3: "dumped", 4: "trapped", 5: "stopped", 6: "continued"}
	if s, ok := names[code]; ok {
		return s
	}
	return "(null)"
}

func signalName(n int32) string {
	names := map[int32]string{1: "HUP", 2: "INT", 3: "QUIT", 4: "ILL", 5: "TRAP", 6: "ABRT", 7: "BUS", 8: "FPE", 9: "KILL", 10: "USR1", 11: "SEGV", 12: "USR2", 13: "PIPE", 14: "ALRM", 15: "TERM"}
	if s, ok := names[n]; ok {
		return s
	}
	return strconv.Itoa(int(n))
}

// formatTimestamp is systemd's format_timestamp in the agent's time zone;
// zero and infinity are "n/a".
func formatTimestamp(usec uint64) string {
	if usec == 0 || usec == ^uint64(0) {
		return "n/a"
	}
	return time.UnixMicro(int64(usec)).Format("Mon 2006-01-02 15:04:05 MST")
}

// FormatTimespan is systemd's format_timespan(t, 0), the form systemctl
// prints every *USec property and timer in: "45s", "1min 30s",
// "1.500000s", "infinity", "0".
func FormatTimespan(t uint64) string {
	const (
		usecPerSec    = uint64(1000000)
		usecPerMinute = 60 * usecPerSec
	)
	table := []struct {
		suffix string
		usec   uint64
	}{
		{"y", 31557600 * usecPerSec},
		{"month", 2629800 * usecPerSec},
		{"w", 7 * 24 * 3600 * usecPerSec},
		{"d", 24 * 3600 * usecPerSec},
		{"h", 3600 * usecPerSec},
		{"min", usecPerMinute},
		{"s", usecPerSec},
		{"ms", 1000},
		{"us", 1},
	}
	if t == ^uint64(0) {
		return "infinity"
	}
	if t == 0 {
		return "0"
	}
	var b strings.Builder
	for _, unit := range table {
		if t == 0 {
			break
		}
		if t < unit.usec {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		a, rest := t/unit.usec, t%unit.usec
		if t < usecPerMinute && rest > 0 {
			digits := 0
			for c := unit.usec; c > 1; c /= 10 {
				digits++
			}
			if digits > 0 {
				fmt.Fprintf(&b, "%d.%0*d%s", a, digits, rest, unit.suffix)
				t = 0
				continue
			}
		}
		fmt.Fprintf(&b, "%d%s", a, unit.suffix)
		t = rest
	}
	return b.String()
}
