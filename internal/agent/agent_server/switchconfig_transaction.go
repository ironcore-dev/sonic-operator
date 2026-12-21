// SPDX-License-Identifier: Apache-2.0

package agent_server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"log"
	"sync"
	"time"

	agenterrors "github.com/kubermatic-labs/sonic-operator/internal/agent/errors"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/host"
	"github.com/kubermatic-labs/sonic-operator/internal/agent/txn"
	pb "github.com/kubermatic-labs/sonic-operator/pkg/agent/proto"
	"google.golang.org/protobuf/proto"
)

var (
	switchConfigTransactions         = flag.Bool("switchconfig-transactions", false, "Apply SwitchConfig generations through the transaction engine: snapshot, journal, commit-confirm with rollback at the deadline, and a failed-generation latch. Requires --transaction-journal-dir and --network-journal-dir")
	transactionJournalDir            = flag.String("transaction-journal-dir", "", "Private persistent absolute directory of the transaction journal; required with --switchconfig-transactions")
	transactionDeadline              = flag.Duration("transaction-deadline", txn.DefaultDeadline, "Commit-confirm deadline of a SwitchConfig generation on the boot-relative clock")
	allowTransactionsWithoutWatchdog = flag.Bool("allow-transactions-without-watchdog", false, "Apply SwitchConfig generations although the independent rollback watchdog (sonic-operator-host-recovery with transactionJournalDir) is not running. Then only the agent's own deadline timer rolls back, and a crashed or hung agent cannot. Lab use only")
	transactionConfirmSettle         = flag.Duration("transaction-confirm-settle", txn.DefaultConfirmSettle, "How long after verification a confirmation of a SwitchConfig generation is refused as too early, so that a delayed cut of the management path shows first; capped at half the confirm window (a quarter of the deadline)")
)

// transactionOptions configure the transaction engine of SwitchConfig
// generations.
type transactionOptions struct {
	Enabled       bool
	Dir           string
	Deadline      time.Duration
	ConfirmSettle time.Duration
	// AllowWithoutWatchdog skips the check that the independent rollback
	// watchdog runs (--allow-transactions-without-watchdog).
	AllowWithoutWatchdog bool
	// WatchdogConfig reads the installed recovery configuration of the
	// rollback watchdog. Set, every apply first checks that the watchdog
	// passes over Dir, and refuses with the cause otherwise. Unset (tests),
	// only the heartbeat is checked.
	WatchdogConfig func() (host.RecoveryConfig, error)
	// HostGroups registers the management and system table groups
	// (--host-journal-dir is set). Their engine is resolved through the
	// server's hostEngine when they are used.
	HostGroups bool
	// Confirm, when set, confirms each generation synchronously after
	// verification (the switchlet's status write over a new connection)
	// instead of waiting for the same generation to be delivered again.
	Confirm func(context.Context, txn.Generation) error
}

// switchConfigDigest binds a generation to its exact entries.
func switchConfigDigest(request *pb.ApplySwitchConfigRequest) (string, error) {
	data, err := proto.MarshalOptions{Deterministic: true}.Marshal(&pb.ApplySwitchConfigRequest{SwitchConfigUid: request.GetSwitchConfigUid(), Generation: request.GetGeneration(), Entries: request.GetEntries(), Ownership: request.GetOwnership()})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// verifySwitchConfig reads every entry back. It fails unless every entry's
// configuration is verified in CONFIG_DB.
func (s *proxyServer) verifySwitchConfig(ctx context.Context, request *pb.ApplySwitchConfigRequest) (*pb.ApplySwitchConfigResponse, error) {
	out := &pb.ApplySwitchConfigResponse{Status: &pb.Status{}, Generation: request.GetGeneration()}
	var failed error
	resource, _ := s.generationResources(ctx, request, "get", generationGroups(request), nil)
	for i, entry := range request.GetEntries() {
		result := &pb.SwitchConfigEntryResult{Source: entry.GetSource(), Attempted: true}
		out.Results = append(out.Results, result)
		response, err := resource(i)
		switch {
		case err != nil:
			result.Status = &pb.Status{Code: agenterrors.SERVER_ERROR, Message: err.Error()}
		case response.GetStatus().GetCode() != 0:
			result.Status = response.GetStatus()
		default:
			result.Status = &pb.Status{}
		}
		result.Network = response.GetResult()
		if failed == nil {
			switch {
			case result.Status.GetCode() != 0:
				failed = fmt.Errorf("%s: %s", entry.GetSource(), result.Status.GetMessage())
			case !result.GetNetwork().GetConfigurationVerified():
				failed = fmt.Errorf("%s: configuration not verified", entry.GetSource())
			}
		}
	}
	return out, failed
}

// inflightSwitchConfig is the request of the transaction that awaits
// confirmation. It is kept in memory only: an agent restart rolls the
// transaction back.
type inflightSwitchConfig struct {
	mu      sync.Mutex
	digest  string
	request *pb.ApplySwitchConfigRequest
}

func (f *inflightSwitchConfig) set(digest string, request *pb.ApplySwitchConfigRequest) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.digest, f.request = digest, proto.Clone(request).(*pb.ApplySwitchConfigRequest)
}

