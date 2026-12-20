// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package ztp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	networkingv1alpha1 "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/enrollment"
)

const matchingSwitchRemoteAddr = "192.0.2.10:1234"

func TestConfigMapHandlerServesMatchingSwitchScript(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := networkingv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&networkingv1alpha1.Switch{
			ObjectMeta: metav1.ObjectMeta{Name: "leaf-01"},
			Spec: networkingv1alpha1.SwitchSpec{
				ZTP: &networkingv1alpha1.ZTP{
					SourceAddress: "192.0.2.10",
					ScriptRef:     &networkingv1alpha1.ZTPConfigMapReference{Namespace: "provisioning", Name: "leaf-01-ztp", Key: "ztp.sh"},
				},
				Containers: []networkingv1alpha1.Container{{
					Name:  "ignored-in-configmap-mode",
					Image: "example.invalid/ignored:latest",
				}},
			},
		},
		&corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: "provisioning", Name: "leaf-01-ztp"},
			Data:       map[string]string{"ztp.sh": "#!/bin/bash\necho configured\n"},
		},
	).Build()

	mux := http.NewServeMux()
	RegisterConfigMap(mux, c)
	req := httptest.NewRequest(http.MethodGet, "http://provisioning.example/ztp", nil)
	req.RemoteAddr = matchingSwitchRemoteAddr
	response := httptest.NewRecorder()

	mux.ServeHTTP(response, req)

	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d: %s", response.Code, http.StatusOK, response.Body.String())
	}
	if got, want := response.Body.String(), "#!/bin/bash\necho configured\n"; got != want {
		t.Errorf("body = %q, want %q", got, want)
	}
	if got, want := response.Header().Get("Content-Type"), "text/x-shellscript; charset=utf-8"; got != want {
		t.Errorf("Content-Type = %q, want %q", got, want)
	}
}

func TestConfigMapHandlerDoesNotFallBackForUnknownSwitch(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := networkingv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	RegisterConfigMap(mux, fake.NewClientBuilder().WithScheme(scheme).Build())
	req := httptest.NewRequest(http.MethodGet, "http://provisioning.example/ztp", nil)
	req.RemoteAddr = "192.0.2.99:1234"
	response := httptest.NewRecorder()

	mux.ServeHTTP(response, req)

	if response.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want %d", response.Code, http.StatusInternalServerError)
	}
	if got := response.Body.String(); got == "" {
		t.Error("expected an error body for an unknown switch")
	}
}

