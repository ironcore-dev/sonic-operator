// SPDX-License-Identifier: Apache-2.0

package ztp

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	networkingv1alpha1 "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/nativeprog"
)

// hostnameSaveScript renders the generated script of a switch whose agent
// has a host unit directory, with the saved configuration and that
// directory under dir, and stubs for config, docker, install and sync. It
// returns the script's path and the saved configuration's path.
func hostnameSaveScript(t *testing.T, dir string) (string, string) {
	t.Helper()
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not available")
	}
	script, err := renderGeneratedScript(&networkingv1alpha1.Switch{
		ObjectMeta: metav1.ObjectMeta{Name: "leaf-1"},
		Spec: networkingv1alpha1.SwitchSpec{
			Hostname: "leaf-1.lab.example",
			Containers: []networkingv1alpha1.Container{{
				Name: "sonic-agent", Image: "agent",
				Args: []string{"-host-unit-dir", "/var/lib/sonic-operator-host-units"},
			}},
		},
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(script, "/var/lib/sonic-operator-host-units/"+nativeprog.ConfigSaveLock) {
		t.Fatalf("the hostname save does not take the agent's save lock:\n%s", script)
	}
	configDB := filepath.Join(dir, "config_db.json")
	script = strings.ReplaceAll(script, "/etc/sonic/config_db.json", configDB)
	script = strings.ReplaceAll(script, "/var/lib/sonic-operator-host-units", filepath.Join(dir, "units"))
	script = strings.ReplaceAll(script, "/var/lib/sonic-operator/ztp-host-unit-refused", filepath.Join(dir, "ztp-host-unit-refused"))
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"config", "docker", "install", "sync"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	scriptPath := filepath.Join(dir, "ztp.sh")
	if err := os.WriteFile(scriptPath, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	return scriptPath, configDB
}

func hostnameSaveCommand(dir, scriptPath string) *exec.Cmd {
	cmd := exec.Command("bash", scriptPath)
	cmd.Env = append(os.Environ(), "PATH="+filepath.Join(dir, "bin")+":"+os.Getenv("PATH"))
	return cmd
}

// The hostname save holds the agent's save lock: while the agent saves the
// running configuration (holds the lock), the script waits, so it cannot
// put back the content from before that save (kubermatic-labs/sonic-operator#176).
func TestGeneratedScriptHostnameSaveWaitsForTheAgentsSave(t *testing.T) {
	dir := t.TempDir()
	scriptPath, configDB := hostnameSaveScript(t, dir)
	if err := os.Mkdir(filepath.Join(dir, "units"), 0o700); err != nil {
		t.Fatal(err)
	}
	lock, err := os.OpenFile(filepath.Join(dir, "units", nativeprog.ConfigSaveLock), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configDB, []byte(`{"DEVICE_METADATA":{"localhost":{"hostname":"sonic"}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := hostnameSaveCommand(dir, scriptPath)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		t.Fatalf("the script did not wait for the agent's save: %v: %s", err, out.String())
	case <-time.After(500 * time.Millisecond):
	}
	// The agent's save, made while it holds the lock, is kept.
	if err := os.WriteFile(configDB, []byte(`{"DEVICE_METADATA":{"localhost":{"hostname":"sonic"}},"VLAN":{"Vlan10":{"vlanid":"10"}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("script failed: %v: %s", err, out.String())
		}
	case <-time.After(30 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("the script did not finish after the lock was released")
	}
	data, err := os.ReadFile(configDB)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"leaf-1.lab.example"`) || !strings.Contains(string(data), `"Vlan10"`) {
		t.Errorf("saved configuration = %s", data)
	}
}

// A missing or broken saved configuration fails with a message that says
// what is wrong, not a Python traceback (kubermatic-labs/sonic-operator#178).
func TestGeneratedScriptHostnameSaveReportsAMissingConfiguration(t *testing.T) {
	for name, tc := range map[string]struct {
		content *string
		want    string
	}{
		"missing": {nil, "config_db.json does not exist: the switch has no saved configuration"},
		"broken":  {ptr("{not json"), "config_db.json is not a saved configuration"},
		"array":   {ptr("[]"), "config_db.json is not a saved configuration"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			scriptPath, configDB := hostnameSaveScript(t, dir)
			if tc.content != nil {
				if err := os.WriteFile(configDB, []byte(*tc.content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			out, err := hostnameSaveCommand(dir, scriptPath).CombinedOutput()
			if err == nil {
				t.Fatalf("script succeeded: %s", out)
			}
			if !strings.Contains(string(out), tc.want) || !strings.Contains(string(out), "the hostname is not saved") || strings.Contains(string(out), "Traceback") {
				t.Errorf("output %s", out)
			}
			if tc.content != nil {
				if data, _ := os.ReadFile(configDB); string(data) != *tc.content {
					t.Errorf("saved configuration changed to %s", data)
				}
			} else if _, err := os.Stat(configDB); err == nil {
				t.Error("a saved configuration was created")
			}
		})
	}
}

func ptr(s string) *string { return &s }
