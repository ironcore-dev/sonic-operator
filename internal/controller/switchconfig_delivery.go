// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	agentclient "github.com/kubermatic-labs/sonic-operator/internal/agent/agent_client/client"
	agenterrors "github.com/kubermatic-labs/sonic-operator/internal/agent/errors"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	switchutil "github.com/kubermatic-labs/sonic-operator/internal/switch_util"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// switchConfigDelivers reports whether writes of kind go through
// SwitchConfig delivery when it is enabled (agent.SwitchConfigDeliveredKind).
// Each such kind is a network kind whose complete pre-write check sequence
// (NetworkReconciler) runs for the delivery and whose last checks are
// repeated immediately before the generation is sent. The agent uses the
// same list to decide which pending network operations a delivery may
// complete.
//
// The admin state of a SwitchInterface with the manage-admin-state
// annotation is part of its Port entry (withManagedAdminState), so it is
// verified, rolled back and staged with the generation; the SwitchInterface
// reconciler then only observes it.
//
// What stays on its own write path:
//   - FRRMigration: the write is approved against an observation taken in the
//     same reconcile.
//   - an authoritative VLAN and PortBreakout: they use their own agent RPCs,
//     journals and recovery, not EnsureNetworkResource.
//
// SwitchManagement and SwitchSystem are delivered (stageHost): their entry
// carries the host request, and the agent applies it only inside its
// transaction engine. The host reconciler then only observes them.
func switchConfigDelivers(kind string) bool { return agent.SwitchConfigDeliveredKind(kind) }

// Reasons of the Applied condition and the SwitchConfig conditions written by
// the delivery.
const (
	appliedReasonFailed         = "ApplyFailed"
	appliedReasonOutcomeUnknown = "WriteOutcomeUnknown"
	appliedReasonNotVerified    = "NotVerified"
	// appliedReasonNotTransactional: the manager leaves recovery to the
	// switch, and the switch's agent does not apply through its
	// transaction engine.
	appliedReasonNotTransactional = "NotTransactional"
	// appliedReasonOperationPending: a pending network operation on the
	// switch that this delivery may not complete blocks the transaction,
	// for example one of a per-kind kind or of an object whose write gates
	// are closed. Its own recovery has to complete it first.
	appliedReasonOperationPending = "NetworkOperationPending"
	// appliedReasonAgentUnsupported: the switch's agent does not serve
	// ApplySwitchConfig (gRPC Unimplemented): it predates SwitchConfig
	// delivery. Nothing was applied; the agent must be upgraded to the
	// manager's release.
	appliedReasonAgentUnsupported = "AgentLacksSwitchConfig"

	networkReasonSwitchConfigStaged  = "SwitchConfigStaged"
	networkReasonSwitchConfigPending = "SwitchConfigPending"

	// switchConfigReasonAgentAcceptsPush replaces a recorded refusal as
	// switchlet (SwitchletRefusesPush) once the switch's agent answered as a
	// push agent (#120); see clearStaleRefusal.
	switchConfigReasonAgentAcceptsPush = "AgentAcceptsPush"

	switchConfigReasonApplied = "Applied"
	switchConfigReasonPending = "Pending"
	switchConfigReasonFailed  = "Failed"

	// switchConfigDeliveryRetry is the first retry after a round that left
	// the generation unapplied. Each further unapplied round of the same
	// generation doubles it, up to switchConfigDeliveryMaxRetry, so that an
	// object that stays gated or keeps failing does not keep every object of
	// the switch on a 15-second observation cycle.
	switchConfigDeliveryRetry    = 15 * time.Second
	switchConfigDeliveryMaxRetry = 5 * time.Minute

	// switchConfigMaxEVPNEntries bounds the EVPN entries (switchConfigEVPNKinds)
	// that one delivery sends; the entries after the limit wait for the next
	// round (#142). The switch checks and writes them one at a time, and
	// each runs about 16 container commands (docker exec into bgp and swss)
	// besides its CONFIG_DB reads: 200 VLANVNI entries took 38 s to apply
	// and verify against a local Redis with commands that cost nothing
	// (TestNetworkVLANVNIManyEntriesBudget). A transaction has 45 s for
	// apply and verify. At up to 0.25 s per command and a switch CPU four
	// times slower, 8 entries take about 38 s.
	switchConfigMaxEVPNEntries = 8
	// switchConfigContinueRetry is the wait before the round that sends the
	// entries a round deferred because of switchConfigMaxEVPNEntries, once
	// that round applied what it sent.
	switchConfigContinueRetry = 2 * time.Second

	// switchConfigConfirmInterval is the wait before each confirmation of
	// a transactional generation. The agent refuses a confirmation that
	// arrives within its settle time after verification
	// (-transaction-confirm-settle), so that a change that cuts the
	// management path with a delay is not confirmed before the cut shows;
	// the controller sends it again, each time over a new connection,
	// until the agent accepts it or rolls the generation back.
	switchConfigConfirmInterval = 2 * time.Second
	// switchConfigConfirmTimeout bounds the confirmation attempts of one
	// round. The agent's deadline ends them earlier.
	switchConfigConfirmTimeout = 5 * time.Minute
)

// confirm confirms a generation that the agent's transaction engine applied
// and verified: the engine rolls it back unless the same generation arrives
// again over a new connection before its deadline. Reaching the agent again
// is the proof that the change kept the management path. A confirmation
// sent too early is answered with CONFIRMATION_REQUIRED again; it is
// repeated after an interval, over a new connection each time. A non-empty
// problem means the confirmation could not be sent; results and err are
// always those of the last send.
//
// Confirm-only (#194): once the agent reported that it honours confirm-only
// requests, every re-send is confirm-only, so that a re-send that reaches an
// agent which lost the transaction (it restarted and rolled back) never
// starts a new one: it is answered NOT_IN_FLIGHT, and the next round checks
// the entries again before it sends them. A confirm-only send that the agent
// answers CONFIRMATION_REQUIRED without reporting confirm-only support was
// applied as a new transaction by an agent that ignores the flag (for
// example an older build after a downgrade): it is never confirmed, and the
// switch rolls it back at its deadline.
func (d *SwitchConfigDelivery) confirm(ctx context.Context, connect func() (agentclient.SwitchConfigClient, string), delivery *agent.SwitchConfigDelivery, results []agent.SwitchConfigEntryResult, report *agent.SwitchConfigReport, err error) ([]agent.SwitchConfigEntryResult, *agent.SwitchConfigReport, string, error) {
	interval, timeout := d.ConfirmInterval, d.ConfirmTimeout
	if interval <= 0 {
		interval = switchConfigConfirmInterval
	}
	if timeout <= 0 {
		timeout = switchConfigConfirmTimeout
	}
	if confirmOnlyIgnored(delivery, results, report, err) {
		return results, report, confirmOnlyIgnoredProblem, err
	}
	resend := delivery
	if report != nil && report.ConfirmOnlySupported && !delivery.ConfirmOnly {
		only := *delivery
		only.ConfirmOnly = true
		resend = &only
	}
	for stop := time.Now().Add(timeout); results != nil && agentclient.SwitchConfigStatusCode(err) == agenterrors.CONFIRMATION_REQUIRED && time.Now().Before(stop); {
		select {
		case <-ctx.Done():
			return results, report, fmt.Sprintf("the round ended (%v)", ctx.Err()), err
		case <-time.After(interval):
		}
		deliverer, problem := connect()
		if deliverer == nil {
			return results, report, fmt.Sprintf("a new connection failed (%s)", problem), err
		}
		var confirmed *agent.SwitchConfigReport
		results, confirmed, err = applySwitchConfig(ctx, deliverer, resend)
		if confirmed != nil {
			// The confirmation does not apply again; keep what the apply
			// deleted, and take the ownership state of the confirmation.
			confirmed.Deleted = append(confirmed.Deleted, report.GetDeleted()...)
			confirmed.DeleteBlocked = append(confirmed.DeleteBlocked, report.GetDeleteBlocked()...)
			report = confirmed
		}
		if confirmOnlyIgnored(resend, results, confirmed, err) {
			return results, report, confirmOnlyIgnoredProblem, err
		}
	}
	return results, report, "", err
}

// confirmOnlyIgnoredProblem is the problem confirm reports when the agent
// ignored a confirm-only send.
const confirmOnlyIgnoredProblem = "the agent does not honour confirm-only requests (it answered one without confirm_only_supported, so it may have applied it as a new transaction); it is not confirmed"

// confirmOnlyIgnored reports whether the agent answered a confirm-only send
// with CONFIRMATION_REQUIRED without reporting confirm-only support: an agent
// that does not know the flag applied it as a new transaction, which must not
// be confirmed (#194).
func confirmOnlyIgnored(sent *agent.SwitchConfigDelivery, results []agent.SwitchConfigEntryResult, report *agent.SwitchConfigReport, err error) bool {
	return sent.ConfirmOnly && results != nil && agentclient.SwitchConfigStatusCode(err) == agenterrors.CONFIRMATION_REQUIRED && (report == nil || !report.ConfirmOnlySupported)
}

// applySwitchConfig sends one delivery and returns the agent's
// generation-level report when the client provides it.
func applySwitchConfig(ctx context.Context, deliverer agentclient.SwitchConfigClient, delivery *agent.SwitchConfigDelivery) ([]agent.SwitchConfigEntryResult, *agent.SwitchConfigReport, error) {
	if reporter, ok := deliverer.(agentclient.SwitchConfigReportClient); ok {
		return reporter.ApplySwitchConfigReport(ctx, delivery)
	}
	results, err := deliverer.ApplySwitchConfig(ctx, delivery)
	return results, nil, err
}