func (f *inflightSwitchConfig) clear(digest string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.digest == digest {
		f.digest, f.request = "", nil
	}
}

// containedIn returns the in-flight request when request is a different
// request of the same generation with the same ownership that contains every
// in-flight entry unchanged, and its digest.
func (f *inflightSwitchConfig) containedIn(request *pb.ApplySwitchConfigRequest, digest string) (*pb.ApplySwitchConfigRequest, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	prior := f.request
	if prior == nil || f.digest == digest || prior.GetSwitchConfigUid() != request.GetSwitchConfigUid() || prior.GetGeneration() != request.GetGeneration() || !proto.Equal(prior.GetOwnership(), request.GetOwnership()) {
		return nil, ""
	}
	entries := map[string]*pb.SwitchConfigEntry{}
	for _, e := range request.GetEntries() {
		entries[e.GetSource()] = e
	}
	for _, e := range prior.GetEntries() {
		if !proto.Equal(e, entries[e.GetSource()]) {
			return nil, ""
		}
	}
	return proto.Clone(prior).(*pb.ApplySwitchConfigRequest), f.digest
}

// switchConfigPlan is the transaction plan of a validated request. Its apply
// first deletes the claims round drops, if any. The responses of its apply
// and verify are stored in applied and verified.
func (s *proxyServer) switchConfigPlan(request *pb.ApplySwitchConfigRequest, digest string, round *ownershipRound, applied, verified **pb.ApplySwitchConfigResponse) txn.Plan {
	return txn.Plan{
		Generation: txn.Generation{UID: request.GetSwitchConfigUid(), Number: request.GetGeneration(), Digest: digest},
		Groups:     planGroups(request),
		Apply: func(ctx context.Context) error {
			began := time.Now()
			ctx, meter := txn.WithWaitMeter(ctx)
			s.baselines.set(digest, s.observeBaseline(ctx, request))
			// Dropped claims are deleted first, so that their fields are
			// free for the entries of this generation.
			if round != nil {
				if err := s.deleteClaims(ctx, round); err != nil {
					return err
				}
			}
			*applied = s.dispatchSwitchConfig(ctx, request)
			generation := txn.Generation{UID: request.GetSwitchConfigUid(), Number: request.GetGeneration()}
			if (*applied).GetStatus().GetCode() != 0 {
				message := (*applied).GetStatus().GetMessage()
				if switchConfigNotReady(*applied) {
					elapsed := time.Since(began)
					if !switchConfigTooSlow(ctx, elapsed, meter.Waited()) {
						s.tooSlow.reset()
					} else if s.tooSlow.count(generation) >= switchConfigMaxTooSlow {
						return fmt.Errorf("the generation does not fit into the transaction's apply time (%s, of which %s waiting for other writers; %d applies in a row): %s", elapsed.Round(time.Second), meter.Waited().Round(time.Second), switchConfigMaxTooSlow, message)
					}
					// Rolled back like any failed apply, but not latched
					// (up to a bound): the generation is applied again
					// once the switch is ready.
					return fmt.Errorf("%w: %s", txn.ErrNotReady, message)
				}
				s.tooSlow.reset()
				return errors.New(message)
			}
			s.tooSlow.reset()
			return nil
		},
		Verify: func(ctx context.Context) error {
			var err error
			*verified, err = s.verifyGeneration(ctx, request, s.baselines.get(digest))
			return err
		},
	}
}

// switchConfigNotReady reports whether a generation failed only because the
// switch was not ready for some of its entries: every entry that was
// attempted and failed was answered NOT_READY, which means that nothing of
// it was written. Entries that were not attempted (the apply time ran out
// while an entry waited) do not count.
func switchConfigNotReady(out *pb.ApplySwitchConfigResponse) bool {
	failed := 0
	for _, r := range out.GetResults() {
		if !r.GetAttempted() || r.GetStatus().GetCode() == 0 {
			continue
		}
		if r.GetStatus().GetCode() != agenterrors.NOT_READY {
			return false
		}
		failed++
	}
	return failed > 0
}

