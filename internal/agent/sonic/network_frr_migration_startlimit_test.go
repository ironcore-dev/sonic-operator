// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"
	"time"
)

const frrMigrationStartLimitArgs = "systemctl show bgp.service -p Result -p StartLimitBurst -p StartLimitIntervalUSec"

// A restart of bgp.service that systemd refuses for its start limit (SONiC:
// 3 starts in 20 minutes) is reported as such, with the limit and the latest
// time another start is allowed, not as a failed or timed-out restart
// (kubermatic-labs/sonic-operator#188).
func TestFRRMigrationRestartReportsTheStartLimit(t *testing.T) {
	for _, tc := range []struct {
		name, result, reason string
		interval             string
		wait                 time.Duration
	}{
		{"start-limit", "start-limit-hit", "BGPServiceStartLimitHit", "20min", 20 * time.Minute},
		{"start-limit-unknown-interval", "start-limit-hit", "BGPServiceStartLimitHit", "infinity", 0},
		{"other-failure", "exit-code", "RestartFailedOrTimedOut", "20min", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.WithValue(t.Context(), routingCommandRunnerKey{}, routingCommandRunner(func(cmd *exec.Cmd) ([]byte, error) {
				switch strings.Join(cmd.Args, " ") {
				case "systemctl restart bgp.service":
					return nil, errors.New("job result failed secret-sensitive-output")
				case frrMigrationStartLimitArgs:
					return []byte("Result=" + tc.result + "\nStartLimitBurst=3\nStartLimitIntervalUSec=" + tc.interval + "\n"), nil
				}
				t.Errorf("unexpected command %q", cmd.Args)
				return nil, errors.New("unexpected")
			}))
			before := time.Now()
			_, err := runFRRMigration(ctx, frrMigrationRestart)
			after := time.Now()
			if got := frrMigrationReason(err); got != tc.reason {
				t.Fatalf("reason %q, want %q: %v", got, tc.reason, err)
			}
			if strings.Contains(err.Error(), "secret-sensitive-output") {
				t.Fatal("raw diagnostic leaked")
			}
			if tc.reason != "BGPServiceStartLimitHit" {
				return
			}
			if !strings.Contains(err.Error(), "reset-failed bgp") || !strings.Contains(err.Error(), "bgp.service is not running") {
				t.Errorf("message %q", err)
			}
			var limit *frrMigrationStartLimitError
			if !errors.As(err, &limit) {
				t.Fatalf("not a start limit error: %v", err)
			}
			if tc.wait == 0 {
				if !limit.allowedBy.IsZero() || !strings.Contains(err.Error(), "once the limit's interval has passed") {
					t.Errorf("unknown interval reported as %v: %v", limit.allowedBy, err)
				}
				return
			}
			if limit.allowedBy.Before(before.Add(tc.wait)) || limit.allowedBy.After(after.Add(tc.wait)) {
				t.Errorf("allowed by %v, want now + %v", limit.allowedBy, tc.wait)
			}
			if !strings.Contains(err.Error(), "3 starts in 20min") || !strings.Contains(err.Error(), limit.allowedBy.UTC().Format(time.RFC3339)) {
				t.Errorf("message %q", err)
			}
		})
	}
}

// A preflight that finds bgp.service stopped by its start limit says so
// instead of ServiceNotReady.
func TestFRRMigrationPreflightReportsTheStartLimit(t *testing.T) {
	f := newFRRMigrationFixture()
	ctx := context.WithValue(t.Context(), routingCommandRunnerKey{}, routingCommandRunner(func(cmd *exec.Cmd) ([]byte, error) {
		switch args := strings.Join(cmd.Args, " "); {
		case args == frrMigrationStartLimitArgs:
			return []byte("Result=start-limit-hit\nStartLimitBurst=3\nStartLimitIntervalUSec=20min\n"), nil
		case strings.HasPrefix(args, "systemctl show bgp.service"):
			return []byte("ActiveState=failed\nSubState=failed\nResult=start-limit-hit\nInvocationID=\n"), nil
		}
		return f.run(cmd)
	}))
	_, err := inspectFRRMigration(ctx, frrMigrationTestDB())
	if got := frrMigrationReason(err); got != "BGPServiceStartLimitHit" {
		t.Fatalf("reason %q: %v", got, err)
	}
	// Without the start limit the reason stays ServiceNotReady.
	ctx = context.WithValue(t.Context(), routingCommandRunnerKey{}, routingCommandRunner(func(cmd *exec.Cmd) ([]byte, error) {
		switch args := strings.Join(cmd.Args, " "); {
		case args == frrMigrationStartLimitArgs:
			return []byte("Result=exit-code\nStartLimitBurst=3\nStartLimitIntervalUSec=20min\n"), nil
		case strings.HasPrefix(args, "systemctl show bgp.service"):
			return []byte("ActiveState=failed\nSubState=failed\nResult=exit-code\nInvocationID=\n"), nil
		}
		return f.run(cmd)
	}))
	if _, err := inspectFRRMigration(ctx, frrMigrationTestDB()); frrMigrationReason(err) != "ServiceNotReady" {
		t.Fatalf("reason %q", frrMigrationReason(err))
	}
}

func TestFRRMigrationTimespan(t *testing.T) {
	for in, want := range map[string]time.Duration{
		"20min": 20 * time.Minute, "1h 30min": 90 * time.Minute, "1.500000s": 1500 * time.Millisecond, "10s": 10 * time.Second,
		"infinity": 0, "0": 0, "": 0, "20 min": 0, "5x": 0, "-1s": 0,
	} {
		got, ok := frrMigrationTimespan(in)
		if got != want || ok != (want > 0) {
			t.Errorf("%q: %v %v, want %v", in, got, ok, want)
		}
	}
}