// SwitchConfigDelivery sends each SwitchConfig generation to the switch's
// agent over the existing mTLS channel and reports the outcome in the
// SwitchConfig status and in the Applied condition of every source object.
//
// Every object of a delivered kind passes the same per-kind check sequence as
// with the per-kind write path, including recovery of a recorded operation,
// target binding, claims, write gates and the recovery finalizer. Only the
// Ensure call is replaced: the checked requests of one generation are sent
// together and the agent dispatches each to its EnsureNetworkResource
// backend, gates and journal.
type SwitchConfigDelivery struct {
	// Network carries the manager write gates and the agent client factory
	// for the per-kind checks. Its Kind is set per object.
	//
	// Network.RecoveryOnSwitch (--switchconfig-recovery-on-switch) is the
	// single setting that leaves recovery of the delivered kinds to the
	// switch's transaction engine: the per-kind checks then persist no
	// recorded request and no recovery finalizer, and every delivery
	// requires the transaction engine. The delivery reads it only from
	// here, so binding without recovery state and requiring the engine
	// cannot be configured apart. An agent without --switchconfig-transactions
	// refuses such a delivery and writes nothing. An agent that answers
	// without the transaction engine (one that predates the requirement) is
	// not sent to again until the manager restarts.
	Network NetworkReconciler

	// Host carries the manager write gates for SwitchManagement and
	// SwitchSystem (--observe-only, --allow-host-config). Its Kind is set
	// per object; an unset APIReader, Client or agent client factory is
	// taken from Network.
	Host HostReconciler

	// ConfirmInterval and ConfirmTimeout override
	// switchConfigConfirmInterval and switchConfigConfirmTimeout.
	ConfirmInterval time.Duration
	ConfirmTimeout  time.Duration

	// MaxEVPNEntries overrides switchConfigMaxEVPNEntries.
	MaxEVPNEntries int

	// Ownership sends the generation's ownership with every delivery: the
	// claims of every existing object of a delivered kind, the observed
	// and shared keys of spec.ownership and an operator's confirmation
	// (annotation sonic.k8c.io/confirm-ownership). An agent with
	// --switchconfig-ownership-file then deletes the claims a generation
	// drops. A generation with no entry to send is still sent once, for
	// its deletes.
	Ownership bool

	mu sync.Mutex
	// unapplied counts consecutive unapplied rounds per switch for the
	// current generation; it sets the retry backoff.
	unapplied map[string]unappliedRounds
	// ownershipSent is the last ownership per switch that the agent
	// accepted in a delivery.
	ownershipSent map[string]ownershipSent
	// switchReports keeps the agent's last ownership report per switch, so
	// that rounds that send nothing still report it.
	switchReports map[string]generationReport
	// notTransactional holds, per switch name, the UID of a switch whose
	// agent applied a delivery without its transaction engine although
	// Network.RecoveryOnSwitch required it.
	notTransactional map[string]types.UID
	// inflight holds, per switch name, the entries of the last send that
	// the switch applied and verified and that awaits its confirmation
	// (restageInFlight).
	inflight map[string]inflightDelivery
	// refusalProbed holds, per switch name, when clearStaleRefusal last
	// asked the switch's agent.
	refusalProbed map[string]time.Time
}

// inflightDelivery is a generation the switch applied and verified, and
// rolls back unless the same entries arrive again before its deadline.
type inflightDelivery struct {
	uid        types.UID
	generation int64
	entries    map[string]*stagedEntry
	// delivery is the send the switch applied, as it was sent. While the
	// switch is paused only it is sent again, confirm-only (pauseLine).
	delivery *agent.SwitchConfigDelivery
	// until bounds how long the entries are kept; the switch's deadline
	// ends the transaction earlier.
	until time.Time
}

// ownershipSent is the generation and confirmation an agent accepted.
type ownershipSent struct {
	generation, confirmed int64
}

type generationReport struct {
	generation int64
	report     *agent.SwitchConfigReport
}

func (d *SwitchConfigDelivery) rememberReport(switchName string, generation int64, report *agent.SwitchConfigReport) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.switchReports == nil {
		d.switchReports = map[string]generationReport{}
	}
	d.switchReports[switchName] = generationReport{generation: generation, report: report}
}

func (d *SwitchConfigDelivery) lastReport(switchName string, generation int64) *agent.SwitchConfigReport {
	d.mu.Lock()
	defer d.mu.Unlock()
	if r, ok := d.switchReports[switchName]; ok && r.generation == generation {
		return r.report
	}
	return nil
}

// switchConfigConfirmOwnershipAnnotation on a SwitchConfig confirms the
// claims of the named generation after the switch reported
// OwnershipUnknown. Its value is the generation number.
const switchConfigConfirmOwnershipAnnotation = "sonic.k8c.io/confirm-ownership"

// Reasons of the Configured condition for the switch's ownership report.
const (
	switchConfigReasonOwnershipUnknown = api.SwitchConfigReasonOwnershipUnknown
	switchConfigReasonDeleteBlocked    = "DeleteBlocked"
)

// ownership builds the ownership section of a delivery. Claims are taken
// from the uncached reader as well as from the compiled sources, so that an
// object the cache has not seen yet is never dropped. Only objects that are
// not being deleted are claimed. It returns nil when the claims cannot be
// listed: the delivery then carries no ownership and nothing is deleted.
func (d *SwitchConfigDelivery) ownership(ctx context.Context, sc *api.SwitchConfig, sources []compileSource) *agent.SwitchConfigOwnership {
	claims := map[string]bool{}
	add := func(kind string, obj client.Object) {
		if switchConfigDelivers(kind) && obj.GetDeletionTimestamp().IsZero() && obj.GetUID() != "" {
			claims[agent.ClaimID(kind, string(obj.GetUID()))] = true
		}
	}
	for _, s := range sources {
		add(s.Kind, s.Obj)
	}
	reader := d.Network.APIReader
	if reader == nil {
		return nil
	}
	for _, kind := range compileOrder {
		if !switchConfigDelivers(kind) {
			continue
		}
		_, list := compileObjects(kind)
		if list == nil {
			return nil
		}
		if err := reader.List(ctx, list); err != nil {
			ctrl.LoggerFrom(ctx).Error(err, "list claims; delivering without ownership", "kind", kind)
			return nil
		}
		if err := meta.EachListItem(list, func(item runtime.Object) error {
			obj := item.(client.Object)
			if compileSourceSwitch(obj) == sc.Name {
				add(kind, obj)
			}
			return nil
		}); err != nil {
			return nil
		}
	}
	// The manager may not write a kind whose write gates are closed, so it
	// asks for none of its deletes either: the kind claim keeps them all. The
	// same holds for MLAG and EVPN, which the agent never deletes: asking
	// would report every later generation as DeleteBlocked and stop a staged
	// rollout at this switch. Management and System configuration is never
	// deleted either: it stays when its object goes, as on the host write
	// path.
	for _, kind := range compileOrder {
		if slices.Contains([]string{"MLAG", "EVPN", "EVPNPeer", compileKindManagement, compileKindSystem}, kind) {
			claims[agent.KindClaim(kind)] = true
			continue
		}
		if switchConfigDelivers(kind) && d.network(kind).networkWritesDisabled(&api.NetworkResourceSpec{ManagementPolicy: api.NetworkManagementPolicyManage}) {
			claims[agent.KindClaim(kind)] = true
		}
	}
	out := &agent.SwitchConfigOwnership{Claims: make([]string, 0, len(claims))}
	for c := range claims {
		out.Claims = append(out.Claims, c)
	}
	sort.Strings(out.Claims)
	if o := sc.Spec.Ownership; o != nil {
		for _, t := range o.Observed {
			if ownershipFieldShared[string(t.Table)] {
				continue
			}
			table := agent.SwitchConfigObservedTable{Table: string(t.Table)}
			for _, k := range t.Keys {
				table.Keys = append(table.Keys, string(k))
			}
			out.Observed = append(out.Observed, table)
		}
		for _, k := range o.Shared {
			out.Shared = append(out.Shared, agent.SwitchConfigSharedKey{Table: string(k.Table), Key: string(k.Key), Fields: append([]string(nil), k.Fields...)})
		}
	}
	out.ConfirmedGeneration = confirmedOwnership(sc)
	return out
}

// confirmedOwnership returns the generation an operator confirmed with the
// confirm-ownership annotation, or 0.
func confirmedOwnership(sc *api.SwitchConfig) int64 {
	if value, ok := sc.Annotations[switchConfigConfirmOwnershipAnnotation]; ok {
		if generation, err := strconv.ParseInt(value, 10, 64); err == nil && generation > 0 {
			return generation
		}
	}
	return 0
}

// ownershipFieldShared are tables whose keys the compiler marks observed for
// one kind while a delivered kind owns other fields of the same key: VLAN
// (observed VLANs, DHCPRelay owns dhcp_servers@) and ACL_TABLE (ACLPolicy
// and ACLBinding own disjoint fields). The compiler does not list these as
// shared keys yet, so their observation is not sent; the agent's field
// ownership in the network journal still keeps foreign fields untouched.
var ownershipFieldShared = map[string]bool{"VLAN": true, "ACL_TABLE": true}

// sendOwnershipOnly reports whether a generation without entries to send
// must still be sent for its deletes.
func (d *SwitchConfigDelivery) sendOwnershipOnly(sc *api.SwitchConfig) bool {
	if !d.Ownership || sc.Status.FailedGeneration == sc.Generation || d.Network.ObserveOnly || !d.Network.AllowNetworkConfig {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	sent := d.ownershipSent[sc.Name]
	if sent.generation != sc.Generation {
		return true
	}
	// An operator's confirmation of this generation is sent once more,
	// also when the generation is already applied.
	confirmed := confirmedOwnership(sc)
	return confirmed == sc.Generation && sent.confirmed != confirmed
}

func (d *SwitchConfigDelivery) ownershipDelivered(switchName string, o *agent.SwitchConfigOwnership, generation int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.ownershipSent == nil {
		d.ownershipSent = map[string]ownershipSent{}
	}
	d.ownershipSent[switchName] = ownershipSent{generation: generation, confirmed: o.ConfirmedGeneration}
}

type unappliedRounds struct {
	generation int64
	rounds     int
}

// retryAfter returns when to run the next round for a switch: zero once the
// generation is applied and nothing is outstanding (deliveryReport.settled),
// switchletRefusalRetry when the switch's agent
// refused this round because it runs as switchlet, otherwise a backoff that
// starts at switchConfigDeliveryRetry for each new generation. The refusal
// is a property of the round (deliveryReport.switchletRefused), not state
// kept across rounds: a later round that the agent accepts, or that fails
// otherwise, retries with the ordinary backoff.
func (d *SwitchConfigDelivery) retryAfter(switchName string, generation int64, applied, switchletRefused bool) time.Duration {
	return d.retryAfterRound(switchName, generation, applied, switchletRefused, false)
}

// retryAfterRound is retryAfter for a round that may continue: a round that
// applied part of the generation and deferred the rest (deliveryReport.
// continues) is followed by the next one after switchConfigContinueRetry,
// and does not count as an unapplied round.
func (d *SwitchConfigDelivery) retryAfterRound(switchName string, generation int64, applied, switchletRefused, continues bool) time.Duration {
	d.mu.Lock()
	defer d.mu.Unlock()
	if applied {
		delete(d.unapplied, switchName)
		return 0
	}
	if continues && !switchletRefused {
		return switchConfigContinueRetry
	}
	if d.unapplied == nil {
		d.unapplied = map[string]unappliedRounds{}
	}
	u := d.unapplied[switchName]
	if u.generation != generation {
		u = unappliedRounds{generation: generation}
	}
	u.rounds++
	d.unapplied[switchName] = u
	if switchletRefused {
		// The switch's agent runs as switchlet and refuses every delivery
		// until it or the Switch is reconfigured.
		return switchletRefusalRetry
	}
	delay := switchConfigDeliveryRetry
	for i := 1; i < u.rounds && delay < switchConfigDeliveryMaxRetry; i++ {
		delay *= 2
	}
	return min(delay, switchConfigDeliveryMaxRetry)
}

// forget drops the backoff state of a deleted switch.
func (d *SwitchConfigDelivery) forget(switchName string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.refusalProbed, switchName)
	delete(d.unapplied, switchName)
	delete(d.ownershipSent, switchName)
	delete(d.switchReports, switchName)
	delete(d.inflight, switchName)
}

