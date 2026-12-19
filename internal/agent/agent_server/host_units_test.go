// SPDX-License-Identifier: Apache-2.0

package agent_server

import (
	"testing"

	"github.com/kubermatic-labs/sonic-operator/internal/agent/nativeprog"
)

func TestHostUnitDirs(t *testing.T) {
	for _, tc := range []struct {
		dir, host string
		want      *nativeprog.HostDir
		err       bool
	}{
		{"", "", nil, false},
		{"", "/var/lib/units", nil, true},
		{"/var/lib/units", "", &nativeprog.HostDir{Container: "/var/lib/units", Host: "/var/lib/units"}, false},
		{"/units", "/var/lib/units", &nativeprog.HostDir{Container: "/units", Host: "/var/lib/units"}, false},
	} {
		got, err := hostUnitDirs(tc.dir, tc.host)
		if (err != nil) != tc.err || (got == nil) != (tc.want == nil) || got != nil && *got != *tc.want {
			t.Errorf("%q %q: %v %v", tc.dir, tc.host, got, err)
		}
	}
}