func TestGeneratedHandlerRendersCompleteSwitchScript(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := networkingv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	kubeconfigPath := filepath.Join(t.TempDir(), "kubeconfig")
	if err := os.WriteFile(kubeconfigPath, []byte("apiVersion: v1\nkind: Config\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	wireletUID := int64(65532)
	agentUID := int64(0)

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&networkingv1alpha1.Switch{
			ObjectMeta: metav1.ObjectMeta{Name: "switch-1"},
			Spec: networkingv1alpha1.SwitchSpec{
				Hostname: "switch-1.lab.example",
				ZTP: &networkingv1alpha1.ZTP{
					SourceAddress: "192.0.2.10",
				},
				Volumes: []networkingv1alpha1.Volume{
					{Name: "dbus", HostPath: &networkingv1alpha1.HostPathVolumeSource{Path: "/var/run/dbus"}},
					{Name: "sonic-version", HostPath: &networkingv1alpha1.HostPathVolumeSource{Path: "/etc/sonic/sonic_version.yml"}},
					{Name: "host-units", HostPath: &networkingv1alpha1.HostPathVolumeSource{Path: "/var/lib/sonic-operator-host-units"}},
				},
				Containers: []networkingv1alpha1.Container{
					{
						Name:                    "wirelet",
						Image:                   "ghcr.io/hardikdr/wirelet:fixed-1",
						HostPID:                 true,
						SecurityContext:         &networkingv1alpha1.ContainerSecurityContext{Privileged: true, RunAsUser: &wireletUID, RunAsGroup: &wireletUID},
						Args:                    []string{"--name=switch-1", "--interface=Ethernet0"},
						InjectControlKubeconfig: true,
					},
					{
						Name:    "sonic-agent",
						Image:   "ghcr.io/giluerre/sonic-agent:latest",
						Command: []string{"/switch-agent-server"},
						Args:    []string{"-port", "57400", "-host-unit-dir", "/var/lib/sonic-operator-host-units"},
						SecurityContext: &networkingv1alpha1.ContainerSecurityContext{
							RunAsUser: &agentUID,
						},
						VolumeMounts: []networkingv1alpha1.VolumeMount{
							{Name: "dbus", MountPath: "/var/run/dbus"},
							{Name: "sonic-version", MountPath: "/etc/sonic/sonic_version.yml", ReadOnly: true},
							{Name: "host-units", MountPath: "/var/lib/sonic-operator-host-units"},
						},
					},
				},
				NextBootMode: networkingv1alpha1.NextBootModeInstallOS,
			},
		},
	).Build()

	mux := http.NewServeMux()
	RegisterGenerated(mux, c, GeneratedOptions{ControlKubeconfigFile: kubeconfigPath})
	req := httptest.NewRequest(http.MethodGet, "http://provisioning.example/ztp", nil)
	req.RemoteAddr = matchingSwitchRemoteAddr
	response := httptest.NewRecorder()

	mux.ServeHTTP(response, req)

	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d: %s", response.Code, http.StatusOK, response.Body.String())
	}
	body := response.Body.String()
	wantBody, err := os.ReadFile("testdata/generated-mode.golden.sh")
	if err != nil {
		t.Fatal(err)
	}
	if body != string(wantBody) {
		t.Errorf("rendered script differs from testdata/generated-mode.golden.sh\ngot:\n%s\nwant:\n%s", body, wantBody)
	}
	for _, want := range []string{
		"#!/bin/bash",
		"set -euo pipefail",
		"config hostname 'switch-1.lab.example'",
		"printf '%s' 'YXBpVmVyc2lvbjogdjEKa2luZDogQ29uZmlnCg==' | base64 -d >'/etc/sonic-operator/credentials/wirelet/control-kubeconfig'",
		"chown 65532:65532 '/etc/sonic-operator/credentials/wirelet/control-kubeconfig'",
		"chmod 0600 '/etc/sonic-operator/credentials/wirelet/control-kubeconfig'",
		"docker pull 'ghcr.io/hardikdr/wirelet:fixed-1'",
		"docker run -d --name 'wirelet' --network host --pid host --privileged --restart unless-stopped --user '65532:65532'",
		"-e KUBECONFIG=/var/run/sonic-operator/control-kubeconfig",
		"-v '/etc/sonic-operator/credentials/wirelet/control-kubeconfig:/var/run/sonic-operator/control-kubeconfig:ro'",
		"'--name=switch-1' '--interface=Ethernet0'",
		"docker run -d --name 'sonic-agent' --network host --restart unless-stopped --user '0' -v '/var/run/dbus:/var/run/dbus:rw' -v '/etc/sonic/sonic_version.yml:/etc/sonic/sonic_version.yml:ro' -v '/var/lib/sonic-operator-host-units:/var/lib/sonic-operator-host-units:rw' --entrypoint '/switch-agent-server' 'ghcr.io/giluerre/sonic-agent:latest' '-port' '57400' '-host-unit-dir' '/var/lib/sonic-operator-host-units'",
		"sonic_operator_host_unit_dir '/var/lib/sonic-operator-host-units' &&",
		"install -d -m 0700 -o root -g root -- \"$1\"",
		"if [ -e '/var/lib/sonic-operator/ztp-host-unit-refused' ]; then",
		"What=LABEL=ONIE-BOOT",
		"sonic-operator-onie-install.service",
		"set next_entry=ONIE",
		"set onie_mode=install",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("response does not contain %q:\n%s", want, body)
		}
	}
	if strings.Index(body, "# Configure ONIE install discovery") > strings.Index(body, "config hostname") {
		t.Error("ONIE boot lifecycle configuration must be rendered before hostname configuration")
	}
	if !strings.Contains(body, "sonic-operator: container wirelet failed; continuing") {
		t.Errorf("response does not isolate bootstrap-container failures:\n%s", body)
	}

	scriptPath := filepath.Join(t.TempDir(), "generated-ztp.sh")
	if err := os.WriteFile(scriptPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if output, err := exec.Command("bash", "-n", scriptPath).CombinedOutput(); err != nil {
		t.Fatalf("generated script is not valid Bash: %v: %s", err, output)
	}
}

func TestGeneratedHandlerRejectsMissingControlKubeconfig(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := networkingv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&networkingv1alpha1.Switch{
			ObjectMeta: metav1.ObjectMeta{Name: "switch-1"},
			Spec: networkingv1alpha1.SwitchSpec{
				ZTP: &networkingv1alpha1.ZTP{
					SourceAddress: "192.0.2.10",
				},
				Containers: []networkingv1alpha1.Container{{
					Name:                    "wirelet",
					Image:                   "example.invalid/wirelet:latest",
					InjectControlKubeconfig: true,
				}},
			},
		},
	).Build()

	mux := http.NewServeMux()
	RegisterGenerated(mux, c, GeneratedOptions{})
	req := httptest.NewRequest(http.MethodGet, "http://provisioning.example/ztp", nil)
	req.RemoteAddr = matchingSwitchRemoteAddr
	response := httptest.NewRecorder()

	mux.ServeHTTP(response, req)

	if response.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want %d: %s", response.Code, http.StatusInternalServerError, response.Body.String())
	}
	if !strings.Contains(response.Body.String(), "bootstrap-control-kubeconfig-file") {
		t.Errorf("response = %q, want missing kubeconfig error", response.Body.String())
	}
}