// sourceApply is the delivery state of one compiled source object.
type sourceApply struct {
	applied, configured, running, persisted bool
	// status and reason describe the Applied condition when not applied.
	status  metav1.ConditionStatus
	reason  string
	message string
	// onSwitch: staging failed with an error, but the switch reported the
	// object's configuration in place (configurationVerified) when it was
	// observed for the staging. Only a generation awaiting confirmation
	// uses it (restageInFlight); it is not reported.
	onSwitch bool
	// perKind: the object is not delivered through SwitchConfig
	// (deliversSource); the per-kind reconciler writes it.
	perKind bool
}

func (s sourceApply) condition() *metav1.Condition {
	if s.applied {
		return &metav1.Condition{Type: ConditionApplied, Status: metav1.ConditionTrue, Reason: appliedReasonApplied, Message: "The switch applied this object's part of the SwitchConfig generation"}
	}
	return &metav1.Condition{Type: ConditionApplied, Status: s.status, Reason: s.reason, Message: truncateMessage(s.message)}
}

func pendingApply(message string) sourceApply {
	return sourceApply{status: metav1.ConditionUnknown, reason: appliedReasonPending, message: message}
}

func failedApply(reason, message string) sourceApply {
	return sourceApply{status: metav1.ConditionFalse, reason: reason, message: message}
}

// truncateMessage keeps condition messages within the API limit.
func truncateMessage(m string) string {
	const limit = 2048
	if len(m) > limit {
		return m[:limit-3] + "..."
	}
	return m
}

// deliveryReport is the outcome of one delivery round for one generation.
type deliveryReport struct {
	sources map[string]sourceApply
	applied bool
	// rolledBack: the switch rolled the generation back and latched it.
	rolledBack bool
	// switchReport is the agent's ownership report of the last send.
	switchReport *agent.SwitchConfigReport
	// switchletRefused: the switch's agent runs as switchlet and refused
	// this round's send before any handler ran; nothing was written.
	switchletRefused bool
	// round is the outcome of the round as a whole when it did not end
	// with the agent's answer to the generation: the send was refused,
	// failed, not made, or its outcome is unknown or unconfirmed. It is
	// set whatever entries the round carried, also for a delivery of the
	// ownership only, which has none. A round with a round outcome is
	// never applied.
	round *sourceApply
	// nothingSent: nothing of the round reached a handler on the switch.
	// Either the round stopped before its first call that can change the
	// switch (the Switch could not be read, the switch is blocked as not
	// transactional, no connection, the agent did not answer the
	// reachability probe), which leaves attemptedGeneration unchanged, or
	// the agent refused that call before any handler ran (it runs as
	// switchlet, or does not serve ApplySwitchConfig), which counts as
	// attempted (recordSend).
	nothingSent bool
	// noAnswer: the switch gave no answer to this round: the Switch could
	// not be read, there was no connection to the agent (the connect or
	// the reachability probe failed), or the first send got no response at
	// the transport level (gRPC Unavailable, DeadlineExceeded or Canceled)
	// so that its outcome is unknown. Every other outcome is an answer,
	// also a refusal (switchlet, Unimplemented), an answer without the
	// transaction engine, a confirmation that could not be completed after
	// the agent asked for it, and a malformed response.
	noAnswer bool
	// ownershipAccepted: the agent accepted the round's ownership claims
	// (answered without a generation error and did not report its ownership
	// record lost). It is recorded in status.ownershipAcceptedGeneration.
	ownershipAccepted bool
	// deferred: entries were left for the next round because one
	// delivery carries at most switchConfigMaxEVPNEntries EVPN entries.
	deferred bool
	// restaged holds the IDs of the entries restageInFlight sent again
	// without this round's checks; a delivery that carries one is
	// confirm-only (confirmOnly).
	restaged map[string]bool
	// resendFailed is set, instead of round, when a delivery of the
	// ownership only that resent the claims of a generation already
	// applied, whose ownership the switch accepted
	// (status.ownershipAcceptedGeneration; after a manager restart, no
	// operator confirmation of this generation), got no answer from the
	// switch (noAnswer). The generation stays applied, and its conditions
	// stay True with this failure in their message; the resend is retried
	// with the ordinary backoff.
	resendFailed *sourceApply
}

// settled reports whether the switch needs no further round for this
// generation: it is applied and no resend of its ownership is outstanding.
func (r *deliveryReport) settled() bool {
	return r.applied && r.resendFailed == nil
}

// continues reports whether the round sent part of the generation, the
// switch answered it without a failure of the round, and the rest was
// deferred to the next round (limitEVPNEntries).
func (r *deliveryReport) continues() bool {
	return r != nil && r.deferred && r.round == nil
}

// confirmOnly reports whether a delivery of staged must be confirm-only: it
// carries an entry that restageInFlight sent again without this round's
// checks.
func (r *deliveryReport) confirmOnly(staged []*stagedEntry) bool {
	for _, e := range staged {
		if r.restaged[e.id] {
			return true
		}
	}
	return false
}

// failRound records the outcome of the round as a whole and the same state
// for every staged entry.
func (r *deliveryReport) failRound(staged []*stagedEntry, state sourceApply) {
	r.round = &state
	for _, e := range staged {
		r.sources[e.id] = state
	}
}

// stagedEntry is one checked request waiting to be sent.
type stagedEntry struct {
	id      string
	kind    string
	obj     client.Object
	sw      *api.Switch
	target  string
	request *agent.NetworkRequest
	// fresh repeats the checks of the objects the request depends on (see
	// networkStage.run); nil when there are none.
	fresh func() error
}

// recoveryOnSwitch reports whether the manager leaves recovery of the
// delivered kinds to the switch's transaction engine.
func (d *SwitchConfigDelivery) recoveryOnSwitch() bool {
	return d.Network.RecoveryOnSwitch
}

func (d *SwitchConfigDelivery) network(kind string) *NetworkReconciler {
	r := d.Network
	r.Kind = kind
	r.DeliverThroughSwitchConfig = true
	return &r
}

// sendGate returns why a generation must not be sent now, or "": it is
// asked immediately before the generation is recorded as attempted, after
// the connection and the agent's answer, which can take long enough for the
// staged rollout to withdraw or abort a release the compiler read.
type sendGate func(ctx context.Context, sc *api.SwitchConfig) (string, error)

// deliver runs one delivery round for generation sc.Generation and writes
// the SwitchConfig status.
func (d *SwitchConfigDelivery) deliver(ctx context.Context, sc *api.SwitchConfig, sources []compileSource, result compileResult) (*deliveryReport, error) {
	return d.deliverGated(ctx, sc, sources, result, nil)
}

// deliverGated is deliver with a gate asked right before the send (see
// sendGate); nil asks nothing.
func (d *SwitchConfigDelivery) deliverGated(ctx context.Context, sc *api.SwitchConfig, sources []compileSource, result compileResult, gate sendGate) (*deliveryReport, error) {
	report, done, err := d.beginRound(ctx, sc, sources, result, gate)
	if done {
		return report, err
	}
	var staged []*stagedEntry
	for _, s := range sources {
		id := sourceID(s.Kind, s.Obj.GetName())
		outcome, ok := result.Outcomes[id]
		if !ok || !outcome.Compiled || outcome.Observed {
			continue
		}
		if !deliversSource(s) {
			state := perKindApply(s)
			state.perKind = true
			report.sources[id] = state
			continue
		}
		state, entry := d.stage(ctx, sc, s, id, selectedMappings(sources, outcome.Mappings))
		report.sources[id] = state
		if entry != nil {
			staged = append(staged, entry)
		}
	}
	staged = d.recheck(ctx, staged, report)
	staged = d.restageInFlight(ctx, sc, sources, staged, report)
	staged = d.limitEVPNEntries(sc, staged, report)
	if len(staged) > 0 && sc.Status.FailedGeneration == sc.Generation {
		// The switch latched this generation; it is not sent again until
		// the generation changes.
		for _, e := range staged {
			report.sources[e.id] = failedApply(appliedReasonRolledBack, fmt.Sprintf("The switch rolled back generation %d; it is not attempted again until the SwitchConfig changes", sc.Generation))
		}
		staged = nil
	}
	var ownership *agent.SwitchConfigOwnership
	if d.Ownership && (len(staged) > 0 || (!report.pending() && d.sendOwnershipOnly(sc))) {
		ownership = d.ownership(ctx, sc, sources)
	}
	if len(staged) > 0 || ownership != nil {
		// send records the attempt in attemptedGeneration itself,
		// immediately before its first call that can change the switch.
		if err := d.send(ctx, sc, staged, ownership, report, gate); err != nil {
			return nil, err
		}
		if ownership != nil && report.switchReport != nil {
			d.rememberReport(sc.Name, sc.Generation, report.switchReport)
		}
		if len(staged) == 0 && ownershipResend(sc, ownership) && report.unanswered() {
			// The generation was applied, and its ownership accepted, before
			// this manager process remembered it: a resend that the switch
			// did not answer changes nothing on the switch.
			report.resendFailed, report.round = report.round, nil
		}
	}
	if report.round == nil && report.resendFailed == nil && !report.pending() && d.sendOwnershipOnly(sc) {
		// The switch has not accepted this generation's ownership, so it
		// has not deleted what the generation dropped: the claims could not
		// be listed, or nothing was sent. The generation is not applied
		// until it has.
		report.round = &sourceApply{status: metav1.ConditionUnknown, reason: appliedReasonPending,
			message: "the switch has not accepted this generation's ownership claims yet, so it has not deleted the configuration of dropped objects; they are sent once the claims can be listed"}
	}
	if report.switchReport == nil && d.Ownership {
		report.switchReport = d.lastReport(sc.Name, sc.Generation)
	}
	return report, d.writeStatus(ctx, sc, func(st *api.SwitchConfigStatus) {
		report.summarize(sc.Generation, st)
	})
}

