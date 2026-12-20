// SPDX-License-Identifier: Apache-2.0

package ztp

import (
	"strings"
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
		if got, err := hostUnitDir(networkingv1alpha1.Container{Args: tc.args, VolumeMounts: tc.mounts}, volumes); err != nil || got != tc.want {
			t.Errorf("%q: %q %v, want %q", tc.args, got, err, tc.want)
		}
	}
}

// A shared system directory is refused: the script would make it private
// (install -d -m 0700), and /tmp would lose its sticky bit.
func TestHostUnitDirRefusesSharedDirectories(t *testing.T) {
	volumes := map[string]string{"tmp": "/tmp", "units": "/var/lib/units"}
	for _, tc := range []struct {
		args   []string
		mounts []networkingv1alpha1.VolumeMount
	}{
		{[]string{"-host-unit-dir", "/tmp"}, nil},
		{[]string{"-host-unit-dir", "/var/lib/"}, nil},
		{[]string{"--host-unit-dir=/units"}, []networkingv1alpha1.VolumeMount{{Name: "tmp", MountPath: "/units"}}},
		{[]string{"-host-unit-dir", "/units", "-host-unit-host-dir", "/var/tmp"}, nil},
		{[]string{"-host-unit-dir", "/etc", "-host-unit-host-dir", "/var/lib/units"}, nil},
	} {
		if got, err := hostUnitDir(networkingv1alpha1.Container{Args: tc.args, VolumeMounts: tc.mounts}, volumes); err == nil || !strings.Contains(err.Error(), "shared system directory") {
			t.Errorf("%q: %q %v", tc.args, got, err)
		}
	}
	sw := &networkingv1alpha1.Switch{}
	sw.Name = "leaf-1"
	sw.Spec.Containers = []networkingv1alpha1.Container{{Name: "sonic-agent", Image: "agent", Args: []string{"-host-unit-dir", "/tmp"}}}
	if _, err := renderGeneratedScript(sw, "/nonexistent/control-kubeconfig"); err == nil || !strings.Contains(err.Error(), "shared system directory") {
		t.Errorf("rendered with /tmp: %v", err)
	}
}