func TestRenderGeneratedScriptDefaultsHostnameToSwitchName(t *testing.T) {
	switchObject := &networkingv1alpha1.Switch{
		ObjectMeta: metav1.ObjectMeta{Name: "leaf-1"},
	}

	script, err := renderGeneratedScript(switchObject, "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(script, "config hostname 'leaf-1'") {
		t.Errorf("generated script does not default hostname to switch name:\n%s", script)
	}
}

func TestShellQuoteRoundTripsThroughBash(t *testing.T) {
	tests := map[string]string{
		"empty":             "",
		"simple":            "simple",
		"spaces":            "contains spaces",
		"single quote":      "a'b",
		"command expansion": `$(echo unsafe)`,
	}

	for name, value := range tests {
		t.Run(name, func(t *testing.T) {
			output, err := exec.Command("bash", "-c", "printf '%s' "+shellQuote(value)).CombinedOutput()
			if err != nil {
				t.Fatalf("executing quoted value: %v: %s", err, output)
			}
			if got := string(output); got != value {
				t.Errorf("round-trip = %q, want %q", got, value)
			}
		})
	}
}

type refusingIssuer struct{ err error }

func (i refusingIssuer) IssueToken(context.Context, *networkingv1alpha1.Switch) (string, error) {
	return "", i.err
}

