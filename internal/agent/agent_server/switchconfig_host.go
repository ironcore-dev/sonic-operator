// SPDX-License-Identifier: Apache-2.0

package agent_server

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	agenterrors "github.com/kubermatic-labs/sonic-operator/internal/agent/errors"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/host"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/sonic"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/txn"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	pb "github.com/kubermatic-labs/sonic-operator/pkg/agent/proto"
)

const kindManagement = "Management"

// errNoHostEngine: the agent keeps no host record (--host-journal-dir), or
// its host installation is not ready.
var errNoHostEngine = errors.New("management and system configuration requires the agent's host journal (--host-journal-dir) and a ready host installation")

// hostEntryRequest decodes the host request of a Management or System entry.
// Its kind and owner must be those of the entry.
func hostEntryRequest(network *pb.NetworkRequest) (host.Request, error) {
	q, err := host.DecodeRequest(network.GetSpecJson())
	if err != nil {
		return q, fmt.Errorf("invalid %s request", strings.ToLower(network.GetKind()))
	}
	if q.Kind != network.GetKind() || q.Owner != network.GetOwnerId() {
		return q, fmt.Errorf("the %s request does not match its entry's kind and owner", strings.ToLower(network.GetKind()))
	}
	return q, nil
}

// hostResource runs operation ("ensure" or "get") on a host entry. An
// ensure runs only inside the transaction engine. Errors are fixed strings:
// a host request can carry SNMP credentials.
func (s *proxyServer) hostResource(ctx context.Context, network *pb.NetworkRequest, operation string) (*pb.NetworkResponse, error) {
	q, err := hostEntryRequest(network)
	if err != nil {
		return &pb.NetworkResponse{Status: &pb.Status{Code: agenterrors.BAD_REQUEST, Message: err.Error()}}, nil
	}
	engine, err := s.resolveHostEngine(ctx)
	if err != nil || engine == nil {
		return &pb.NetworkResponse{Status: &pb.Status{Code: agenterrors.SERVER_ERROR, Message: errNoHostEngine.Error()}}, nil
	}
	var out host.Result
	if operation != "get" {
		out, err = engine.EnsureWithin(ctx, q)
	} else {
		readCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		out, err = engine.Get(readCtx, q, "")
		cancel()
	}
	if err != nil {
		return &pb.NetworkResponse{Status: &pb.Status{Code: agenterrors.SERVER_ERROR, Message: hostEntryError(q, err)}}, nil
	}
	return &pb.NetworkResponse{Status: &pb.Status{}, Result: hostNetworkResult(q, out)}, nil
}

// resolveHostEngine returns the host engine, or errNoHostEngine.
func (s *proxyServer) resolveHostEngine(ctx context.Context) (*host.Engine, error) {
	resolve := s.hostEngine.Load()
	if resolve == nil {
		return nil, errNoHostEngine
	}
	return (*resolve)(ctx)
}

// hostEntryError returns the message of a failed host entry. The errors of
// EnsureWithin name what failed and never carry a value; others are reduced
// to their class.
func hostEntryError(q host.Request, err error) string {
	kind := strings.ToLower(q.Kind)
	switch {
	case errors.Is(err, host.ErrTransactionRequired):
		return err.Error()
	case errors.Is(err, host.ErrInvalid):
		return fmt.Sprintf("invalid %s request", kind)
	case errors.Is(err, host.ErrConflict), errors.Is(err, host.ErrNative):
		return err.Error()
	case errors.Is(err, host.ErrStorage):
		return "the host record is not usable (--host-journal-dir)"
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return fmt.Sprintf("the %s operation did not finish in time", kind)
	}
	return fmt.Sprintf("the %s operation failed", kind)
}

