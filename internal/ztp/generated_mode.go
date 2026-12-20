// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package ztp

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"os"
	"path"
	"strconv"
	"strings"
	"text/template"

	networkingv1alpha1 "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/nativeprog"
)

var generatedModeTemplate = template.Must(
	template.New("generated-mode.sh.gotmpl").
		Funcs(template.FuncMap{"shellQuote": shellQuote}).
		ParseFS(templateFS, "templates/generated-mode.sh.gotmpl"),
)

type generatedModeTemplateData struct {
	SwitchName    string
	Hostname      string
	ConfigureONIE bool
	Enrollment    *generatedModeEnrollmentData
	// EnrollmentSkipped says why a switch that enrolls gets no bootstrap.
	EnrollmentSkipped string
	Containers        []generatedModeContainerData
	// ConfigSaveLock is the host path of the agent's config save lock (in
	// its host unit directory), which the hostname save holds; empty when
	// no container has a host unit directory.
	ConfigSaveLock string
}

type generatedModeEnrollmentData struct {
	Dir              string
	Path             string
	EncodedBootstrap string
}

type generatedModeContainerData struct {
	Name         string
	Image        string
	HostPID      bool
	Privileged   bool
	DockerUser   string
	VolumeMounts []string
	// HostUnitDir is the host directory of the agent's host units
	// (-host-unit-dir), created private before the container starts.
	HostUnitDir              string
	InjectControlKubeconfig  bool
	EncodedControlKubeconfig string
	ControlKubeconfigPath    string
	Entrypoint               string
	Command                  []string
	Args                     []string
	FailureMessage           string
}

func renderGeneratedScript(switchObject *networkingv1alpha1.Switch, controlKubeconfigFilePath string) (string, error) {
	data, err := buildGeneratedModeTemplateData(switchObject, controlKubeconfigFilePath)
	if err != nil {
		return "", err
	}
	return executeGeneratedScript(data)
}

func executeGeneratedScript(data *generatedModeTemplateData) (string, error) {
	var output bytes.Buffer
	if err := generatedModeTemplate.ExecuteTemplate(&output, "generated-mode.sh.gotmpl", data); err != nil {
		return "", fmt.Errorf("executing generated mode template: %w", err)
	}
	return output.String(), nil
}

func buildGeneratedModeTemplateData(
	switchObject *networkingv1alpha1.Switch,
	controlKubeconfigFilePath string,
) (*generatedModeTemplateData, error) {
	hostname := switchObject.Spec.Hostname
	if hostname == "" {
		hostname = switchObject.Name
	}
	if hostname == "" {
		return nil, fmt.Errorf("hostname is empty")
	}

	data := &generatedModeTemplateData{
		SwitchName: switchObject.Name,
		Hostname:   hostname,
		Containers: make([]generatedModeContainerData, 0, len(switchObject.Spec.Containers)),
	}

	// Boot lifecycle intent is strict and appears before fallible switch or
	// workload configuration in the rendered script.
	switch switchObject.Spec.NextBootMode {
	case "", networkingv1alpha1.NextBootModeNone:
	case networkingv1alpha1.NextBootModeInstallOS:
		data.ConfigureONIE = true
	default:
		return nil, fmt.Errorf("unsupported next boot mode %q", switchObject.Spec.NextBootMode)
	}

	var volumes map[string]string
	if len(switchObject.Spec.Containers) > 0 {
		var err error
		volumes, err = hostPathVolumes(switchObject.Spec.Volumes)
		if err != nil {
			return nil, err
		}
	}

	var encodedControlKubeconfig string
	for _, container := range switchObject.Spec.Containers {
		if !container.InjectControlKubeconfig || encodedControlKubeconfig != "" {
			continue
		}
		if controlKubeconfigFilePath == "" {
			return nil, fmt.Errorf("injectControlKubeconfig requires --bootstrap-control-kubeconfig-file")
		}
		kubeconfig, err := os.ReadFile(controlKubeconfigFilePath)
		if err != nil {
			return nil, fmt.Errorf("reading control kubeconfig file %q: %w", controlKubeconfigFilePath, err)
		}
		encodedControlKubeconfig = base64.StdEncoding.EncodeToString(kubeconfig)
	}

	for _, container := range switchObject.Spec.Containers {
		dockerUser, err := containerDockerUser(container)
		if err != nil {
			return nil, err
		}
		volumeMounts, err := containerVolumeMounts(container, volumes)
		if err != nil {
			return nil, err
		}
		unitDir, err := hostUnitDir(container, volumes)
		if err != nil {
			return nil, fmt.Errorf("container %q: %w", container.Name, err)
		}

		containerData := generatedModeContainerData{
			Name:                     container.Name,
			Image:                    container.Image,
			HostPID:                  container.HostPID,
			DockerUser:               dockerUser,
			VolumeMounts:             volumeMounts,
			HostUnitDir:              unitDir,
			InjectControlKubeconfig:  container.InjectControlKubeconfig,
			EncodedControlKubeconfig: encodedControlKubeconfig,
			Args:                     container.Args,
			FailureMessage:           "sonic-operator: container " + container.Name + " failed; continuing",
		}
		if container.SecurityContext != nil {
			containerData.Privileged = container.SecurityContext.Privileged
		}
		if len(container.Command) > 0 {
			containerData.Entrypoint = container.Command[0]
			containerData.Command = container.Command[1:]
		}
		if container.InjectControlKubeconfig {
			if container.SecurityContext == nil || container.SecurityContext.RunAsUser == nil {
				return nil, fmt.Errorf("container %q injects the control kubeconfig but has no securityContext.runAsUser", container.Name)
			}
			containerData.ControlKubeconfigPath = "/etc/sonic-operator/credentials/" + container.Name + "/control-kubeconfig"
		}
		data.Containers = append(data.Containers, containerData)
		if data.ConfigSaveLock == "" && unitDir != "" {
			data.ConfigSaveLock = path.Join(unitDir, nativeprog.ConfigSaveLock)
		}
	}

	return data, nil
}

