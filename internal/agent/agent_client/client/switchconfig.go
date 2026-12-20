// SPDX-License-Identifier: Apache-2.0

package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	pb "github.com/kubermatic-labs/sonic-operator/pkg/agent/proto"
)

// SwitchConfigClient delivers a whole SwitchConfig generation to the agent.
type SwitchConfigClient interface {
	// ApplySwitchConfig returns one result per entry, in request order. When
	// the agent reports a failed generation the results are returned together
	// with an error, so evidence for the entries that were applied is kept.
	ApplySwitchConfig(context.Context, *agent.SwitchConfigDelivery) ([]agent.SwitchConfigEntryResult, error)
}

// SwitchConfigReportClient also returns the generation-level report:
// ownership state, deleted and blocked claims.
type SwitchConfigReportClient interface {
	ApplySwitchConfigReport(context.Context, *agent.SwitchConfigDelivery) ([]agent.SwitchConfigEntryResult, *agent.SwitchConfigReport, error)
}

var _ SwitchConfigClient = (*defaultSwitchAgentClient)(nil)
var _ SwitchConfigReportClient = (*defaultSwitchAgentClient)(nil)

// SwitchConfigOwnershipToProto converts the ownership section of a delivery.
func SwitchConfigOwnershipToProto(o *agent.SwitchConfigOwnership) *pb.SwitchConfigOwnership {
	if o == nil {
		return nil
	}
	out := &pb.SwitchConfigOwnership{Claims: append([]string(nil), o.Claims...), ConfirmedGeneration: o.ConfirmedGeneration}
	for _, t := range o.Observed {
		out.Observed = append(out.Observed, &pb.SwitchConfigObservedTable{Table: t.Table, Keys: append([]string(nil), t.Keys...)})
	}
	for _, k := range o.Shared {
		out.Shared = append(out.Shared, &pb.SwitchConfigSharedKey{Table: k.Table, Key: k.Key, Fields: append([]string(nil), k.Fields...)})
	}
	return out
}

// SwitchConfigOwnershipFromProto converts the wire ownership section.
func SwitchConfigOwnershipFromProto(o *pb.SwitchConfigOwnership) *agent.SwitchConfigOwnership {
	if o == nil {
		return nil
	}
	out := &agent.SwitchConfigOwnership{Claims: append([]string(nil), o.GetClaims()...), ConfirmedGeneration: o.GetConfirmedGeneration()}
	for _, t := range o.GetObserved() {
		out.Observed = append(out.Observed, agent.SwitchConfigObservedTable{Table: t.GetTable(), Keys: append([]string(nil), t.GetKeys()...)})
	}
	for _, k := range o.GetShared() {
		out.Shared = append(out.Shared, agent.SwitchConfigSharedKey{Table: k.GetTable(), Key: k.GetKey(), Fields: append([]string(nil), k.GetFields()...)})
	}
	return out
}

// switchConfigTimeout bounds one delivery: the per-entry Ensure budget for
// every entry, capped. Shorter caller deadlines win.
func switchConfigTimeout(entries int) time.Duration {
	const perEntry, ceiling = 120 * time.Second, 15 * time.Minute
	if entries < 1 {
		entries = 1
	}
	if time.Duration(entries) > ceiling/perEntry {
		return ceiling
	}
	return time.Duration(entries) * perEntry
}

func (c *defaultSwitchAgentClient) ApplySwitchConfig(ctx context.Context, d *agent.SwitchConfigDelivery) ([]agent.SwitchConfigEntryResult, error) {
	results, _, err := c.ApplySwitchConfigReport(ctx, d)
	return results, err
}