// When the switch's window can issue no token any more (closed, redeemed,
// or out of reissues), the script is served without the enrollment
// bootstrap instead of being withheld. A window that is not open yet, an
// internal error, and a script that would carry the control kubeconfig are
// still refused.
func TestGeneratedHandlerServesScriptWithoutTokenOnceTheWindowIsSpent(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := networkingv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	kubeconfigPath := filepath.Join(t.TempDir(), "kubeconfig")
	if err := os.WriteFile(kubeconfigPath, []byte("apiVersion: v1\nkind: Config\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	uid := int64(1000)
	newSwitch := func(inject bool) *networkingv1alpha1.Switch {
		sw := &networkingv1alpha1.Switch{
			ObjectMeta: metav1.ObjectMeta{Name: "switch-1"},
			Spec: networkingv1alpha1.SwitchSpec{
				Hostname: "switch-1.lab.example", ZTP: &networkingv1alpha1.ZTP{SourceAddress: "192.0.2.10"}, ProvisioningGeneration: 1,
			},
		}
		if inject {
			sw.Spec.Containers = []networkingv1alpha1.Container{{Name: "wirelet", Image: "example.invalid/wirelet:1", InjectControlKubeconfig: true,
				SecurityContext: &networkingv1alpha1.ContainerSecurityContext{RunAsUser: &uid}}}
		}
		return sw
	}
	refusal := func(status int, reason string) error {
		return &enrollment.Error{Status: status, Reason: reason, Msg: "refused: " + reason}
	}
	for _, tc := range []struct {
		name     string
		err      error
		inject   bool
		wantCode int
	}{
		{"window closed", refusal(http.StatusForbidden, enrollment.ReasonWindowClosed), false, http.StatusOK},
		{"token already redeemed", refusal(http.StatusConflict, enrollment.ReasonAlreadyRedeemed), false, http.StatusOK},
		{"too many tokens", refusal(http.StatusForbidden, enrollment.ReasonTooManyTokens), false, http.StatusOK},
		{"window not open yet", refusal(http.StatusServiceUnavailable, enrollment.ReasonWindowNotOpen), false, http.StatusServiceUnavailable},
		{"missing identity", refusal(http.StatusForbidden, enrollment.ReasonMissingIdentity), false, http.StatusForbidden},
		{"internal error", errors.New("boom"), false, http.StatusInternalServerError},
		{"window closed, control kubeconfig", refusal(http.StatusForbidden, enrollment.ReasonWindowClosed), true, http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(newSwitch(tc.inject)).Build()
			mux := http.NewServeMux()
			RegisterGenerated(mux, c, GeneratedOptions{ControlKubeconfigFile: kubeconfigPath, Enrollment: &EnrollmentOptions{
				Issuer: refusingIssuer{tc.err}, APIServer: "https://api.example:6443",
			}})
			req := httptest.NewRequest(http.MethodGet, "http://provisioning.example/ztp", nil)
			req.RemoteAddr = matchingSwitchRemoteAddr
			response := httptest.NewRecorder()
			mux.ServeHTTP(response, req)
			if response.Code != tc.wantCode {
				t.Fatalf("status = %d, want %d: %s", response.Code, tc.wantCode, response.Body.String())
			}
			body := response.Body.String()
			if tc.wantCode != http.StatusOK {
				if strings.Contains(body, "config hostname") {
					t.Fatalf("refused response carries the script:\n%s", body)
				}
				return
			}
			if !strings.Contains(body, "config hostname 'switch-1.lab.example'") || strings.Contains(body, enrollment.BootstrapPath) {
				t.Fatalf("want the script without the enrollment bootstrap:\n%s", body)
			}
			if !strings.Contains(body, "no enrollment bootstrap") {
				t.Errorf("the script does not say why it carries no bootstrap:\n%s", body)
			}
			var e *enrollment.Error
			_ = errors.As(tc.err, &e)
			if got := response.Header().Get(EnrollmentHeader); got != e.Reason {
				t.Errorf("%s = %q, want %q", EnrollmentHeader, got, e.Reason)
			}
			scriptPath := filepath.Join(t.TempDir(), "ztp.sh")
			if err := os.WriteFile(scriptPath, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			if output, err := exec.Command("bash", "-n", scriptPath).CombinedOutput(); err != nil {
				t.Fatalf("script is not valid Bash: %v: %s", err, output)
			}
		})
	}
}

// TestGeneratedScriptPersistsOnlyTheHostname runs the rendered script against
// a saved configuration. It must not run config save, which would also write
// an applied but unconfirmed SwitchConfig generation (#161), and must keep
// every other saved entry.
func TestGeneratedScriptPersistsOnlyTheHostname(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not available")
	}
	script, err := renderGeneratedScript(&networkingv1alpha1.Switch{
		ObjectMeta: metav1.ObjectMeta{Name: "leaf-1"},
		Spec:       networkingv1alpha1.SwitchSpec{Hostname: "leaf-1.lab.example"},
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(script, "config save") {
		t.Fatalf("generated script runs config save:\n%s", script)
	}
	dir := t.TempDir()
	configDB := filepath.Join(dir, "config_db.json")
	script = strings.ReplaceAll(script, "/etc/sonic/config_db.json", configDB)
	bin := filepath.Join(dir, "bin")
	calls := filepath.Join(dir, "calls")
	if err := os.Mkdir(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	stub := "#!/bin/sh\necho \"$*\" >>" + shellQuote(calls) + "\n[ \"$1\" != save ]\n"
	if err := os.WriteFile(filepath.Join(bin, "config"), []byte(stub), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "sync"), []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	scriptPath := filepath.Join(dir, "ztp.sh")
	if err := os.WriteFile(scriptPath, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	run := func() {
		t.Helper()
		cmd := exec.Command("bash", scriptPath)
		cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("script failed: %v: %s", err, out)
		}
	}

	saved := `{"DEVICE_METADATA":{"localhost":{"hostname":"sonic","hwsku":"Force10-S6000"}},"VLAN":{"Vlan10":{"vlanid":"10"}}}`
	if err := os.WriteFile(configDB, []byte(saved), 0o644); err != nil {
		t.Fatal(err)
	}
	run()
	var got map[string]map[string]map[string]string
	data, err := os.ReadFile(configDB)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("saved configuration is not valid JSON: %v: %s", err, data)
	}
	if got["DEVICE_METADATA"]["localhost"]["hostname"] != "leaf-1.lab.example" ||
		got["DEVICE_METADATA"]["localhost"]["hwsku"] != "Force10-S6000" ||
		got["VLAN"]["Vlan10"]["vlanid"] != "10" {
		t.Errorf("saved configuration = %s", data)
	}
	if info, err := os.Stat(configDB); err != nil || info.Mode().Perm() != 0o644 {
		t.Errorf("saved configuration mode = %v, %v; want 0644", info.Mode(), err)
	}
	callLog, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	if string(callLog) != "hostname leaf-1.lab.example\n" {
		t.Errorf("config calls = %q, want only the hostname", callLog)
	}

	// A re-run with the hostname already saved leaves the file untouched.
	before, err := os.Stat(configDB)
	if err != nil {
		t.Fatal(err)
	}
	run()
	after, err := os.Stat(configDB)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) {
		t.Error("a re-run rewrote the saved configuration although the hostname was saved")
	}
}