// ownershipResend reports whether a delivery of ownership o resends the
// claims of a generation that the status records as applied and whose
// ownership the status records as accepted by the switch
// (ownershipAcceptedGeneration, written by an earlier round, possibly of an
// earlier manager process), and o carries no operator confirmation of this
// generation, which the switch may not have seen. An applied generation
// alone does not imply accepted claims: it may have been applied by a
// manager without --switchconfig-ownership.
func ownershipResend(sc *api.SwitchConfig, o *agent.SwitchConfigOwnership) bool {
	return o != nil && sc.Status.AppliedGeneration == sc.Generation && sc.Status.OwnershipAcceptedGeneration == sc.Generation && o.ConfirmedGeneration != sc.Generation
}

// unanswered reports whether the round failed without any answer of the
// switch (noAnswer: the Switch could not be read, no connection, or a send
// whose outcome is unknown at the transport level). A refusal (switchlet,
// Unimplemented), a switch blocked as not transactional, an unfinished
// confirmation and a malformed response are not: the switch told the
// manager, or will by its own rule make, that the generation is not applied.
func (r *deliveryReport) unanswered() bool {
	return r.round != nil && r.noAnswer
}

// recordSend records that the switch may be applying generation. The
// delivery calls it, and persists the result, immediately before its first
// call for the generation that can change the switch, once the agent has
// answered a read-only call on the same connection and nothing else stops
// the round; a round that provably sent nothing does not call it. The
// manager never lowers attemptedGeneration: what reached the switch cannot
// be told apart from what did not once the outcome of a round is lost (a
// failed status write, a manager restart between the writes), so every
// issued call counts, also one the agent refused before any handler ran (a
// switchlet, an agent without ApplySwitchConfig). The conditions report why
// such a send applied nothing.
func recordSend(st *api.SwitchConfigStatus, generation int64) {
	if st.AttemptedGeneration < generation {
		st.AttemptedGeneration = generation
	}
}

// rememberInFlight keeps the entries of a send that the switch applied and
// verified and that still awaits its confirmation, or forgets them once
// the switch answered anything else for the switch. They are kept only when
// the agent honours confirm-only requests (report.ConfirmOnlySupported):
// restageInFlight sends them again only in such a request.
func (d *SwitchConfigDelivery) rememberInFlight(sc *api.SwitchConfig, staged []*stagedEntry, delivery *agent.SwitchConfigDelivery, results []agent.SwitchConfigEntryResult, report *agent.SwitchConfigReport, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	switch {
	case results != nil && agentclient.SwitchConfigStatusCode(err) == agenterrors.CONFIRMATION_REQUIRED && len(staged) > 0 && report != nil && report.ConfirmOnlySupported:
		if d.inflight == nil {
			d.inflight = map[string]inflightDelivery{}
		}
		entries := make(map[string]*stagedEntry, len(staged))
		for _, e := range staged {
			entries[e.id] = e
		}
		var sent *agent.SwitchConfigDelivery
		if delivery != nil {
			c := *delivery
			c.ConfirmOnly = false
			sent = &c
		}
		d.inflight[sc.Name] = inflightDelivery{uid: sc.UID, generation: sc.Generation, entries: entries, delivery: sent, until: time.Now().Add(switchConfigConfirmTimeout)}
	case results != nil:
		delete(d.inflight, sc.Name)
	}
}

// restageInFlight puts back into the round the entries of the generation
// that awaits its confirmation on the switch and that could not be staged
// again in this round (#144).
//
// The switch confirms a generation only when it receives every entry it
// applied, unchanged. When the confirmation was lost, the next round stages
// the objects again; if one of them fails to stage for a reason outside the
// switch, such as an MLAG peer whose agent does not answer, the round would
// leave it out, and the switch would roll the whole generation back at its
// deadline and latch it. Such an entry is sent again as it was sent before,
// so that the round confirms the generation, only when all of this holds:
//
//   - it is of the same SwitchConfig UID and generation, its object is the
//     same revision as the one in this round, and the remembered send is
//     recent;
//   - its staging failed with an error (an object that changed, is in sync
//     or is pending is not sent again) and the switch reported its
//     configuration in place when it was observed in this round, so that
//     the entry rewrites nothing if the transaction is no longer in flight;
//   - the checks that guard any write pass again: claims, target, and the
//     objects it depends on (for MLAG, the peer's objects) are unchanged
//     since the send. A peer whose objects changed still prevents it.
//
// The local and peer checks that this round's staging failed are not
// repeated, and the observation may be stale: the switch can have rolled
// the transaction back since, for example after an agent restart. So a
// round that carries such an entry is sent confirm-only (#179): the switch
// confirms the transaction still in flight and never starts a new one from
// it; it answers NOT_IN_FLIGHT, with nothing written, when there is none.
func (d *SwitchConfigDelivery) restageInFlight(ctx context.Context, sc *api.SwitchConfig, sources []compileSource, staged []*stagedEntry, report *deliveryReport) []*stagedEntry {
	d.mu.Lock()
	prior, ok := d.inflight[sc.Name]
	d.mu.Unlock()
	if !ok || prior.uid != sc.UID || prior.generation != sc.Generation || time.Now().After(prior.until) {
		return staged
	}
	have := make(map[string]*stagedEntry, len(staged))
	for _, e := range staged {
		have[e.id] = e
	}
	restaged := false
	var target *api.Switch
	if len(staged) > 0 {
		target = staged[0].sw
	}
	out := make([]*stagedEntry, 0, len(staged)+len(prior.entries))
	for _, s := range sources {
		id := sourceID(s.Kind, s.Obj.GetName())
		if e := have[id]; e != nil {
			out = append(out, e)
			delete(have, id)
			continue
		}
		e := prior.entries[id]
		state, observed := report.sources[id]
		if e == nil || !observed || state.status != metav1.ConditionFalse || !state.onSwitch || e.obj.GetUID() != s.Obj.GetUID() || e.obj.GetGeneration() != s.Obj.GetGeneration() {
			continue
		}
		if _, err := d.recheckEntry(ctx, e); err != nil {
			continue
		}
		if e.fresh != nil && e.fresh() != nil {
			continue
		}
		if target != nil && !sameSwitchTarget(target, e.sw) {
			continue
		}
		target = e.sw
		report.sources[id] = pendingApply(fmt.Sprintf("Sent again unchanged to confirm generation %d, which the switch applied and verified; staging it again failed: %s", sc.Generation, state.message))
		out = append(out, e)
		restaged = true
		if report.restaged == nil {
			report.restaged = map[string]bool{}
		}
		report.restaged[id] = true
	}
	if !restaged {
		return staged
	}
	// Entries whose source is not in this round's list keep their place
	// after the others.
	for _, e := range staged {
		if have[e.id] != nil {
			out = append(out, e)
		}
	}
	return out
}

// switchConfigEVPNKinds are the kinds whose entries the switch checks with
// container commands (FRR and swss) one at a time; see
// switchConfigMaxEVPNEntries.
var switchConfigEVPNKinds = map[string]bool{"VXLANTunnel": true, "VLANVNI": true, "EVPN": true, "EVPNPeer": true}

// limitEVPNEntries keeps the staged entries up to and including the last
// EVPN entry within the limit, in their order, and defers the rest to the
// next round, so that the switch can apply and verify the generation's
// transaction within its deadline (#142). Everything after the cut is
// deferred, not only EVPN entries: a later entry may depend on a deferred
// one.
//
// The entries of the generation awaiting its confirmation on the switch
// (inflightIDs) are never deferred (#180): the switch confirms the
// transaction only when it receives every one of them unchanged, and an
// entry earlier in compile order that has become stageable since must not
// push one of them past the cut. They were cut by the same limit when they
// were sent, so they fit; the limit applies to the other entries with what
// is left of it.
func (d *SwitchConfigDelivery) limitEVPNEntries(sc *api.SwitchConfig, staged []*stagedEntry, report *deliveryReport) []*stagedEntry {
	limit := d.MaxEVPNEntries
	if limit <= 0 {
		limit = switchConfigMaxEVPNEntries
	}
	inflight := d.inflightIDs(sc)
	left := limit
	for _, e := range staged {
		if inflight[e.id] && switchConfigEVPNKinds[e.kind] {
			left--
		}
	}
	n, cut := 0, false
	kept := make([]*stagedEntry, 0, len(staged))
	for _, e := range staged {
		if inflight[e.id] {
			kept = append(kept, e)
			continue
		}
		if !cut && switchConfigEVPNKinds[e.kind] {
			n++
			cut = n > left
		}
		if cut {
			report.sources[e.id] = pendingApply(fmt.Sprintf("Deferred to the next round: one SwitchConfig transaction carries at most %d EVPN entries, because the switch checks them one at a time within the transaction's deadline", limit))
			report.deferred = true
			continue
		}
		kept = append(kept, e)
	}
	return kept
}

// inflightIDs returns the IDs of the entries of sc's generation that await
// their confirmation on the switch (rememberInFlight), or nil.
func (d *SwitchConfigDelivery) inflightIDs(sc *api.SwitchConfig) map[string]bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	prior, ok := d.inflight[sc.Name]
	if !ok || prior.uid != sc.UID || prior.generation != sc.Generation || time.Now().After(prior.until) {
		return nil
	}
	ids := make(map[string]bool, len(prior.entries))
	for id := range prior.entries {
		ids[id] = true
	}
	return ids
}

// stage runs the full per-kind check sequence for one object. If every check
// passes, the request is returned for the generation instead of being written.
// selectedMappings returns the SwitchVLANVNIs named in names as the compiler
// saw them in sources: name, UID and generation. A name without a source is
// returned without UID, which no live object matches.
func selectedMappings(sources []compileSource, names []string) []selectedMapping {
	out := make([]selectedMapping, 0, len(names))
	for _, name := range names {
		m := selectedMapping{Name: name}
		for _, s := range sources {
			if s.Kind == "VLANVNI" && s.Obj.GetName() == name {
				m.UID, m.Generation = s.Obj.GetUID(), s.Obj.GetGeneration()
				break
			}
		}
		out = append(out, m)
	}
	return out
}

