// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// frrMigrationStartLimitHit is the reason when systemd refuses to start
// bgp.service because of its start limit (SONiC: 3 starts in 20 minutes). An
// FRR migration restarts bgp.service once in each direction, and so does its
// recovery; a start refused this way leaves bgp.service stopped until the
// limit's interval has passed or `systemctl reset-failed bgp` is run. The
// agent does not reset the host's limit itself.
const frrMigrationStartLimitHit frrMigrationDiagnostic = "BGPServiceStartLimitHit"

// frrMigrationStartLimitError reports the start limit with what systemd
// says of it. Every value is a validated number or systemd time span, never
// command output as such.
type frrMigrationStartLimitError struct {
	burst    int
	interval string
	// allowedBy is the latest time another start is allowed (the check's
	// time plus the interval: the interval began at or before the check).
	// Zero when the interval is unknown.
	allowedBy time.Time
}

func (e *frrMigrationStartLimitError) Error() string {
	limit := "its start limit"
	if e.burst > 0 && e.interval != "" {
		limit = fmt.Sprintf("its start limit (%d starts in %s)", e.burst, e.interval)
	}
	when := "once the limit's interval has passed"
	if !e.allowedBy.IsZero() {
		when = "by " + e.allowedBy.UTC().Format(time.RFC3339) + " at the latest"
	}
	return fmt.Sprintf("%s: systemd refused to start bgp.service because of %s, so bgp.service is not running; systemd allows another start %s, or at once after `systemctl reset-failed bgp` (the agent does not reset the host's limit)", frrMigrationStartLimitHit, limit, when)
}

func (e *frrMigrationStartLimitError) Unwrap() error { return frrMigrationStartLimitHit }

var frrMigrationTimespanPart = regexp.MustCompile(`^([0-9]+)(?:\.([0-9]+))?(us|ms|s|min|h|d|w|month|y)$`)

// frrMigrationTimespan parses a systemd time span as systemctl show prints
// it ("20min", "1h 30min", "1.500000s"). "infinity" and anything else is not
// a span.
func frrMigrationTimespan(s string) (time.Duration, bool) {
	units := map[string]time.Duration{"us": time.Microsecond, "ms": time.Millisecond, "s": time.Second, "min": time.Minute, "h": time.Hour, "d": 24 * time.Hour, "w": 7 * 24 * time.Hour, "month": 2629800 * time.Second, "y": 31557600 * time.Second}
	parts := strings.Fields(s)
	if len(parts) == 0 || len(parts) > 9 {
		return 0, false
	}
	var total time.Duration
	for _, p := range parts {
		m := frrMigrationTimespanPart.FindStringSubmatch(p)
		if m == nil || len(m[1]) > 9 || len(m[2]) > 9 {
			return 0, false
		}
		whole, _ := strconv.ParseInt(m[1], 10, 64)
		total += time.Duration(whole) * units[m[3]]
		if m[2] != "" {
			frac, _ := strconv.ParseFloat("0."+m[2], 64)
			total += time.Duration(frac * float64(units[m[3]]))
		}
	}
	return total, total > 0
}

// frrMigrationStartLimit returns a *frrMigrationStartLimitError when
// bgp.service's last start was refused by its start limit, else nil. A
// failed read is nil: the caller's own error stands.
func frrMigrationStartLimit(ctx context.Context) error {
	data, err := runFRRMigration(ctx, frrMigrationStartLimitProbe)
	if err != nil {
		return nil
	}
	fields := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			return nil
		}
		fields[key] = value
	}
	if fields["Result"] != "start-limit-hit" {
		return nil
	}
	e := &frrMigrationStartLimitError{}
	if burst, err := strconv.Atoi(fields["StartLimitBurst"]); err == nil && burst > 0 && burst < 1000 {
		e.burst = burst
	}
	if d, ok := frrMigrationTimespan(fields["StartLimitIntervalUSec"]); ok {
		e.interval = fields["StartLimitIntervalUSec"]
		e.allowedBy = time.Now().Add(d)
	}
	return e
}