func containerDockerUser(container networkingv1alpha1.Container) (string, error) {
	if container.SecurityContext == nil {
		return "", nil
	}

	securityContext := container.SecurityContext
	if securityContext.RunAsGroup != nil && securityContext.RunAsUser == nil {
		return "", fmt.Errorf("container %q sets securityContext.runAsGroup without securityContext.runAsUser", container.Name)
	}
	if securityContext.RunAsUser == nil {
		return "", nil
	}

	user := strconv.FormatInt(*securityContext.RunAsUser, 10)
	if securityContext.RunAsGroup == nil {
		return user, nil
	}
	return user + ":" + strconv.FormatInt(*securityContext.RunAsGroup, 10), nil
}

func hostPathVolumes(volumes []networkingv1alpha1.Volume) (map[string]string, error) {
	result := make(map[string]string, len(volumes))
	for _, volume := range volumes {
		if volume.Name == "" {
			return nil, fmt.Errorf("volume name is empty")
		}
		if _, exists := result[volume.Name]; exists {
			return nil, fmt.Errorf("duplicate volume %q", volume.Name)
		}
		if volume.HostPath == nil {
			return nil, fmt.Errorf("volume %q must specify hostPath", volume.Name)
		}
		if !strings.HasPrefix(volume.HostPath.Path, "/") {
			return nil, fmt.Errorf("volume %q hostPath %q must be absolute", volume.Name, volume.HostPath.Path)
		}
		result[volume.Name] = volume.HostPath.Path
	}
	return result, nil
}

func containerVolumeMounts(container networkingv1alpha1.Container, volumes map[string]string) ([]string, error) {
	result := make([]string, 0, len(container.VolumeMounts))
	mountPaths := make(map[string]struct{}, len(container.VolumeMounts))
	for _, mount := range container.VolumeMounts {
		hostPath, exists := volumes[mount.Name]
		if !exists {
			return nil, fmt.Errorf("container %q mounts unknown volume %q", container.Name, mount.Name)
		}
		if !strings.HasPrefix(mount.MountPath, "/") {
			return nil, fmt.Errorf("container %q mountPath %q must be absolute", container.Name, mount.MountPath)
		}
		if _, exists := mountPaths[mount.MountPath]; exists {
			return nil, fmt.Errorf("container %q mounts multiple volumes at %q", container.Name, mount.MountPath)
		}
		mountPaths[mount.MountPath] = struct{}{}
		mode := "rw"
		if mount.ReadOnly {
			mode = "ro"
		}
		result = append(result, hostPath+":"+mount.MountPath+":"+mode)
	}
	return result, nil
}

// hostUnitDir returns the host directory of the container's -host-unit-dir:
// -host-unit-host-dir when given, else the host path of the volume mounted
// at -host-unit-dir, else -host-unit-dir itself. Empty without the flag or
// with a path that is not absolute. A shared system directory (/tmp,
// /var/lib, ...) or one under /etc, /home or /root (a user's home) is an
// error: the script would make it root's and private (install -d -m 0700 -o
// root) and the agent removes its own entries there, so it must be a
// directory of the agent's own; the agent refuses one as well. The script
// also refuses, on the switch, an existing directory that is not root's or
// holds files that are not the agent's.
func hostUnitDir(container networkingv1alpha1.Container, volumes map[string]string) (string, error) {
	flag := func(name string) string {
		value := ""
		for i, a := range container.Args {
			for _, prefix := range []string{"-" + name, "--" + name} {
				if a == prefix && i+1 < len(container.Args) {
					value = container.Args[i+1]
				} else if v, ok := strings.CutPrefix(a, prefix+"="); ok {
					value = v
				}
			}
		}
		return value
	}
	dir, hostDir := flag("host-unit-dir"), flag("host-unit-host-dir")
	if hostDir == "" {
		hostDir = dir
		for _, mount := range container.VolumeMounts {
			if path.Clean(mount.MountPath) == path.Clean(dir) && volumes[mount.Name] != "" {
				hostDir = volumes[mount.Name]
			}
		}
	}
	if dir == "" || !path.IsAbs(hostDir) || path.Clean(hostDir) == "/" {
		return "", nil
	}
	for _, p := range []string{dir, hostDir} {
		if path.IsAbs(p) && nativeprog.SharedDir(path.Clean(p)) {
			return "", fmt.Errorf("host unit directory %s is a shared system directory, or one under /etc, /home or /root; give the agent a directory of its own, for example /var/lib/sonic-operator-host-units", path.Clean(p))
		}
	}
	return path.Clean(hostDir), nil
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'"'"'`) + "'"
}
