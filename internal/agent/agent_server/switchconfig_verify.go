// SPDX-License-Identifier: Apache-2.0

package agent_server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"sync"
	"time"

	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	pb "github.com/kubermatic-labs/sonic-operator/pkg/agent/proto"
)

const (
	// switchConfigVerifyWait is how long a generation may take to show at
	// runtime. The engine ends it earlier when the deadline is close.
	switchConfigVerifyWait  = 15 * time.Second
	switchConfigVerifyRetry = time.Second
)

// runtimeRequiredKinds must be in effect on the switch (APPL_DB, kernel,
// teamd), or the generation is rolled back. Their checks depend only on
// SONiC taking over the configuration. Every other kind is only reported:
// its check also needs something a correct generation cannot provide, such
// as a reachable next hop or a first mapping, or fails on configuration of
// someone else (BGP), or the platform offers no evidence (buffers, QoS,
// ACL).
//
// Management and System are required too: their runtime evidence (addresses,
// routes and a reachable gateway; the NTP and SNMP daemons with the new
// configuration) is what commit-confirm protects.
var runtimeRequiredKinds = []string{"VRF", "L3Interface", "PortChannel", "VLAN", "Management", "System"}

// runtimeBaseline is what was true before a generation was applied.
type runtimeBaseline struct {
	// daemons are the core daemons that ran; nil when they are unknown.
	daemons map[string]string
	// broken are the sources that were configured as requested but not in
	// effect, with the message that says why. The generation did not cause
	// that.
	broken map[string]string
}

// runtimeBaselines holds the baseline of the transaction in flight. It is
// kept in memory only, like the transaction's request.
type runtimeBaselines struct {
	mu       sync.Mutex
	digest   string
	baseline runtimeBaseline
}

func (b *runtimeBaselines) set(digest string, baseline runtimeBaseline) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.digest, b.baseline = digest, baseline
}

func (b *runtimeBaselines) get(digest string) runtimeBaseline {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.digest != digest {
		return runtimeBaseline{}
	}
	return b.baseline
}

type daemonBackend interface {
	RunningDaemons(context.Context) (map[string]string, error)
}

// observeBaseline reads the runtime state before a generation is applied.
func (s *proxyServer) observeBaseline(ctx context.Context, request *pb.ApplySwitchConfigRequest) runtimeBaseline {
	out := runtimeBaseline{broken: map[string]string{}}
	if b, ok := s.SwitchAgent.(daemonBackend); ok {
		daemons, err := b.RunningDaemons(ctx)
		if err != nil {
			log.Printf("switch config generation %d: daemon health is not checked: %v", request.GetGeneration(), err)
		} else {
			out.daemons = daemons
		}
	}
	resource, _ := s.generationResources(ctx, request, "get", generationGroups(request), nil)
	for i, entry := range request.GetEntries() {
		if !slices.Contains(runtimeRequiredKinds, entry.GetNetwork().GetKind()) {
			continue
		}
		response, err := resource(i)
		// A VLAN that is about to change counts too: its message names each
		// problem, so that only those are excused (see excused).
		if err == nil && response.GetStatus().GetCode() == 0 && !response.GetResult().GetRuntimeVerified() &&
			(response.GetResult().GetConfigurationVerified() || entry.GetNetwork().GetKind() == kindVLAN) {
			out.broken[entry.GetSource()] = response.GetResult().GetMessage()
		}
	}
	return out
}

// verifyGeneration verifies every entry in CONFIG_DB and, for the kinds
// where that is expected, at runtime, and that the core daemons still run.
// It waits a bounded time for the switch to converge. It always looks twice
// if the context allows, because one look at a large generation can take
// longer than the wait.
func (s *proxyServer) verifyGeneration(ctx context.Context, request *pb.ApplySwitchConfigRequest, baseline runtimeBaseline) (*pb.ApplySwitchConfigResponse, error) {
	var out *pb.ApplySwitchConfigResponse
	var failed error
	start := time.Now()
	for looks := 1; ; looks++ {
		current, err := s.verifySwitchConfig(ctx, request)
		if err == nil {
			err = requireRuntime(request, current, baseline)
		}
		if err == nil {
			err = s.requireDaemons(ctx, baseline)
		}
		if err == nil {
			return current, nil
		}
		// When the time runs out during a check, the previous result says
		// more than that check's timeout.
		if out == nil || ctx.Err() == nil {
			out, failed = current, err
		}
		if errors.Is(err, errDaemonRestarted) || ctx.Err() != nil || (looks > 1 && time.Since(start)+switchConfigVerifyRetry > s.verifyWait) {
			return out, failed
		}
		select {
		case <-ctx.Done():
			return out, failed
		case <-time.After(switchConfigVerifyRetry):
		}
	}
}

// excused reports whether an entry was not in effect before the generation
// already. A VLAN is shared by many members: one that was broken before does
// not excuse another that the generation adds or removes, so every problem
// must have been there before.
func (b runtimeBaseline) excused(entry *pb.SwitchConfigEntry, message string) bool {
	before, broken := b.broken[entry.GetSource()]
	if !broken || entry.GetNetwork().GetKind() != kindVLAN {
		return broken
	}
	known := strings.Split(before, agent.RuntimeProblemSeparator)
	for _, problem := range strings.Split(message, agent.RuntimeProblemSeparator) {
		if problem == "" || !slices.Contains(known, problem) {
			return false
		}
	}
	return true
}

func requireRuntime(request *pb.ApplySwitchConfigRequest, response *pb.ApplySwitchConfigResponse, baseline runtimeBaseline) error {
	for i, entry := range request.GetEntries() {
		if !slices.Contains(runtimeRequiredKinds, entry.GetNetwork().GetKind()) {
			continue
		}
		if network := response.GetResults()[i].GetNetwork(); !network.GetRuntimeVerified() && !baseline.excused(entry, network.GetMessage()) {
			message := fmt.Sprintf("%s: configured, but not in effect on the switch", entry.GetSource())
			if network.GetMessage() != "" {
				message += ": " + network.GetMessage()
			}
			return errors.New(message)
		}
	}
	return nil
}

var errDaemonRestarted = errors.New("restarted while the generation was applied")

func (s *proxyServer) requireDaemons(ctx context.Context, baseline runtimeBaseline) error {
	if len(baseline.daemons) == 0 {
		return nil
	}
	now, err := s.SwitchAgent.(daemonBackend).RunningDaemons(ctx)
	if err != nil {
		return fmt.Errorf("daemon health: %w", err)
	}
	var stopped, restarted []string
	for name, id := range baseline.daemons {
		switch current, ok := now[name]; {
		case !ok:
			stopped = append(stopped, name)
		case current != id:
			restarted = append(restarted, name)
		}
	}
	slices.Sort(stopped)
	slices.Sort(restarted)
	if len(restarted) > 0 {
		return fmt.Errorf("%s %w", strings.Join(restarted, ", "), errDaemonRestarted)
	}
	if len(stopped) > 0 {
		return fmt.Errorf("%s stopped running", strings.Join(stopped, ", "))
	}
	return nil
}
