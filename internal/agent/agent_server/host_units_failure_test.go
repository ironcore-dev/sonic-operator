// SPDX-License-Identifier: Apache-2.0

package agent_server

import (
	"errors"
	"strings"
	"testing"

	"github.com/kubermatic-labs/sonic-operator/internal/agent/host"
)

// A host unit directory the agent refuses stops it before it recovers its
// host journal: the fatal message names a pending host transaction and says
// that the host recovery watchdog still rolls it back at its deadline, and
// what happens without the watchdog (kubermatic-labs/sonic-operator#209).
func TestHostUnitsFailureNamesThePendingHostTransaction(t *testing.T) {
	refused := errors.New("host unit directory /var/lib/units: mode drwxr-xr-x and not empty")
	journal := "/var/lib/sonic-operator-host-journal"
	recovery := []string{
		"the host recovery watchdog (sonic-operator-host-recovery.timer) rolls it back at its deadline even though the agent does not start",
		"if the watchdog is not running it stays pending until the host unit directory is fixed and the agent restarts",
	}
	for name, tc := range map[string]struct {
		journal string
		// pending are the answers of the checks, in order.
		pending []error
		want    []string
		not     []string
	}{
		"no journal":      {"", nil, []string{"invalid host units: " + refused.Error()}, []string{"host transaction"}},
		"nothing pending": {journal, []error{nil}, []string{"invalid host units: " + refused.Error()}, []string{"host transaction"}},
		"pending": {journal, []error{host.ErrConflict, host.ErrConflict}, append([]string{
			"invalid host units: " + refused.Error(),
			"a host transaction is pending in the host journal " + journal,
		}, recovery...), []string{"not rolled back", "was just pending"}},
		// A conflict that is gone at the second look: the record changed
		// while it was read, or the transaction just ended.
		"changed while read": {journal, []error{host.ErrConflict, nil}, append([]string{
			"a host transaction is or was just pending in the host journal " + journal,
		}, recovery...), nil},
		"unreadable": {journal, []error{host.ErrStorage}, append([]string{
			"whether a host transaction is pending in the host journal " + journal + " is unknown",
			host.ErrStorage.Error(),
		}, recovery...), nil},
	} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			msg := hostUnitsFailure(refused, tc.journal, func(dir string) error {
				if dir != journal {
					t.Errorf("checked %q", dir)
				}
				if calls >= len(tc.pending) {
					t.Fatalf("checked %d times", calls+1)
				}
				calls++
				return tc.pending[calls-1]
			})
			if calls != len(tc.pending) {
				t.Errorf("checked %d times, want %d", calls, len(tc.pending))
			}
			for _, w := range tc.want {
				if !strings.Contains(msg, w) {
					t.Errorf("message %q lacks %q", msg, w)
				}
			}
			for _, n := range tc.not {
				if strings.Contains(msg, n) {
					t.Errorf("message %q has %q", msg, n)
				}
			}
		})
	}
}