func (c *defaultSwitchAgentClient) ApplySwitchConfigReport(ctx context.Context, d *agent.SwitchConfigDelivery) ([]agent.SwitchConfigEntryResult, *agent.SwitchConfigReport, error) {
	if err := agent.ValidateSwitchConfigDelivery(d); err != nil {
		return nil, nil, err
	}
	wire := &pb.ApplySwitchConfigRequest{SwitchConfigUid: d.SwitchConfigUID, Generation: d.Generation, Ownership: SwitchConfigOwnershipToProto(d.Ownership), RequireTransaction: d.RequireTransaction, ConfirmOnly: d.ConfirmOnly}
	for _, e := range d.Entries {
		wire.Entries = append(wire.Entries, &pb.SwitchConfigEntry{Source: e.Source, Network: &pb.NetworkRequest{Kind: e.Network.Kind, OwnerId: e.Network.OwnerID, SpecJson: e.Network.Spec}})
	}
	ctx, cancel := context.WithTimeout(ctx, switchConfigTimeout(len(d.Entries)))
	defer cancel()
	resp, err := c.client.ApplySwitchConfig(ctx, wire)
	if err != nil {
		return nil, nil, err
	}
	results, err := switchConfigResults(d, resp)
	if results == nil {
		return nil, nil, err
	}
	report := &agent.SwitchConfigReport{Ownership: resp.GetOwnership(), Deleted: resp.GetDeleted(), DeleteBlocked: resp.GetDeleteBlocked(), Transactional: resp.GetTransactional(), ConfirmOnlySupported: resp.GetConfirmOnlySupported()}
	return results, report, err
}

// switchConfigResults checks that the response answers exactly the request
// and converts it.
func switchConfigResults(d *agent.SwitchConfigDelivery, resp *pb.ApplySwitchConfigResponse) ([]agent.SwitchConfigEntryResult, error) {
	const method = "ApplySwitchConfig"
	if resp.GetStatus() == nil {
		return nil, fmt.Errorf("%s: missing status in agent response", method)
	}
	if resp.GetGeneration() != d.Generation {
		return nil, fmt.Errorf("%s: agent answered generation %d, want %d", method, resp.GetGeneration(), d.Generation)
	}
	if len(resp.GetResults()) != len(d.Entries) {
		return nil, fmt.Errorf("%s: agent returned %d results for %d entries", method, len(resp.GetResults()), len(d.Entries))
	}
	out := make([]agent.SwitchConfigEntryResult, 0, len(d.Entries))
	for i, r := range resp.GetResults() {
		if r.GetSource() != d.Entries[i].Source {
			return nil, fmt.Errorf("%s: result %d is for %q, want %q", method, i, r.GetSource(), d.Entries[i].Source)
		}
		result := agent.SwitchConfigEntryResult{Source: r.GetSource(), Attempted: r.GetAttempted(), Reason: r.GetReason()}
		if s := r.GetStatus(); s != nil {
			result.Status = &agent.Status{Code: s.GetCode(), Message: s.GetMessage()}
		}
		if w := r.GetNetwork(); w != nil {
			if len(w.GetObservedJson()) != 0 && !json.Valid(w.GetObservedJson()) {
				return nil, fmt.Errorf("%s: invalid observed JSON for %s", method, r.GetSource())
			}
			result.Network = &agent.NetworkResult{Exists: w.Exists, ConfigurationVerified: w.ConfigurationVerified, RuntimeVerified: w.RuntimeVerified, PersistenceVerified: w.PersistenceVerified, Observed: w.ObservedJson, Message: w.Message, BufferRepairEligible: w.BufferRepairEligible}
		}
		out = append(out, result)
	}
	if code := resp.GetStatus().GetCode(); code != 0 {
		return out, &SwitchConfigStatusError{Code: code, Message: resp.GetStatus().GetMessage()}
	}
	return out, nil
}

// SwitchConfigStatusError is a non-zero generation status from the agent.
// With the transaction engine, CONFIRMATION_REQUIRED and ROLLED_BACK carry
// the transaction outcome.
type SwitchConfigStatusError struct {
	Code    uint32
	Message string
}

func (e *SwitchConfigStatusError) Error() string {
	return fmt.Sprintf("ApplySwitchConfig: agent status %d: %s", e.Code, e.Message)
}

// SwitchConfigStatusCode returns the generation status code carried by err,
// or 0.
func SwitchConfigStatusCode(err error) uint32 {
	var s *SwitchConfigStatusError
	if errors.As(err, &s) {
		return s.Code
	}
	return 0
}
