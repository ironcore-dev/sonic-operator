// SPDX-License-Identifier: Apache-2.0

package agent_server

import (
	"errors"
	"strings"
	"testing"

	"github.com/kubermatic-labs/sonic-operator/internal/agent/host"
)

// A host unit directory the agent refuses stops it before it recovers its
// host journal: the fatal message says that a pending host transaction stays
// pending until the directory is fixed (kubermatic-labs/sonic-operator#209).
func TestHostUnitsFailureNamesThePendingHostTransaction(t *testing.T) {
	refused := errors.New("host unit directory /var/lib/units: mode drwxr-xr-x and not empty")
	journal := "/var/lib/sonic-operator-host-journal"
	for name, tc := range map[string]struct {
		journal string
		pending error
		want    []string
		not     []string
	}{
		"no journal":      {"", nil, []string{"invalid host units: " + refused.Error()}, []string{"host transaction"}},
		"nothing pending": {journal, nil, []string{"invalid host units: " + refused.Error()}, []string{"host transaction"}},
		"pending": {journal, host.ErrConflict, []string{
			"invalid host units: " + refused.Error(),
			"a host transaction is pending in the host journal " + journal,
			"stays pending (not rolled back)",
			"fix the host unit directory and restart the agent",
		}, nil},
		"unreadable": {journal, host.ErrStorage, []string{
			"whether a host transaction is pending in the host journal " + journal + " is unknown",
			host.ErrStorage.Error(),
		}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			msg := hostUnitsFailure(refused, tc.journal, func(dir string) error {
				if dir != journal {
					t.Errorf("checked %q", dir)
				}
				return tc.pending
			})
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
