// SPDX-License-Identifier: Apache-2.0

package ztp

import (
	"testing"

	networkingv1alpha1 "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

func TestHostUnitDir(t *testing.T) {
	volumes := map[string]string{"units": "/var/lib/units"}
	mount := []networkingv1alpha1.VolumeMount{{Name: "units", MountPath: "/units"}}
	for _, tc := range []struct {
		args   []string
		mounts []networkingv1alpha1.VolumeMount
		want   string
	}{
		{nil, nil, ""},
		{[]string{"-host-unit-dir", "/var/lib/units"}, nil, "/var/lib/units"},
		{[]string{"--host-unit-dir=/units"}, mount, "/var/lib/units"},
		{[]string{"-host-unit-dir", "/units", "-host-unit-host-dir", "/srv/units"}, mount, "/srv/units"},
		{[]string{"-host-unit-dir", "relative"}, nil, ""},
		{[]string{"-host-unit-dir"}, nil, ""},
		{[]string{"-host-unit-host-dir", "/srv/units"}, nil, ""},
	} {
		if got := hostUnitDir(networkingv1alpha1.Container{Args: tc.args, VolumeMounts: tc.mounts}, volumes); got != tc.want {
			t.Errorf("%q: %q, want %q", tc.args, got, tc.want)
		}
	}
}
