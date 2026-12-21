// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"log"

	server "github.com/kubermatic-labs/sonic-operator/internal/agent/agent_server"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/releaseinfo"
	"github.com/kubermatic-labs/sonic-operator/internal/version"
)

func main() {
	if releaseinfo.PrintRequested() || version.PrintRequested("sonic-operator-agent") {
		return
	}
	log.Printf("sonic-operator agent %s", version.Get())
	server.StartServer()
}