// switchConfigMaxTooSlow is how many applies of one generation in a row may
// run out their apply time by their own work before it is latched.
const switchConfigMaxTooSlow = 2

// switchConfigTooSlow reports whether a generation whose failed entries were
// all answered NOT_READY ran out of its apply time by itself rather than
// because the switch was busy (#180): the apply time ended, and less than
// half of it was spent waiting for locks that other writers held or for a
// dependency to become ready (txn.WaitMeter, over every entry, the baseline
// and the deletion of dropped claims, whether the entry succeeded or not).
// A generation whose own work took most of the time does not fit into the
// transaction's time; once that happened switchConfigMaxTooSlow times in a
// row it is latched like any other failure, instead of being applied again
// up to the not-ready bound. A single such apply is not proof: the switch
// may have been slow for another reason.
func switchConfigTooSlow(ctx context.Context, elapsed, waited time.Duration) bool {
	return ctx.Err() != nil && waited < elapsed/2
}

// tooSlowCounter counts consecutive too-slow applies per generation number.
// It is kept in memory only: after a restart the not-ready bound of the
// transaction engine still holds.
type tooSlowCounter struct {
	mu         sync.Mutex
	generation txn.Generation
	n          int
}

// count records one more too-slow apply of generation and returns the
// number in a row.
func (c *tooSlowCounter) count(generation txn.Generation) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.generation.SameNumber(generation) {
		c.generation, c.n = generation, 0
	}
	c.n++
	return c.n
}

func (c *tooSlowCounter) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.generation, c.n = txn.Generation{}, 0
}

// applySwitchConfigTransaction applies a validated generation through the
// transaction engine. The first call applies and verifies it and answers
// CONFIRMATION_REQUIRED. The same generation sent again over a different
// connection before the deadline is the confirmation: it is verified again,
// persisted and answered with status 0. Otherwise the engine rolls the
// generation back at the deadline and latches it: it is answered with
// ROLLED_BACK and not attempted again until the generation changes, with any
// entry set.
//
// The controller sends only the entries that are not in sync yet, so after
// it restarts during the confirm window it can send the same generation
// with more entries than the transaction in flight. Such a request confirms
// the transaction in flight when it contains every one of its entries
// unchanged and the same ownership; it is then applied as a new
// transaction.
//
// A confirm-only request (confirm_only) never starts a transaction: it
// confirms the transaction in flight that it matches or contains, and is
// answered NOT_IN_FLIGHT, with nothing written, when there is none, for
// example because an agent restart rolled it back. The controller sends
// such a request when it carries entries that it could not check again in
// this round (#179): a new transaction of them would be guarded only by the
// switch's own checks.
func (s *proxyServer) applySwitchConfigTransaction(ctx context.Context, request *pb.ApplySwitchConfigRequest) *pb.ApplySwitchConfigResponse {
	digest, err := switchConfigDigest(request)
	if err != nil {
		return switchConfigNotAttempted(request, err.Error())
	}
	conn := hostConnection(ctx)
	if prior, priorDigest := s.inflight.containedIn(request, digest); prior != nil {
		out, confirmed := s.confirmContained(ctx, request, prior, priorDigest, conn)
		switch {
		case out != nil:
			return out
		case confirmed && request.GetConfirmOnly():
			return s.confirmedOnly(ctx, request, prior)
		}
	}
	round := s.prepareOwnership(request)
	var applied, verified *pb.ApplySwitchConfigResponse
	plan := s.switchConfigPlan(request, digest, round, &applied, &verified)
	var report txn.Report
	if request.GetConfirmOnly() {
		report, err = s.transactions.Confirm(withManagementCandidate(ctx, request), plan, conn)
		if errors.Is(err, txn.ErrNotInFlight) {
			return switchConfigNotInFlight(request, fmt.Sprintf("generation %d is not in flight with these entries, and the request is confirm-only; it is not applied as a new transaction", request.GetGeneration()))
		}
	} else {
		report, err = s.transactions.Apply(withManagementCandidate(ctx, request), plan, conn)
	}
	if err != nil && report.Outcome == "" {
		return switchConfigNotAttempted(request, "transaction: "+err.Error())
	}
	switch report.Outcome {
	case txn.OutcomeAwaitingConfirmation:
		s.inflight.set(digest, request)
	default:
		s.inflight.clear(digest)
	}
	out := verified
	if out == nil {
		out = applied
	}
	if out == nil || report.Outcome == txn.OutcomeApplied {
		// A repeated call that ran neither apply nor verify, or a
		// confirmation: its verify ran before persist, so read every entry
		// back again to report the persisted state.
		out, _ = s.verifySwitchConfig(ctx, request)
	}
	if round != nil {
		out.Ownership = round.state()
		out.Deleted, out.DeleteBlocked = round.deleted, round.blocked
	}
	out = switchConfigTransactionResponse(out, request, report, err)
	if report.Outcome == txn.OutcomeApplied {
		if err := s.recordAppliedOwnership(ctx, request, round); err != nil {
			out.Status = &pb.Status{Code: agenterrors.SERVER_ERROR, Message: err.Error()}
		}
	}
	return out
}

