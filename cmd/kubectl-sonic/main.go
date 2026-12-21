// SPDX-License-Identifier: Apache-2.0

// kubectl-sonic is the kubectl plugin for sonic-operator. Install it on PATH
// as kubectl-sonic and run it as kubectl sonic.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"

	"github.com/kubermatic-labs/sonic-operator/internal/kubectlsonic"
	"github.com/kubermatic-labs/sonic-operator/internal/version"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	cmd := kubectlsonic.NewCommand(&kubectlsonic.Options{Out: os.Stdout})
	cmd.SetErr(os.Stderr)
	// Cobra adds a --version flag for a non-empty Version.
	cmd.Version = version.Get().String()
	err := cmd.ExecuteContext(ctx)
	switch {
	case err == nil:
	case errors.Is(err, kubectlsonic.ErrDifferences):
		os.Exit(1)
	default:
		// The error may embed what the plugin read from the cluster: it is
		// escaped to one line, so that it can forge no line of output.
		fmt.Fprintln(os.Stderr, "error:", kubectlsonic.ErrorLine(err))
		os.Exit(2)
	}
}