// hostNetworkResult maps the host result onto a network result. Runtime
// includes the gateway check of a management change.
func hostNetworkResult(q host.Request, r host.Result) *pb.NetworkResult {
	out := &pb.NetworkResult{Exists: r.ConfigurationVerified, ConfigurationVerified: r.ConfigurationVerified, RuntimeVerified: r.RuntimeVerified && r.GatewayVerified, PersistenceVerified: r.PersistenceVerified}
	if r.Owner != "" && r.Owner != q.Owner {
		out.Message = "claimed by another object"
		out.Exists, out.ConfigurationVerified = false, false
		return out
	}
	var missing []string
	for _, c := range []struct {
		ok   bool
		what string
	}{{r.ConfigurationVerified, "configuration"}, {r.RuntimeVerified, "runtime"}, {r.GatewayVerified, "gateway"}, {r.PersistenceVerified, "saved configuration"}} {
		if !c.ok {
			missing = append(missing, c.what)
		}
	}
	if len(missing) > 0 {
		out.Message = "not verified: " + strings.Join(missing, ", ")
	}
	return out
}

// hostTableGroups returns the table groups a request writes besides the
// network group, which every plan lists first: its Restore runs last and
// saves the restored configuration when the saved one changed.
func hostTableGroups(request *pb.ApplySwitchConfigRequest) []string {
	var management, system bool
	for _, e := range request.GetEntries() {
		switch kind := e.GetNetwork().GetKind(); {
		case kind == kindManagement:
			management = true
		case agent.HostKind(kind):
			system = true
		}
	}
	var out []string
	if management {
		out = append(out, host.ManagementTableGroup)
	}
	if system {
		out = append(out, host.SystemTableGroup)
	}
	return out
}

// withManagementCandidate records the management configuration of the
// request in ctx for the management snapshot.
func withManagementCandidate(ctx context.Context, request *pb.ApplySwitchConfigRequest) context.Context {
	for _, e := range request.GetEntries() {
		if e.GetNetwork().GetKind() != kindManagement {
			continue
		}
		if q, err := hostEntryRequest(e.GetNetwork()); err == nil && q.Management != nil {
			return host.WithManagementCandidate(ctx, *q.Management)
		}
	}
	return ctx
}

// lazyHostGroup is a host table group whose host engine is resolved when it
// is used: the engine is opened after the transaction engine, and in the
// fleet layout only once the host installation is ready.
type lazyHostGroup struct {
	name     string
	deadline time.Duration
	engine   func(context.Context) (*host.Engine, error)
}

func (g *lazyHostGroup) Name() string            { return g.name }
func (g *lazyHostGroup) Deadline() time.Duration { return g.deadline }

func (g *lazyHostGroup) group(ctx context.Context) (txn.Group, error) {
	if g.engine == nil {
		return nil, errNoHostEngine
	}
	e, err := g.engine(ctx)
	if err != nil || e == nil {
		return nil, fmt.Errorf("%w: %v", errNoHostEngine, err)
	}
	groups, err := e.TransactionGroups()
	if err != nil {
		return nil, err
	}
	for _, group := range groups {
		if group.Name() == g.name {
			return group, nil
		}
	}
	return nil, fmt.Errorf("no host table group %q", g.name)
}

func (g *lazyHostGroup) Snapshot(ctx context.Context) ([]byte, error) {
	group, err := g.group(ctx)
	if err != nil {
		return nil, err
	}
	return group.Snapshot(ctx)
}

func (g *lazyHostGroup) Persist(ctx context.Context) error {
	group, err := g.group(ctx)
	if err != nil {
		return err
	}
	return group.Persist(ctx)
}

func (g *lazyHostGroup) Restore(ctx context.Context, data []byte) error {
	group, err := g.group(ctx)
	if err != nil {
		return err
	}
	return group.Restore(ctx, data)
}

// hostTransactionGroups returns the management and system table groups,
// resolved through engine.
func hostTransactionGroups(engine func(context.Context) (*host.Engine, error)) []txn.Group {
	return []txn.Group{
		&lazyHostGroup{name: host.ManagementTableGroup, deadline: host.ManagementDeadline, engine: engine},
		&lazyHostGroup{name: host.SystemTableGroup, engine: engine},
	}
}

// planGroups returns the table groups of a request, network first.
func planGroups(request *pb.ApplySwitchConfigRequest) []string {
	return append([]string{sonic.NetworkTableGroup}, hostTableGroups(request)...)
}

// writesHost reports whether a generation contains a host entry.
func writesHost(request *pb.ApplySwitchConfigRequest) bool {
	for _, e := range request.GetEntries() {
		if agent.HostKind(e.GetNetwork().GetKind()) {
			return true
		}
	}
	return false
}