// confirmContained confirms the in-flight transaction of prior with request,
// which contains all of prior. It returns nil when request is to be applied
// itself: prior was confirmed now (confirmed), or is no longer in flight.
// Otherwise it returns the answer to request.
func (s *proxyServer) confirmContained(ctx context.Context, request, prior *pb.ApplySwitchConfigRequest, priorDigest, conn string) (out *pb.ApplySwitchConfigResponse, confirmed bool) {
	round := s.prepareOwnership(prior)
	var applied, verified *pb.ApplySwitchConfigResponse
	report, err := s.transactions.Confirm(ctx, s.switchConfigPlan(prior, priorDigest, round, &applied, &verified), conn)
	if report.Outcome != "" && report.Outcome != txn.OutcomeAwaitingConfirmation {
		s.inflight.clear(priorDigest)
	}
	switch {
	case errors.Is(err, txn.ErrNotInFlight):
		return nil, false
	case err != nil && report.Outcome == "":
		return switchConfigNotAttempted(request, "transaction: "+err.Error()), false
	case report.Outcome == txn.OutcomeApplied:
		if err := s.recordAppliedOwnership(ctx, prior, round); err != nil {
			out, _ := s.verifySwitchConfig(ctx, request)
			out.Status = &pb.Status{Code: agenterrors.SERVER_ERROR, Message: err.Error()}
			return out, true
		}
		return nil, true
	}
	// Report the in-flight transaction's outcome on this request's entries;
	// nothing of this request beyond it was applied.
	out, _ = s.verifySwitchConfig(ctx, request)
	if round != nil {
		out.Ownership = round.state()
	}
	return switchConfigTransactionResponse(out, request, report, err), false
}

// confirmedOnly answers a confirm-only request that confirmed the
// transaction of prior, which it contains: the entries beyond prior were not
// applied, so the request is answered NOT_IN_FLIGHT with the state of every
// entry, and those entries as not attempted.
func (s *proxyServer) confirmedOnly(ctx context.Context, request, prior *pb.ApplySwitchConfigRequest) *pb.ApplySwitchConfigResponse {
	confirmed := map[string]bool{}
	for _, e := range prior.GetEntries() {
		confirmed[e.GetSource()] = true
	}
	message := fmt.Sprintf("confirmed the transaction of generation %d in flight; the request's other entries were not applied, because it is confirm-only", request.GetGeneration())
	out, _ := s.verifySwitchConfig(ctx, request)
	for _, r := range out.GetResults() {
		if !confirmed[r.GetSource()] {
			r.Attempted = false
			r.Status = &pb.Status{Code: agenterrors.NOT_IN_FLIGHT, Message: "not attempted: " + message}
		}
	}
	out.Status = &pb.Status{Code: agenterrors.NOT_IN_FLIGHT, Message: message}
	return out
}

// recordAppliedOwnership saves the ownership record of an applied
// generation, if the agent keeps one and ownership is known or confirmed.
func (s *proxyServer) recordAppliedOwnership(ctx context.Context, request *pb.ApplySwitchConfigRequest, round *ownershipRound) error {
	if round == nil || (!round.known && !round.confirmed) {
		return nil
	}
	if err := s.recordOwnership(ctx, request, round); err != nil {
		return fmt.Errorf("generation %d applied, but the ownership record was not saved: %v", request.GetGeneration(), err)
	}
	return nil
}

// switchConfigNotAttempted answers a request none of whose entries was
// attempted, with SERVER_ERROR.
func switchConfigNotAttempted(request *pb.ApplySwitchConfigRequest, message string) *pb.ApplySwitchConfigResponse {
	out := &pb.ApplySwitchConfigResponse{Status: &pb.Status{Code: agenterrors.SERVER_ERROR, Message: message}, Generation: request.GetGeneration()}
	for _, entry := range request.GetEntries() {
		out.Results = append(out.Results, &pb.SwitchConfigEntryResult{Source: entry.GetSource(), Status: &pb.Status{Code: agenterrors.SERVER_ERROR, Message: "not attempted: " + message}})
	}
	return out
}

