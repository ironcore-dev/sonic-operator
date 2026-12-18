// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"fmt"
	"os/exec"
	"testing"
)

// noCommands fails the test when a check starts a program. The agent image
// contains none: no ip, no docker CLI, no python3. It covers every command
// seam of the package and runProgram, which every real program goes through.
func noCommands(t *testing.T) context.Context {
	t.Helper()
	fail := func(cmd *exec.Cmd) ([]byte, error) {
		t.Errorf("unexpected command %v", cmd.Args)
		return nil, fmt.Errorf("unexpected command %v", cmd.Args)
	}
	ctx := t.Context()
	ctx = context.WithValue(ctx, routingCommandRunnerKey{}, routingCommandRunner(fail))
	ctx = context.WithValue(ctx, evpnCommandRunnerKey{}, evpnCommandRunner(fail))
	ctx = context.WithValue(ctx, mlagRunnerKey{}, mlagRunner(fail))
	ctx = context.WithValue(ctx, qosStageRunnerKey{}, qosStageRunner(fail))
	ctx = context.WithValue(ctx, bufferConsumerRunnerKey{}, bufferConsumerRunner(fail))
	return context.WithValue(ctx, programHookKey{}, func(args []string) error {
		t.Errorf("unexpected program %v", args)
		return fmt.Errorf("unexpected program %v", args)
	})
}