// mappings are the mappings that the object's mappingSelector selected into
// the generation (compileOutcome.Mappings), for a SwitchEVPN or
// SwitchEVPNPeer.
func (d *SwitchConfigDelivery) stage(ctx context.Context, sc *api.SwitchConfig, s compileSource, id string, mappings []selectedMapping) (sourceApply, *stagedEntry) {
	if s.Kind == compileKindVLAN {
		return d.stageVLAN(ctx, sc, s, id)
	}
	if agent.HostKind(s.Kind) {
		return d.stageHost(ctx, sc, s, id)
	}
	nr := d.network(s.Kind)
	if s.Kind == "EVPN" || s.Kind == "EVPNPeer" {
		nr.evpnSelection = append([]selectedMapping{}, mappings...)
	}
	var entry *stagedEntry
	stage := &networkStage{bind: true}
	stage.run = func(obj client.Object, sw *api.Switch, target string, desired *agent.NetworkRequest, fresh func() error) (string, string) {
		// Only the object revision that was compiled into this generation
		// may be delivered with it.
		if obj.GetUID() != s.Obj.GetUID() || obj.GetGeneration() != s.Obj.GetGeneration() {
			return networkReasonSwitchConfigPending, "The object changed after the SwitchConfig generation was compiled"
		}
		request := *desired
		request.Spec = append([]byte(nil), desired.Spec...)
		entry = &stagedEntry{id: id, kind: s.Kind, obj: obj.DeepCopyObject().(client.Object), sw: sw.DeepCopy(), target: target, request: &request, fresh: fresh}
		return networkReasonSwitchConfigStaged, fmt.Sprintf("All checks passed; staged for SwitchConfig generation %d", sc.Generation)
	}
	out := &networkOutcome{}
	_, err := nr.reconcileNetwork(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(s.Obj)}, stage, out)
	if err == nil {
		err = out.Err
	}
	switch {
	case out.InSync:
		// Also with an error, such as an MLAG peer that cannot be reached: the
		// object's own conditions report it. It must not hold back the
		// generations of a switch that needs no write for the object.
		return networkApply(out.Status, networkRuntimeManaged(s.Obj)), nil
	case err != nil:
		reason := out.Reason
		if reason == "" {
			reason = appliedReasonFailed
		}
		state := failedApply(reason, err.Error())
		state.onSwitch = out.Status.Exists && out.Status.ConfigurationVerified
		return state, nil
	case entry != nil:
		return pendingApply("Staged for the SwitchConfig generation"), entry
	case out.Reason == "WritesDisabled":
		return failedApply(out.Reason, "Writes are disabled by the manager write gates or the object's managementPolicy"), nil
	default:
		return pendingApply(out.Reason + ": " + out.Message), nil
	}
}

// recheck repeats the claim and freshness checks that guard a write
// immediately before the generation is sent, and requires one switch
// identity and endpoint for the whole generation.
func (d *SwitchConfigDelivery) recheck(ctx context.Context, staged []*stagedEntry, report *deliveryReport) []*stagedEntry {
	var kept []*stagedEntry
	for _, e := range staged {
		if reason, err := d.recheckEntry(ctx, e); err != nil {
			report.sources[e.id] = pendingApply(reason + ": " + err.Error())
			if reason == "ConflictingClaim" {
				report.sources[e.id] = failedApply(reason, err.Error())
			}
			continue
		}
		if len(kept) > 0 && !sameSwitchTarget(kept[0].sw, e.sw) {
			report.sources[e.id] = pendingApply("The switch identity or endpoint changed while the generation was staged")
			continue
		}
		kept = append(kept, e)
	}
	return kept
}

func (d *SwitchConfigDelivery) recheckEntry(ctx context.Context, e *stagedEntry) (reason string, err error) {
	if e.kind == compileKindVLAN {
		return d.recheckVLAN(ctx, e)
	}
	if agent.HostKind(e.kind) {
		return d.recheckHost(ctx, e)
	}
	nr := d.network(e.kind)
	if err := nr.checkNetworkClaims(ctx, e.obj, e.sw, e.target); err != nil {
		return "ConflictingClaim", err
	}
	if err := nr.checkNetworkCurrent(ctx, e.obj, e.sw, e.target); err != nil {
		return "TargetChanged", err
	}
	return "", nil
}

// refresh repeats the dependency checks of the staged entries. The delivery
// calls it once the agent has answered, directly before it sends: connecting
// can take long enough for the other side of an MLAG pair to change. An entry
// that fails is left out of the generation and staged again in a later round.
// It returns false when no entry is left of those there were: their objects
// are pending, so the ownership is not delivered alone either.
func refresh(staged []*stagedEntry, report *deliveryReport) ([]*stagedEntry, bool) {
	var kept []*stagedEntry
	for _, e := range staged {
		if e.fresh != nil {
			if err := e.fresh(); err != nil {
				report.sources[e.id] = pendingApply("DependencyChanged: " + err.Error())
				continue
			}
		}
		kept = append(kept, e)
	}
	return kept, len(kept) > 0 || len(staged) == 0
}

func sameSwitchTarget(a, b *api.Switch) bool {
	return a.Name == b.Name && a.UID == b.UID && reflect.DeepEqual(a.Spec.Management, b.Spec.Management) && a.Spec.MacAddress == b.Spec.MacAddress
}

// switchConfigProbeTimeout bounds the read-only call that proves the agent
// reachable before a generation is recorded as attempted and sent.
const switchConfigProbeTimeout = 30 * time.Second

// probeAgent proves with a read-only round trip (GetDeviceInfo, served also
// by an observe-only agent and by one that runs as switchlet) that the agent
// answers on this connection; gRPC dials lazily, so opening the client
// proves nothing. A gRPC error means no proof: nothing has been sent. An
// error the agent itself reported in its response is an answer.
func probeAgent(ctx context.Context, a agentclient.SwitchAgentClient) error {
	ctx, cancel := context.WithTimeout(ctx, switchConfigProbeTimeout)
	defer cancel()
	_, err := a.GetDeviceInfo(ctx)
	if _, isGRPC := grpcstatus.FromError(err); err != nil && isGRPC {
		return err
	}
	return nil
}

// clearStaleRefusal asks the agent of a push switch whose SwitchConfig
// records a refusal as switchlet (SwitchletRefusesPush) with the read-only
// GetDeviceInfo whether it serves push delivery now (#120). The refusal is
// recorded by a delivery round and kept until the next one; while the
// compiler holds the written generation, for example for a newer change the
// staged rollout has not released, no round runs, and the rollout keeps
// treating the switch as one whose switchlet may apply its SwitchConfig on
// its own. When the agent answers that it serves push delivery, the
// refusal's conditions are replaced with reason AgentAcceptsPush, which the
// rollout takes as evidence that the switch applies nothing on its own.
//
// It reads and writes nothing on the switch. An agent that does not answer,
// answers without the field (it predates it) or runs as switchlet leaves the
// refusal in place. The agent is asked at most every
// switchConfigDeliveryRetry per switch.
func (d *SwitchConfigDelivery) clearStaleRefusal(ctx context.Context, sw *api.Switch, sc *api.SwitchConfig) error {
	if sc == nil || d.Network.APIReader == nil || switchutil.DeliveredBySwitchlet(sw) || !refusesPush(sc) {
		return nil
	}
	d.mu.Lock()
	if last, ok := d.refusalProbed[sw.Name]; ok && time.Since(last) < switchConfigDeliveryRetry {
		d.mu.Unlock()
		return nil
	}
	if d.refusalProbed == nil {
		d.refusalProbed = map[string]time.Time{}
	}
	d.refusalProbed[sw.Name] = time.Now()
	d.mu.Unlock()
	factory := d.Network.NewAgentClient
	if factory == nil {
		factory = switchutil.NewAgentClientFromSwitchRef
	}
	a, err := factory(ctx, networkBoundReader{Reader: d.Network.APIReader, target: sw}, &corev1.LocalObjectReference{Name: sw.Name}, "")
	if err != nil {
		return fmt.Errorf("connect to the agent: %w", err)
	}
	if a == nil || (reflect.ValueOf(a).Kind() == reflect.Pointer && reflect.ValueOf(a).IsNil()) {
		return nil
	}
	defer func() {
		if err := closeAgentClient(a); err != nil {
			ctrl.LoggerFrom(ctx).Error(err, "close agent client")
		}
	}()
	// Shorter than the probe before a send: it runs in a reconcile that
	// sends nothing.
	probeCtx, cancel := context.WithTimeout(ctx, switchConfigProbeTimeout/3)
	defer cancel()
	device, err := a.GetDeviceInfo(probeCtx)
	if err != nil || device == nil || !device.PushDelivery {
		return nil
	}
	return d.writeStatus(ctx, sc, func(st *api.SwitchConfigStatus) {
		for _, t := range []string{api.SwitchConfigConditionConfigured, api.SwitchConfigConditionRunning, api.SwitchConfigConditionPersisted} {
			c := meta.FindStatusCondition(st.Conditions, t)
			if c == nil || c.Reason != networkReasonSwitchletRefusesPush {
				continue
			}
			c.Reason = switchConfigReasonAgentAcceptsPush
			c.Message = truncateMessage(fmt.Sprintf("The switch's agent answered as a push agent, so its earlier refusal as switchlet (%s) is stale; generation %d is sent once the rollout releases it", networkReasonSwitchletRefusesPush, sc.Generation))
		}
	})
}

// sendUnanswered reports whether err, returned by a send without any result,
// means that the agent's response never arrived (the transport failed or the
// call ran out of time), as opposed to an error the agent answered or a
// response the client rejected as malformed.
func sendUnanswered(err error) bool {
	switch grpcstatus.Code(err) {
	case codes.Unavailable, codes.DeadlineExceeded, codes.Canceled:
		_, isGRPC := grpcstatus.FromError(err)
		return isGRPC
	}
	return false
}

// sendTarget returns the Switch a round sends to, or nil after failing the
// round with notSent or unreached: the Switch of a delivery without entries
// could not be read, or the switch is blocked as not transactional.
func (d *SwitchConfigDelivery) sendTarget(ctx context.Context, sc *api.SwitchConfig, staged []*stagedEntry, notSent, unreached func(reason, message string)) *api.Switch {
	var sw *api.Switch
	if len(staged) > 0 {
		sw = staged[0].sw
	} else {
		// A delivery without entries, for the generation's deletes.
		sw = &api.Switch{}
		if err := d.Network.APIReader.Get(ctx, client.ObjectKey{Name: sc.Name}, sw); err != nil {
			ctrl.LoggerFrom(ctx).Error(err, "get the switch for an ownership-only delivery")
			unreached(appliedReasonFailed, fmt.Sprintf("get Switch %s for the delivery of the generation's ownership: %v", sc.Name, err))
			return nil
		}
	}
	if message := d.notTransactionalBlock(sw); message != "" {
		notSent(appliedReasonNotTransactional, message)
		return nil
	}
	return sw
}

// errNotSendable stops a round that sends nothing, without an error.
var errNotSendable = errors.New("nothing is sent in this round")

