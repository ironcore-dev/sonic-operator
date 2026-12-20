// SPDX-License-Identifier: Apache-2.0

package ztp

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	networkingv1alpha1 "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/nativeprog"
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

// A directory under /home, /etc or /root is refused, not only the exact
// shared directories: with -host-unit-host-dir /home/admin the script would
// make admin's home root's and private (kubermatic-labs/sonic-operator#209).
func TestHostUnitDirRefusesHomes(t *testing.T) {
	for _, args := range [][]string{
		{"-host-unit-dir", "/units", "-host-unit-host-dir", "/home/admin"},
		{"-host-unit-dir", "/home/admin"},
		{"-host-unit-dir", "/root/units"},
		{"-host-unit-dir", "/etc/sonic-operator/units"},
	} {
		if got, err := hostUnitDir(networkingv1alpha1.Container{Args: args}, nil); err == nil || !strings.Contains(err.Error(), "shared system directory") {
			t.Errorf("%q: %q %v", args, got, err)
		}
	}
	// The directory switches use today stays accepted.
	if got, err := hostUnitDir(networkingv1alpha1.Container{Args: []string{"-host-unit-dir", "/var/lib/sonic-operator-host-units"}}, nil); err != nil || got != "/var/lib/sonic-operator-host-units" {
		t.Errorf("default directory: %q %v", got, err)
	}
}

// The script uses an existing host unit directory only when it is the
// agent's own (the script's user's, holding only the agent's files) or an
// empty directory a container runtime made; anything else is refused and left
// unchanged (kubermatic-labs/sonic-operator#209).
func TestGeneratedScriptHostUnitDirectoryCheck(t *testing.T) {
	if _, err := exec.LookPath("stat"); err != nil {
		t.Skip("stat not available")
	}
	for name, tc := range map[string]struct {
		setup  func(t *testing.T, units string)
		accept bool
	}{
		"missing": {func(*testing.T, string) {}, true},
		"agent's own": {func(t *testing.T, units string) {
			mkdir(t, units, 0o700)
			writeFile(t, filepath.Join(units, nativeprog.ConfigSaveLock))
			writeFile(t, filepath.Join(units, ".input-123"))
			mkdir(t, filepath.Join(units, "sonic-operator-host-cfggen-ab.service"), 0o700)
		}, true},
		"empty, made by a container runtime": {func(t *testing.T, units string) { mkdir(t, units, 0o755) }, true},
		"a home": {func(t *testing.T, units string) {
			mkdir(t, units, 0o755)
			writeFile(t, filepath.Join(units, ".bashrc"))
		}, false},
		"private with a foreign file": {func(t *testing.T, units string) {
			mkdir(t, units, 0o700)
			writeFile(t, filepath.Join(units, "notes"))
		}, false},
		"agent's files but mode 0755": {func(t *testing.T, units string) {
			mkdir(t, units, 0o755)
			writeFile(t, filepath.Join(units, ".input-123"))
		}, false},
		"sticky": {func(t *testing.T, units string) { mkdir(t, units, 0o777|os.ModeSticky) }, false},
		"a link": {func(t *testing.T, units string) {
			target := units + ".target"
			mkdir(t, target, 0o755)
			if err := os.Symlink(target, units); err != nil {
				t.Fatal(err)
			}
		}, false},
		"a file": {func(t *testing.T, units string) { writeFile(t, units) }, false},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			scriptPath, configDB := hostnameSaveScript(t, dir)
			if err := os.WriteFile(configDB, []byte(`{}`), 0o644); err != nil {
				t.Fatal(err)
			}
			installed := filepath.Join(dir, "installed")
			if err := os.WriteFile(filepath.Join(dir, "bin", "install"), []byte("#!/bin/sh\necho \"$@\" >>"+installed+"\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			units := filepath.Join(dir, "units")
			tc.setup(t, units)
			var before os.FileInfo
			if info, err := os.Lstat(units); err == nil {
				before = info
			}
			// The lock file in a directory that is not the agent's own, or
			// in a link's target: the hostname save must not create it.
			foreignLock := filepath.Join(units, nativeprog.ConfigSaveLock)
			_, lockErr := os.Stat(foreignLock)
			lockExisted := lockErr == nil
			out, err := hostnameSaveCommand(dir, scriptPath).CombinedOutput()
			got, _ := os.ReadFile(installed)
			if accepted := strings.Contains(string(got), units); accepted != tc.accept {
				t.Errorf("accepted %v, want %v: install %q, output %s", accepted, tc.accept, got, out)
			}
			marker, _ := os.ReadFile(filepath.Join(dir, "ztp-host-unit-refused"))
			if tc.accept {
				if err != nil || len(marker) != 0 {
					t.Fatalf("script failed: %v, marker %q: %s", err, marker, out)
				}
				return
			}
			// Refused: named in the marker, the script exits non-zero
			// after it ran to its end, and the directory is unchanged.
			if err == nil || string(marker) != units+"\n" {
				t.Errorf("refusal not reported: exit %v, marker %q", err, marker)
			}
			if !strings.Contains(string(out), "host unit directory "+units) || !strings.Contains(string(out), "container sonic-agent failed") || !strings.Contains(string(out), "host unit directory refused, its container is not started") {
				t.Errorf("output %s", out)
			}
			if info, err := os.Lstat(units); err != nil || info.Mode() != before.Mode() {
				t.Errorf("directory changed: %v %v", info, err)
			}
			if _, err := os.Stat(foreignLock); err == nil && !lockExisted {
				t.Errorf("the hostname save created %s in a directory that is not the agent's", foreignLock)
			}
		})
	}
}

func mkdir(t *testing.T, p string, mode os.FileMode) {
	t.Helper()
	if err := os.Mkdir(p, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
}

func writeFile(t *testing.T, p string) {
	t.Helper()
	if err := os.WriteFile(p, nil, 0o600); err != nil {
		t.Fatal(err)
	}
}
