// SPDX-License-Identifier: Apache-2.0

// Command artifactunit prints the systemd units the artifact lifecycle
// generates, for the VLAB upgrade scenario (test/vlab/scenarios/080-upgrade.sh).
// A switch's seed agent must run from exactly the unit the agent and the
// supervisor generate, so the scenario takes the bytes from here instead of
// copying the template.
//
//	artifactunit agent < options.json   the agent unit for SwitchArtifact spec.agent
//	artifactunit supervisor             the supervisor unit
package main

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/kubermatic-labs/sonic-operator/internal/artifact"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "artifactunit:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: artifactunit agent|supervisor")
	}
	switch args[0] {
	case "agent":
		var o artifact.AgentOptions
		dec := json.NewDecoder(os.Stdin)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&o); err != nil {
			return fmt.Errorf("decode agent options: %w", err)
		}
		unit, err := artifact.AgentUnit(o)
		if err != nil {
			return err
		}
		_, err = os.Stdout.Write(unit)
		return err
	case "supervisor":
		_, err := os.Stdout.WriteString(artifact.SupervisorUnit)
		return err
	}
	return fmt.Errorf("unknown unit %q", args[0])
}