func ignoreNotSendable(err error) error {
	if errors.Is(err, errNotSendable) {
		return nil
	}
	return err
}

// sendable repeats the dependency checks of the staged entries (refresh)
// and then asks gate, if any, whether the generation may be sent now. It
// returns the entries to send, or errNotSendable when no entry is left of
// those there were or gate holds the generation: the round then failed as
// one that sent nothing, and the compiler holds the generation again.
func sendable(ctx context.Context, gate sendGate, sc *api.SwitchConfig, staged []*stagedEntry, report *deliveryReport) ([]*stagedEntry, error) {
	staged, ready := refresh(staged, report)
	if !ready {
		return nil, errNotSendable
	}
	if gate == nil {
		return staged, nil
	}
	held, err := gate(ctx, sc)
	if err != nil || held == "" {
		return staged, err
	}
	report.nothingSent = true
	report.failRound(staged, sourceApply{status: metav1.ConditionUnknown, reason: compiledReasonRolloutPending, message: held})
	return nil, errNotSendable
}

// send delivers the staged entries as one generation and records each result.
// Everything that can stop the round without contacting a handler is checked
// first, and the agent must answer a read-only call on the connection; only
// then is the generation recorded as attempted (recordSend, persisted), and
// the first call that can change the switch follows. It returns an error only
// when that record could not be written; nothing was sent then.
// newDelivery builds the delivery of one round from its staged entries.
func (d *SwitchConfigDelivery) newDelivery(sc *api.SwitchConfig, staged []*stagedEntry, ownership *agent.SwitchConfigOwnership, report *deliveryReport) *agent.SwitchConfigDelivery {
	delivery := &agent.SwitchConfigDelivery{SwitchConfigUID: string(sc.UID), Generation: sc.Generation, Ownership: ownership, RequireTransaction: d.recoveryOnSwitch(), ConfirmOnly: report.confirmOnly(staged)}
	for _, e := range staged {
		delivery.Entries = append(delivery.Entries, agent.SwitchConfigEntry{Source: e.id, Network: e.request})
	}
	return delivery
}

func (d *SwitchConfigDelivery) send(ctx context.Context, sc *api.SwitchConfig, staged []*stagedEntry, ownership *agent.SwitchConfigOwnership, report *deliveryReport, gate sendGate) error {
	// fail fails the round as a whole, whatever entries it carries: a
	// delivery of the ownership only has none, and is not applied either.
	fail := func(reason, message string) {
		report.failRound(staged, failedApply(reason, message))
	}
	// notSent fails a round that sent nothing.
	notSent := func(reason, message string) {
		report.nothingSent = true
		fail(reason, message)
	}
	// unreached fails a round that sent nothing and got no answer.
	unreached := func(reason, message string) {
		report.noAnswer = true
		notSent(reason, message)
	}
	sw := d.sendTarget(ctx, sc, staged, notSent, unreached)
	if sw == nil {
		return nil
	}
	factory := d.Network.NewAgentClient
	if factory == nil {
		factory = switchutil.NewAgentClientFromSwitchRef
	}
	// connect opens a new connection; each call is a new transport, which
	// is what makes a repeated send a confirmation.
	var current agentclient.SwitchAgentClient
	defer func() {
		if current != nil {
			if err := closeAgentClient(current); err != nil {
				ctrl.LoggerFrom(ctx).Error(err, "close agent client")
			}
		}
	}()
	connect := func() (agentclient.SwitchConfigClient, string) {
		if current != nil {
			if err := closeAgentClient(current); err != nil {
				ctrl.LoggerFrom(ctx).Error(err, "close agent client")
			}
			current = nil
		}
		a, err := factory(ctx, networkBoundReader{Reader: d.Network.APIReader, target: sw}, &corev1.LocalObjectReference{Name: sw.Name}, "")
		if err != nil {
			return nil, fmt.Sprintf("connect to the agent: %v", err)
		}
		if a == nil || (reflect.ValueOf(a).Kind() == reflect.Pointer && reflect.ValueOf(a).IsNil()) {
			return nil, "agent client is nil"
		}
		current = a
		deliverer, ok := a.(agentclient.SwitchConfigClient)
		if !ok {
			return nil, "agent client does not support SwitchConfig delivery"
		}
		return deliverer, ""
	}
	deliverer, problem := connect()
	if deliverer == nil {
		unreached(appliedReasonFailed, problem)
		return nil
	}
	if err := probeAgent(ctx, current); err != nil {
		unreached(appliedReasonFailed, fmt.Sprintf("the agent did not answer a read-only call, so nothing was sent: %v", err))
		return nil
	}
	staged, err := sendable(ctx, gate, sc, staged, report)
	if err != nil {
		return ignoreNotSendable(err)
	}
	staged, delivery := d.pauseLine(ctx, sc, sw, staged, d.newDelivery(sc, staged, ownership, report), report)
	if delivery == nil {
		return nil
	}
	ownership = delivery.Ownership
	// From here on a call that can change the switch may be issued: record
	// the attempt first, so that a send whose outcome is lost (a failed
	// status write, a manager restart) still counts as attempted.
	if err := d.writeStatus(ctx, sc, func(st *api.SwitchConfigStatus) { recordSend(st, sc.Generation) }); err != nil {
		return err
	}
	results, switchReport, err := applySwitchConfig(ctx, deliverer, delivery)
	// Only a refusal of the first send means that nothing of this round
	// reached a handler; a refused confirmation follows an answered send.
	_, firstRefused := switchletRefused(sw.Name, err)
	// Only a first send without any response is unanswered; once the agent
	// answered (for example asked for a confirmation), a later lost
	// connection leaves an outcome the switch decides by its own rule.
	firstUnanswered := results == nil && sendUnanswered(err)
	if results == nil && grpcstatus.Code(err) == codes.Unimplemented {
		// The agent's gRPC server does not know ApplySwitchConfig: no
		// handler ran, nothing was applied or deleted. It is an answer.
		report.nothingSent = true
		fail(appliedReasonAgentUnsupported, fmt.Sprintf("the switch's agent does not serve ApplySwitchConfig (%v); nothing was applied or deleted. Upgrade the agent to the manager's release", err))
		return nil
	}
	results, switchReport, problem, err = d.confirm(ctx, connect, delivery, results, switchReport, err)
	d.rememberInFlight(sc, staged, delivery, results, switchReport, err)
	if refused, ok := switchletRefused(sw.Name, err); ok {
		// Refused before any handler ran: the outcome is known, nothing
		// was written. The round fails as a whole, also a delivery of the
		// ownership only, which carries no entry: nothing is applied and
		// the switch deleted nothing. Retried slowly (retryAfter).
		report.switchletRefused = true
		report.nothingSent = firstRefused
		fail(networkReasonSwitchletRefusesPush, refused)
		return nil
	}
	if message := d.appliedWithoutEngine(sw, sc.Generation, results, switchReport, err); message != "" {
		fail(appliedReasonNotTransactional, message)
		return nil
	}
	if ownership != nil {
		report.switchReport = switchReport
		if err == nil && problem == "" && results != nil {
			d.ownershipDelivered(sc.Name, ownership, sc.Generation)
			report.ownershipAccepted = switchReport == nil || switchReport.Ownership != agent.OwnershipUnknown
		}
	}
	if problem != "" {
		// The agent applied the generation and asked for a confirmation
		// that could not be sent: it rolls the generation back at its
		// deadline. This is an answer, not a lost send.
		fail(appliedReasonOutcomeUnknown, fmt.Sprintf("generation %d awaits confirmation, but %s; the switch rolls it back at the deadline", sc.Generation, problem))
		return nil
	}
	if results == nil {
		// Either no response arrived (unknown outcome), or the client
		// rejected the response as malformed (wrong generation, no status):
		// the agent answered something that is not an answer to this
		// generation, which is not treated as a lost send.
		report.noAnswer = firstUnanswered
		message := "no result"
		if err != nil {
			message = err.Error()
		}
		fail(appliedReasonOutcomeUnknown, fmt.Sprintf("deliver SwitchConfig generation %d (outcome may be pending): %s", sc.Generation, message))
		return nil
	}
	recordAnswer(staged, results, err, report, fail)
	return nil
}

// beginRound starts a delivery round. It is done when there is nothing to
// deliver, or when the switch is paused (deliverPaused); nothing is staged
// then. A Switch that cannot be read does not end the round here: staging
// and sending need the Switch as well and stop on the same failure, and
// pauseLine, right before the send, sends nothing that can change the
// switch while the pause cannot be read.
func (d *SwitchConfigDelivery) beginRound(ctx context.Context, sc *api.SwitchConfig, sources []compileSource, result compileResult, gate sendGate) (*deliveryReport, bool, error) {
	report := &deliveryReport{sources: map[string]sourceApply{}}
	if sc.Generation <= 0 || sc.UID == "" {
		return report, true, nil
	}
	held, err := d.pausedNow(ctx, sc)
	if err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "read the pause of the switch; the round continues, and sends nothing that can change the switch unless the pause is read before the send")
		return report, false, nil
	}
	if held == "" {
		return report, false, nil
	}
	report, err = d.deliverPaused(ctx, sc, sources, result, gate, report, held)
	return report, true, err
}

// pausedNow returns the pause message of the switch of sc, read without
// the cache, or "". A Switch that cannot be read is an error: the round
// stops before it stages or sends anything.
func (d *SwitchConfigDelivery) pausedNow(ctx context.Context, sc *api.SwitchConfig) (string, error) {
	err := pausedNow(ctx, d.Network.APIReader, sc.Name)
	if held, paused := switchPaused(err); paused {
		return held, nil
	}
	return "", err
}