// switchConfigNotInFlight answers a confirm-only request that confirmed
// nothing, with NOT_IN_FLIGHT; none of its entries was attempted.
func switchConfigNotInFlight(request *pb.ApplySwitchConfigRequest, message string) *pb.ApplySwitchConfigResponse {
	out := &pb.ApplySwitchConfigResponse{Status: &pb.Status{Code: agenterrors.NOT_IN_FLIGHT, Message: message}, Generation: request.GetGeneration()}
	for _, entry := range request.GetEntries() {
		out.Results = append(out.Results, &pb.SwitchConfigEntryResult{Source: entry.GetSource(), Status: &pb.Status{Code: agenterrors.NOT_IN_FLIGHT, Message: "not attempted: " + message}})
	}
	return out
}

// switchConfigTransactionResponse sets the generation status of out from
// the transaction report.
func switchConfigTransactionResponse(out *pb.ApplySwitchConfigResponse, request *pb.ApplySwitchConfigRequest, report txn.Report, err error) *pb.ApplySwitchConfigResponse {
	switch report.Outcome {
	case txn.OutcomeApplied:
		out.Status = &pb.Status{}
	case txn.OutcomeAwaitingConfirmation:
		message := fmt.Sprintf("generation %d applied and verified in transaction %s; confirm by sending it again over a new connection within %s, or it is rolled back", request.GetGeneration(), report.Transaction, report.Remaining.Round(time.Second))
		if report.Reason != "" {
			message = report.Reason + "; " + message
		}
		out.Status = &pb.Status{Code: agenterrors.CONFIRMATION_REQUIRED, Message: message}
	case txn.OutcomeRolledBack:
		message := fmt.Sprintf("generation %d rolled back: %s; not attempted again until the generation changes", request.GetGeneration(), report.Reason)
		if err != nil {
			message += fmt.Sprintf(" (rollback incomplete, retrying; writes stay frozen: %v)", err)
		}
		out.Status = &pb.Status{Code: agenterrors.ROLLED_BACK, Message: message}
		for _, r := range out.Results {
			r.Attempted = true
			if r.GetStatus().GetCode() == 0 {
				r.Status = &pb.Status{Code: agenterrors.ROLLED_BACK, Message: message}
			}
		}
	}
	return out
}

// configureTransactions opens the transaction engine for SwitchConfig
// generations, installs its write guard and starts recovery and the deadline
// timer. Writes are refused until recovery completes.
func configureTransactions(ctx context.Context, backend any, server *proxyServer, o transactionOptions) error {
	if !o.Enabled {
		if o.Dir != "" {
			return fmt.Errorf("--transaction-journal-dir requires --switchconfig-transactions")
		}
		if o.AllowWithoutWatchdog {
			return fmt.Errorf("--allow-transactions-without-watchdog requires --switchconfig-transactions")
		}
		return nil
	}
	if o.Dir == "" {
		return fmt.Errorf("--switchconfig-transactions requires --transaction-journal-dir")
	}
	b, ok := backend.(interface {
		NetworkTransactionGroup() (txn.Group, error)
		SetTransactionGuard(func(context.Context) error)
	})
	if !ok {
		return fmt.Errorf("backend does not support transactions")
	}
	group, err := b.NetworkTransactionGroup()
	if err != nil {
		return err
	}
	groups := []txn.Group{group}
	if o.HostGroups {
		groups = append(groups, hostTransactionGroups(server.resolveHostEngine)...)
	}
	opts := txn.Options{Deadline: o.Deadline, ConfirmSettle: o.ConfirmSettle, Confirm: o.Confirm}
	if o.AllowWithoutWatchdog {
		log.Printf("WARNING: --allow-transactions-without-watchdog: SwitchConfig generations are applied without the independent rollback watchdog")
	} else {
		// The engine refuses to apply unless the independent watchdog has
		// recently completed a pass over this journal.
		heartbeat := &txn.HeartbeatWatchdog{Dir: o.Dir, Groups: []string{group.Name()}}
		opts.Watchdog = heartbeat
		if o.WatchdogConfig != nil {
			opts.Watchdog = &installedWatchdog{HeartbeatWatchdog: heartbeat, config: o.WatchdogConfig}
		}
	}
	engine, err := txn.Open(o.Dir, groups, opts)
	if err != nil {
		return err
	}
	b.SetTransactionGuard(engine.Guard)
	server.transactions = engine
	server.verifyWait = switchConfigVerifyWait
	go func() {
		for {
			err := engine.Recover(ctx)
			if err == nil {
				break
			}
			log.Printf("transaction journal recovery failed, retrying: %v", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Second):
			}
		}
		engine.Run(ctx)
	}()
	return nil
}