// deliverPaused is the delivery round of a paused switch (Switch
// spec.paused). It stages nothing: staging runs the per-kind checks, and
// with them the recovery of a recorded operation, which writes to the
// switch. The only send is the confirmation of the generation the switch
// applied and verified and awaits confirmation for (rememberInFlight), sent
// again exactly as it was sent, confirm-only (pauseLine), so that a pause
// never strands a transaction the switch would otherwise roll back. Every
// other object of the generation is held with reason SwitchPaused.
func (d *SwitchConfigDelivery) deliverPaused(ctx context.Context, sc *api.SwitchConfig, sources []compileSource, result compileResult, gate sendGate, report *deliveryReport, held string) (*deliveryReport, error) {
	d.mu.Lock()
	prior, ok := d.inflight[sc.Name]
	d.mu.Unlock()
	inflight := ok && prior.delivery != nil && prior.uid == sc.UID && prior.generation == sc.Generation && !time.Now().After(prior.until) && sc.Status.FailedGeneration != sc.Generation
	if !inflight && sc.Status.AppliedGeneration >= sc.Generation {
		// The switch has this generation: nothing is held, and its status
		// stays as it is.
		report.applied = true
		return report, nil
	}
	hold := sourceApply{status: metav1.ConditionUnknown, reason: reasonSwitchPaused, message: truncateMessage(fmt.Sprintf("Generation %d is not sent: %s", sc.Generation, held))}
	for _, s := range sources {
		id := sourceID(s.Kind, s.Obj.GetName())
		outcome, ok := result.Outcomes[id]
		if !ok || !outcome.Compiled || outcome.Observed {
			continue
		}
		if !deliversSource(s) {
			state := perKindApply(s)
			state.perKind = true
			report.sources[id] = state
			continue
		}
		report.sources[id] = hold
	}
	if inflight {
		staged := make([]*stagedEntry, 0, len(prior.delivery.Entries))
		for _, entry := range prior.delivery.Entries {
			if e := prior.entries[entry.Source]; e != nil {
				staged = append(staged, e)
			}
		}
		if len(staged) > 0 || prior.delivery.Ownership != nil {
			if err := d.send(ctx, sc, staged, prior.delivery.Ownership, report, gate); err != nil {
				return nil, err
			}
		}
	}
	if report.round == nil && report.pending() {
		report.round = &hold
	}
	if report.switchReport == nil && d.Ownership {
		report.switchReport = d.lastReport(sc.Name, sc.Generation)
	}
	return report, d.writeStatus(ctx, sc, func(st *api.SwitchConfigStatus) {
		report.summarize(sc.Generation, st)
	})
}

// pauseLine draws the line of a pause (Switch spec.paused) for one send. It
// is asked after the agent answered the reachability probe and the rollout
// gate passed, immediately before the attempt is recorded, and reads the
// Switch without the cache.
//
// A switch that is not paused gets delivery as built. A paused switch gets
// nothing new: the only send is the confirmation of the generation it
// applied and verified and awaits confirmation for (rememberInFlight),
// sent again exactly as it was sent, confirm-only, so that the switch
// confirms that transaction and never starts a new one. The agent answers
// NOT_IN_FLIGHT, with nothing written, when the transaction is gone. With
// nothing to confirm the round sends nothing and every staged entry is held
// with reason SwitchPaused. A Switch that cannot be read sends nothing
// either, unless delivery is confirm-only already. It returns the entries
// and the delivery to send, or a nil delivery when nothing is sent.
func (d *SwitchConfigDelivery) pauseLine(ctx context.Context, sc *api.SwitchConfig, sw *api.Switch, staged []*stagedEntry, delivery *agent.SwitchConfigDelivery, report *deliveryReport) ([]*stagedEntry, *agent.SwitchConfigDelivery) {
	err := pausedNow(ctx, d.Network.APIReader, sw.Name)
	if err == nil {
		return staged, delivery
	}
	held, paused := switchPaused(err)
	if !paused {
		if delivery.ConfirmOnly {
			// A confirm-only send never starts a transaction.
			return staged, delivery
		}
		report.nothingSent = true
		report.failRound(staged, failedApply(appliedReasonFailed, truncateMessage(err.Error())))
		return nil, nil
	}
	d.mu.Lock()
	prior, ok := d.inflight[sc.Name]
	d.mu.Unlock()
	if !ok || prior.delivery == nil || prior.uid != sc.UID || prior.generation != sc.Generation || time.Now().After(prior.until) {
		report.nothingSent = true
		report.failRound(staged, sourceApply{status: metav1.ConditionUnknown, reason: reasonSwitchPaused,
			message: truncateMessage(fmt.Sprintf("Generation %d was not sent: %s", sc.Generation, held))})
		return nil, nil
	}
	confirm := *prior.delivery
	confirm.ConfirmOnly = true
	sent := make([]*stagedEntry, 0, len(confirm.Entries))
	inflight := map[string]bool{}
	for _, entry := range confirm.Entries {
		e := prior.entries[entry.Source]
		if e == nil {
			continue
		}
		inflight[e.id] = true
		sent = append(sent, e)
		report.sources[e.id] = pendingApply(fmt.Sprintf("Sent again unchanged, confirm-only, to confirm generation %d, which the switch applied and verified before it was paused; nothing new is sent while it is paused", sc.Generation))
	}
	for _, e := range staged {
		if !inflight[e.id] {
			report.sources[e.id] = sourceApply{status: metav1.ConditionUnknown, reason: reasonSwitchPaused, message: truncateMessage(fmt.Sprintf("Not sent: %s", held))}
		}
	}
	return sent, &confirm
}

// recordAnswer records the agent's answer to a generation it answered with
// one result per entry.
func recordAnswer(staged []*stagedEntry, results []agent.SwitchConfigEntryResult, err error, report *deliveryReport, fail func(reason, message string)) {
	switch agentclient.SwitchConfigStatusCode(err) {
	case agenterrors.TRANSACTION_REQUIRED:
		fail(appliedReasonNotTransactional, err.Error())
		return
	case agenterrors.NETWORK_OPERATION_PENDING:
		fail(appliedReasonOperationPending, err.Error())
		return
	case agenterrors.CONFIRMATION_REQUIRED:
		report.failRound(staged, pendingApply(fmt.Sprintf("Applied by the switch, not confirmed: %v", err)))
		return
	case agenterrors.NOT_IN_FLIGHT:
		// A confirm-only send found no transaction to confirm, or carried
		// entries beyond it: nothing more was written. The generation in
		// flight is forgotten (rememberInFlight), so the next round sends
		// only what it can check again.
		report.failRound(staged, pendingApply(fmt.Sprintf("Sent only to confirm the transaction in flight: %v", err)))
		return
	case agenterrors.ROLLED_BACK:
		report.rolledBack = true
		fail(appliedReasonRolledBack, err.Error())
		return
	}
	for i, e := range staged {
		report.sources[e.id] = entryApply(results[i], e.obj)
	}
	if err != nil {
		// The agent answered every entry but failed the generation: it is
		// not applied, whatever the entries say.
		report.round = &sourceApply{status: metav1.ConditionFalse, reason: appliedReasonFailed, message: err.Error()}
	}
}

// entryApply is the delivery state of one entry of a generation that the
// agent answered.
func entryApply(r agent.SwitchConfigEntryResult, obj client.Object) sourceApply {
	switch {
	case !r.Attempted:
		message := "Not attempted"
		if r.Status != nil && r.Status.Message != "" {
			message = "Not attempted: " + r.Status.Message
		}
		return pendingApply(message)
	case r.Failed():
		message := "the agent returned no result"
		if r.Status != nil && r.Status.Code != 0 {
			message = r.Status.String()
		}
		reason := appliedReasonFailed
		if r.Reason != "" {
			// Observed, SharedField or ForeignConflict.
			reason = r.Reason
		}
		state := failedApply(reason, message)
		if r.Network != nil {
			state.configured, state.running, state.persisted = r.Network.ConfigurationVerified, r.Network.RuntimeVerified, r.Network.PersistenceVerified
		}
		return state
	default:
		return networkApply(api.NetworkResourceStatus{Exists: r.Network.Exists, ConfigurationVerified: r.Network.ConfigurationVerified, RuntimeVerified: r.Network.RuntimeVerified, PersistenceVerified: r.Network.PersistenceVerified}, networkRuntimeManaged(obj))
	}
}

// notTransactionalBlock returns why nothing is sent to this switch: with
// Network.RecoveryOnSwitch, its agent applied an earlier delivery without its
// transaction engine. It is empty otherwise.
func (d *SwitchConfigDelivery) notTransactionalBlock(sw *api.Switch) string {
	if !d.recoveryOnSwitch() || !d.isNotTransactional(sw) {
		return ""
	}
	return "The switch's agent applied an earlier delivery without its transaction engine, and the manager does not recover delivered kinds (--switchconfig-recovery-on-switch). Nothing is sent to it until the manager restarts; run the agent with --switchconfig-transactions"
}

// appliedWithoutEngine checks an answered delivery with
// Network.RecoveryOnSwitch: an agent that answered with results, did not
// refuse the requirement and did not report its transaction engine predates
// the requirement and applied the generation without the engine. Nothing
// recovers such a write, so the switch is marked and not sent to again. It
// returns the message to report, or empty.
func (d *SwitchConfigDelivery) appliedWithoutEngine(sw *api.Switch, generation int64, results []agent.SwitchConfigEntryResult, report *agent.SwitchConfigReport, err error) string {
	if !d.recoveryOnSwitch() || results == nil || agentclient.SwitchConfigStatusCode(err) == agenterrors.TRANSACTION_REQUIRED || (report != nil && report.Transactional) {
		return ""
	}
	d.markNotTransactional(sw)
	return fmt.Sprintf("The switch's agent applied generation %d without its transaction engine, and the manager does not recover delivered kinds (--switchconfig-recovery-on-switch). Nothing is sent to it until the manager restarts; run an agent with --switchconfig-transactions", generation)
}

// isNotTransactional reports whether this switch's agent applied a delivery
// without its transaction engine.
func (d *SwitchConfigDelivery) isNotTransactional(sw *api.Switch) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	uid, ok := d.notTransactional[sw.Name]
	return ok && uid == sw.UID
}

func (d *SwitchConfigDelivery) markNotTransactional(sw *api.Switch) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.notTransactional == nil {
		d.notTransactional = map[string]types.UID{}
	}
	d.notTransactional[sw.Name] = sw.UID
}

// networkRuntimeManaged mirrors the in-sync rule of the per-kind reconciler:
// traditional BGP also needs runtime evidence, and so do SwitchManagement
// and SwitchSystem (their Ready condition requires it).
func networkRuntimeManaged(obj client.Object) bool {
	switch o := obj.(type) {
	case *api.SwitchBGP:
		return o.Spec.Mode == "Traditional"
	case *api.SwitchManagement, *api.SwitchSystem:
		return true
	}
	return false
}

// networkApply applies the per-kind in-sync rule to verification evidence.
func networkApply(st api.NetworkResourceStatus, runtimeManaged bool) sourceApply {
	s := sourceApply{configured: st.ConfigurationVerified, running: st.RuntimeVerified, persisted: st.PersistenceVerified}
	if st.Exists && st.ConfigurationVerified && st.PersistenceVerified && (!runtimeManaged || st.RuntimeVerified) {
		s.applied = true
		return s
	}
	s.status, s.reason = metav1.ConditionFalse, appliedReasonNotVerified
	s.message = fmt.Sprintf("The agent reports exists=%t, configurationVerified=%t, runtimeVerified=%t, persistenceVerified=%t", st.Exists, st.ConfigurationVerified, st.RuntimeVerified, st.PersistenceVerified)
	return s
}

// deliversSource reports whether the delivery writes the object: its kind is
// delivered and, for a SwitchInterface, it manages speed, MTU or FEC, or its
// admin state.
func deliversSource(s compileSource) bool {
	port, ok := s.Obj.(*api.SwitchInterface)
	return switchConfigDelivers(s.Kind) && (!ok || (port.Spec.ManagementPolicy == api.NetworkManagementPolicyManage && managesPortFields(port)) || portAdminManaged(port))
}

func managesPortFields(port *api.SwitchInterface) bool {
	return port.Spec.Speed != nil || port.Spec.MTU != nil || port.Spec.FEC != ""
}

// readyAt reports whether the object's own reconciler reports the condition
// as True for the object's generation, and a message that says what it does
// report.
func readyAt(kind string, obj client.Object, conditionType string) (bool, string) {
	gen := obj.GetGeneration()
	c := meta.FindStatusCondition(*compileSourceConditions(obj), conditionType)
	if c == nil {
		return false, fmt.Sprintf("Waiting for the %s reconciler to report %s", kind, conditionType)
	}
	if c.ObservedGeneration != gen {
		return false, fmt.Sprintf("Waiting for the %s reconciler to report %s for generation %d", kind, conditionType, gen)
	}
	return c.Status == metav1.ConditionTrue, fmt.Sprintf("%s reconciler reports %s=%s: %s: %s", kind, conditionType, c.Status, c.Reason, c.Message)
}

// perKindApply derives the state of an object that its own reconciler writes
// from the status that reconciler reports for the object's generation.
func perKindApply(s compileSource) sourceApply {
	obj := s.Obj
	gen := obj.GetGeneration()
	switch s.Kind {
	case compileKindBreakout, compileKindManagement, compileKindSystem:
		if ok, message := readyAt(s.Kind, obj, "Ready"); !ok {
			return pendingApply(message)
		}
		return sourceApply{applied: true, configured: true, running: true, persisted: true}
	}
	_, status, _ := networkFields(obj)
	state := sourceApply{applied: true, configured: true, running: true, persisted: true}
	if port, ok := obj.(*api.SwitchInterface); !ok || managesPortFields(port) {
		if status.ObservedGeneration != gen {
			return pendingApply(fmt.Sprintf("Waiting for the %s reconciler to observe generation %d", s.Kind, gen))
		}
		state = networkApply(*status, networkRuntimeManaged(obj))
		if !state.applied {
			return pendingApply(fmt.Sprintf("Waiting for the %s reconciler: %s", s.Kind, state.message))
		}
	}
	return state
}

// summarize writes generations and the Configured, Running and Persisted
// conditions for the delivered generation.
func (r *deliveryReport) summarize(generation int64, st *api.SwitchConfigStatus) {
	ids := make([]string, 0, len(r.sources))
	for id := range r.sources {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	// Not applied until shown otherwise: the round must have ended without
	// a round outcome (a refusal, a failed or unconfirmed send, an unknown
	// outcome, ownership the switch has not accepted), and every source
	// must be applied. A round with no source at all is applied only on
	// the first condition.
	allApplied := true
	var blocking, failed []string
	configured, running, persisted := true, true, true
	for _, id := range ids {
		s := r.sources[id]
		configured = configured && s.configured
		running = running && s.running
		persisted = persisted && s.persisted
		if s.applied {
			continue
		}
		allApplied = false
		blocking = append(blocking, id)
		if s.status == metav1.ConditionFalse {
			failed = append(failed, id+": "+s.reason)
		}
	}
	r.applied = r.round == nil && !r.switchletRefused && allApplied
	if !r.applied {
		// Nothing is reported True for a round that is not applied.
		configured, running, persisted = configured && r.round == nil, running && r.round == nil, persisted && r.round == nil
	}
	// attemptedGeneration is written immediately before the first call of a
	// round that can change the switch (send). A round that sends nothing,
	// because every object is still being bound, pending, gated or in
	// conflict, or because it stopped before that call (no connection, no
	// answer to the reachability probe, the Switch unreadable, a switch
	// blocked as not transactional), leaves it unchanged. The one exception
	// is a generation found verified on the switch without a send: the
	// switch holds it, so it counts as attempted and attemptedGeneration
	// never trails appliedGeneration.
	r.recordGenerations(generation, st)
	reason, message := switchConfigReasonApplied, fmt.Sprintf("Generation %d: %d objects verified", generation, len(ids))
	switch {
	case r.round != nil:
		reason = switchConfigReasonPending
		if r.round.status == metav1.ConditionFalse {
			reason = switchConfigReasonFailed
		}
		if r.round.reason == networkReasonSwitchletRefusesPush || r.round.reason == appliedReasonAgentUnsupported || r.round.reason == reasonSwitchPaused {
			reason = r.round.reason
		}
		message = fmt.Sprintf("Generation %d: %s: %s", generation, r.round.reason, r.round.message)
		if len(blocking) > 0 {
			message = fmt.Sprintf("Generation %d: %s: %s (objects: %s)", generation, r.round.reason, r.round.message, summarizeIDs(blocking))
		}
	case len(failed) > 0:
		reason, message = switchConfigReasonFailed, fmt.Sprintf("Generation %d: %s", generation, summarizeIDs(failed))
	case len(blocking) > 0:
		reason, message = switchConfigReasonPending, fmt.Sprintf("Generation %d: waiting for %s", generation, summarizeIDs(blocking))
	}
	if st.FailedGeneration == generation {
		message += stayedApplied(ids, r.sources)
	}
	if f := r.resendFailed; f != nil {
		message = fmt.Sprintf("%s; resending the generation's ownership claims after a manager restart got no answer (%s: %s), retried", message, f.reason, f.message)
	}
	for _, c := range []struct {
		name string
		ok   bool
	}{{api.SwitchConfigConditionConfigured, configured}, {api.SwitchConfigConditionRunning, running}, {api.SwitchConfigConditionPersisted, persisted}} {
		status := metav1.ConditionFalse
		if c.ok {
			status = metav1.ConditionTrue
		}
		condReason := reason
		if c.ok {
			condReason = switchConfigReasonApplied
		}
		meta.SetStatusCondition(&st.Conditions, metav1.Condition{Type: c.name, Status: status, Reason: condReason, Message: truncateMessage(message), ObservedGeneration: generation})
	}
	if r.round == nil {
		// A failed round reports why it failed; the ownership report of
		// an earlier round of the generation does not replace it.
		r.summarizeOwnership(generation, st)
	}
}

// stayedApplied names the objects that stay applied on the switch after it
// rolled back a generation (#180): a generation sent in parts
// (limitEVPNEntries), or with only the entries not in sync yet, is rolled back
// only in the part the switch failed, and the objects that an earlier part
// or generation applied stay in place. It is empty when there are none.
func stayedApplied(ids []string, sources map[string]sourceApply) string {
	var stay []string
	for _, id := range ids {
		// Only what a SwitchConfig transaction applied; objects that the
		// per-kind reconciler writes are not the rollback's business.
		if s := sources[id]; s.applied && !s.perKind {
			stay = append(stay, id)
		}
	}
	if len(stay) == 0 {
		return ""
	}
	return fmt.Sprintf("; the rollback undid only the entries of the part sent last: %d objects of the generation that an earlier part or generation applied stay in place (%s)", len(stay), summarizeIDs(stay))
}

// recordGenerations records the round's outcome in the generation fields:
// failedGeneration for a rollback, ownershipAcceptedGeneration for accepted
// claims, appliedGeneration (and attemptedGeneration, which never trails
// it) for an applied generation. None of them is lowered here.
func (r *deliveryReport) recordGenerations(generation int64, st *api.SwitchConfigStatus) {
	if r.rolledBack {
		st.FailedGeneration = generation
	}
	if r.ownershipAccepted && st.OwnershipAcceptedGeneration < generation {
		st.OwnershipAcceptedGeneration = generation
	}
	if r.applied {
		st.AppliedGeneration = generation
		if st.AttemptedGeneration < generation {
			st.AttemptedGeneration = generation
		}
	}
}

// summarizeOwnership reports the switch's ownership state on the Configured
// condition: a lost ownership record, or deletes the switch refused.
func (r *deliveryReport) summarizeOwnership(generation int64, st *api.SwitchConfigStatus) {
	sr := r.switchReport
	if sr == nil {
		return
	}
	c := meta.FindStatusCondition(st.Conditions, api.SwitchConfigConditionConfigured)
	if c == nil {
		return
	}
	switch {
	case len(sr.DeleteBlocked) > 0:
		c.Status, c.Reason = metav1.ConditionFalse, switchConfigReasonDeleteBlocked
		c.Message = truncateMessage(fmt.Sprintf("Generation %d: the switch kept the configuration of dropped objects: %s", generation, summarizeIDs(sr.DeleteBlocked)))
	case sr.Ownership == agent.OwnershipUnknown:
		// The generation's own configuration may be in place; what is
		// unknown is whether configuration of dropped objects remains.
		c.Reason = switchConfigReasonOwnershipUnknown
		c.Message = truncateMessage(fmt.Sprintf("Generation %d: the switch lost its record of owned configuration and deletes nothing until an operator confirms the claims: annotate this SwitchConfig with %s=%d. %s", generation, switchConfigConfirmOwnershipAnnotation, generation, c.Message))
	}
}

func summarizeIDs(ids []string) string {
	const shown = 5
	if len(ids) <= shown {
		return strings.Join(ids, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(ids[:shown], ", "), len(ids)-shown)
}

func (d *SwitchConfigDelivery) writeStatus(ctx context.Context, sc *api.SwitchConfig, mutate func(*api.SwitchConfigStatus)) error {
	original := sc.DeepCopy()
	mutate(&sc.Status)
	if reflect.DeepEqual(original.Status, sc.Status) {
		return nil
	}
	if err := d.Network.Status().Patch(ctx, sc, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})); err != nil {
		return fmt.Errorf("update SwitchConfig status: %w", err)
	}
	return nil
}

// pending reports whether a source still waits for binding, a check or the
// switch. A delivery without entries is sent only when none does: the
// claims then ride along with the entries once they are staged.
func (r *deliveryReport) pending() bool {
	for _, s := range r.sources {
		if !s.applied && s.status == metav1.ConditionUnknown {
			return true
		}
	}
	return false
}

// source returns the delivery state of one source; a nil report has none.
func (r *deliveryReport) source(id string) (sourceApply, bool) {
	if r == nil {
		return sourceApply{}, false
	}
	s, ok := r.sources[id]
	return s, ok
}
