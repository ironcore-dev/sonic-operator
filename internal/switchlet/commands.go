// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	agent "github.com/kubermatic-labs/sonic-operator/internal/agent/types"
	"github.com/kubermatic-labs/sonic-operator/internal/switchcommand"
)

// Commander runs SwitchCommand requests on the switch. The switchlet checks
// every request against the allowlist before it calls the Commander, and
// never calls it for two requests at the same time.
type Commander interface {
	// Permits returns switchcommand.ErrOutsideWriteCeiling when the local
	// write ceiling does not permit the command, or
	// switchcommand.ErrNotSupported when the switch cannot run it.
	Permits(d switchcommand.Definition) error
	// Run runs a validated request other than Diff and writes its output
	// to out. It returns when ctx ends at the latest.
	Run(ctx context.Context, req api.SwitchCommandRequest, out io.Writer) error
	// Observe reads the running configuration of one SwitchConfig entry.
	// It never writes.
	Observe(ctx context.Context, e agent.SwitchConfigEntry) (*agent.NetworkResult, error)
	// BootTime returns when the switch last booted, on the clock of
	// Config.Now. It is the evidence that a Reboot found running after a
	// restart of the switchlet completed.
	BootTime() (time.Time, error)
}

// Output limits of a SwitchCommand.
const (
	DefaultCommandOutput = 64 * 1024
	MaxCommandOutput     = 256 * 1024
	commandMessageLimit  = 4096
)

// commandRunner serves the switch's SwitchCommand: one request at a time.
type commandRunner struct {
	informer cache.SharedIndexInformer
	wake     chan struct{}

	mu sync.Mutex
	// pending is a finished request whose status could not be written
	// yet. It is written again, and the request is never run again.
	pending *pendingResult
	// handled is the last request this process finished, refused or
	// reported. The watch may still show it as Running after its result
	// was written; it is not taken for an interrupted request then.
	handled struct {
		uid types.UID
		id  string
	}
}

type pendingResult struct {
	uid    types.UID
	status api.SwitchCommandStatus
}

func (s *Switchlet) newCommandRunner() error {
	lw := cache.NewListWatchFromClient(s.clients.switchConfigs, "switchcommands", s.cfg.Namespace, fields.OneTermEqualSelector("metadata.name", s.cfg.Name))
	r := &commandRunner{wake: make(chan struct{}, 1)}
	r.informer = cache.NewSharedIndexInformer(lw, &api.SwitchCommand{}, 10*time.Minute, cache.Indexers{})
	notify := func(any) {
		select {
		case r.wake <- struct{}{}:
		default:
		}
	}
	if _, err := r.informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    notify,
		UpdateFunc: func(_, obj any) { notify(obj) },
	}); err != nil {
		return err
	}
	s.commands = r
	return nil
}

// runCommands is the only goroutine that runs requests, so that requests do
// not run concurrently on the switch.
func (s *Switchlet) runCommands(ctx context.Context) {
	r := s.commands
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); r.informer.Run(ctx.Done()) }()
	defer wg.Wait()
	backoff := s.cfg.MinBackoff
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	for {
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-r.wake:
		case <-timer.C:
		}
		if !r.informer.HasSynced() {
			timer.Reset(time.Second)
			continue
		}
		retry := s.SyncCommand(ctx)
		timer.Stop()
		if retry == 0 {
			backoff = s.cfg.MinBackoff
			continue
		}
		timer.Reset(backoff)
		backoff = min(backoff*2, s.cfg.MaxBackoff)
	}
}

// currentCommand returns the watched SwitchCommand, or nil.
func (s *Switchlet) currentCommand() *api.SwitchCommand {
	if s.commands == nil {
		return nil
	}
	obj, ok, err := s.commands.informer.GetStore().GetByKey(s.cfg.Namespace + "/" + s.cfg.Name)
	if err != nil || !ok {
		return nil
	}
	c, ok := obj.(*api.SwitchCommand)
	if !ok {
		return nil
	}
	return c.DeepCopy()
}

// SyncCommand serves the pending request of the watched SwitchCommand once.
// It returns 0 when nothing is left to do until the object changes, or
// retryBackoff.
//
// A request runs at most once. Its status is set to Running, over a write
// that kube-apiserver accepts only for the version of the object that holds
// this request, before anything runs; if that write fails, nothing runs. A
// request found Running after a restart of the switchlet is not run again:
// it is reported as interrupted, except a Reboot after which the switch
// booted (see rebootCompleted), which is reported as succeeded.
//
// A Reboot is refused while a SwitchConfig transaction or its commit-confirm
// window is in flight (see holdTransactions), and no generation is applied
// while it runs.
//
// One switchlet serves a switch. A second switchlet process for the same
// switch would take the first one's Running request for an interrupted one.
func (s *Switchlet) SyncCommand(ctx context.Context) time.Duration {
	if s.commands == nil {
		return 0
	}
	if retry, done := s.flushPendingResult(ctx); !done {
		return retry
	}
	cmd := s.currentCommand()
	if cmd == nil || cmd.Spec.Request == nil {
		return 0
	}
	req := cmd.Spec.Request
	if h := s.commands.handled; h.uid == cmd.UID && h.id == req.ID {
		return 0
	}
	now := metav1.NewTime(s.cfg.Now())
	if cmd.Status.RequestID == req.ID {
		if api.SwitchCommandTerminal(cmd.Status.Phase) {
			return 0
		}
		st := cmd.Status
		if msg, ok := s.rebootCompleted(req, &st); ok {
			finish(&st, now, api.SwitchCommandSucceeded, api.SwitchCommandReasonRebooted, msg, nil)
			s.cfg.Logf("SwitchCommand %s: %s", req.ID, msg)
			return s.finishCommand(ctx, cmd, st)
		}
		msg := "the switchlet restarted while the request was running; it is not run again"
		if req.Command == api.SwitchCommandReboot {
			msg += ". There is no evidence that the switch booted after the request started, so the reboot is not reported as completed"
		}
		finish(&st, now, api.SwitchCommandFailed, api.SwitchCommandReasonInterrupted, msg, nil)
		return s.finishCommand(ctx, cmd, st)
	}
	st := api.SwitchCommandStatus{RequestID: req.ID, Command: req.Command, StartTime: &now, ExecutedBy: s.Username()}
	if err := s.checkCommandOwner(cmd); err != nil {
		finish(&st, now, api.SwitchCommandRefused, api.SwitchCommandReasonNotForThisSwitch, err.Error(), nil)
		s.cfg.Logf("SwitchCommand %s refused: %v", req.ID, err)
		return s.finishCommand(ctx, cmd, st)
	}
	def, err := switchcommand.Validate(req)
	if err == nil {
		err = s.cfg.Commander.Permits(def)
	}
	if err != nil {
		finish(&st, now, api.SwitchCommandRefused, refusalReason(err), err.Error(), nil)
		s.cfg.Logf("SwitchCommand %s refused: %v", req.ID, err)
		return s.finishCommand(ctx, cmd, st)
	}
	if def.Name == api.SwitchCommandReboot {
		release, why := s.holdTransactions(ctx)
		if why != "" {
			finish(&st, now, api.SwitchCommandRefused, api.SwitchCommandReasonTransactionInFlight, why, nil)
			s.cfg.Logf("SwitchCommand %s refused: %s", req.ID, why)
			return s.finishCommand(ctx, cmd, st)
		}
		defer release()
	}
	st.Phase, st.Reason, st.Message = api.SwitchCommandRunning, "", ""
	if err := s.patchCommandStatus(ctx, cmd.UID, func(cur *api.SwitchCommand) error {
		if cur.Spec.Request == nil || !equality.Semantic.DeepEqual(cur.Spec.Request, req) {
			return errors.New("the request changed before it started")
		}
		if cur.Status.RequestID == req.ID {
			return errors.New("the request was already started")
		}
		return s.checkCommandOwner(cur)
	}, st); err != nil {
		s.cfg.Logf("not running SwitchCommand %s: %v", req.ID, err)
		return retryBackoff
	}
	s.cfg.Logf("running SwitchCommand %s: %s", req.ID, describe(req))
	out := &switchcommand.LimitedBuffer{Limit: s.outputLimit()}
	runCtx, cancel := context.WithTimeout(ctx, switchcommand.Timeout(req))
	note := ""
	if def.Name == api.SwitchCommandDiff {
		note, err = s.diff(runCtx, out, out.Limit)
	} else {
		err = s.cfg.Commander.Run(runCtx, *req, out)
	}
	timedOut := errors.Is(runCtx.Err(), context.DeadlineExceeded)
	cancel()
	end := metav1.NewTime(s.cfg.Now())
	switch {
	case err == nil:
		finish(&st, end, api.SwitchCommandSucceeded, api.SwitchCommandReasonCompleted, note, out)
	case timedOut:
		finish(&st, end, api.SwitchCommandFailed, api.SwitchCommandReasonTimeout, fmt.Sprintf("the command did not finish within %s", switchcommand.Timeout(req)), out)
	case errors.Is(err, switchcommand.ErrInvalid), errors.Is(err, switchcommand.ErrOutsideWriteCeiling), errors.Is(err, switchcommand.ErrNotSupported):
		finish(&st, end, api.SwitchCommandRefused, refusalReason(err), err.Error(), out)
	default:
		finish(&st, end, api.SwitchCommandFailed, api.SwitchCommandReasonCommandFailed, err.Error(), out)
	}
	s.cfg.Logf("SwitchCommand %s: %s %s", req.ID, st.Phase, st.Reason)
	return s.finishCommand(ctx, cmd, st)
}

// rebootCompleted reports whether a Reboot found Running after a restart of
// the switchlet completed: the switch booted after the request started. The
// start time was written before the reboot was asked for, on the same clock
// as the boot time; a switchlet that restarted without a reboot runs in a
// boot that began before the request. It cannot tell a boot the request
// caused from another one after it, so the message says what was observed.
func (s *Switchlet) rebootCompleted(req *api.SwitchCommandRequest, st *api.SwitchCommandStatus) (string, bool) {
	if req.Command != api.SwitchCommandReboot || st.Command != api.SwitchCommandReboot || st.StartTime == nil {
		return "", false
	}
	boot, err := s.cfg.Commander.BootTime()
	if err != nil {
		s.cfg.Logf("reading the switch's boot time for SwitchCommand %s: %v", req.ID, err)
		return "", false
	}
	if !boot.After(st.StartTime.Time) {
		return "", false
	}
	return fmt.Sprintf("the switch booted at %s, after the reboot request started at %s; the switchlet restarted before it could report the result, and the request was not run again",
		boot.UTC().Format(time.RFC3339), st.StartTime.UTC().Format(time.RFC3339)), true
}

// transactionCheckTimeout bounds the wait for the transaction journal before
// a Reboot. The engine holds its lock through a transaction, so a journal
// that cannot be read in time is taken for one in flight.
const transactionCheckTimeout = 3 * time.Second

// holdTransactions checks that no SwitchConfig transaction is in flight and
// keeps the switchlet from applying a generation until release is called.
// refusal says why a Reboot cannot run now. A transaction that the agent's
// gRPC API starts after the check still runs under the engine's power-loss
// recovery.
func (s *Switchlet) holdTransactions(ctx context.Context) (release func(), refusal string) {
	if !s.applying.TryLock() {
		return nil, "a SwitchConfig generation is being applied or is in its commit-confirm window; the reboot did not run. Issue it again once the generation is confirmed or rolled back"
	}
	ctx, cancel := context.WithTimeout(ctx, transactionCheckTimeout)
	defer cancel()
	st, err := s.cfg.Applier.EngineStatus(ctx)
	switch {
	case err != nil:
		s.applying.Unlock()
		return nil, fmt.Sprintf("the transaction journal could not be read (%v), so a SwitchConfig transaction may be in flight; the reboot did not run. Issue it again later", err)
	case st.Entry != nil:
		s.applying.Unlock()
		return nil, fmt.Sprintf("SwitchConfig transaction %s of generation %s is in flight (phase %s); the reboot did not run. Issue it again once the generation is confirmed or rolled back",
			st.Entry.ID, st.Entry.Generation, st.Entry.Phase)
	}
	return s.applying.Unlock, ""
}

// checkCommandOwner checks that the SwitchCommand is controlled by the
// Switch object of the switch's identity, switch:<name>:<tag>:<generation>,
// where tag is derived from that object's UID. A SwitchCommand of an
// earlier Switch of the same name, or one nobody bound to a Switch, is not
// served.
func (s *Switchlet) checkCommandOwner(cmd *api.SwitchCommand) error {
	ref := metav1.GetControllerOf(cmd)
	if ref == nil || ref.Kind != "Switch" || ref.APIVersion != api.GroupVersion.String() || ref.Name != s.cfg.Name {
		return fmt.Errorf("the SwitchCommand has no controller owner reference to Switch %s; kubectl sonic sets it", s.cfg.Name)
	}
	parts := strings.Split(s.Username(), ":")
	if len(parts) != 4 || parts[0] != "switch" || parts[1] != s.cfg.Name {
		return fmt.Errorf("the switch identity %q is not of Switch %s", s.Username(), s.cfg.Name)
	}
	if api.SwitchIdentityTag(ref.UID) != parts[2] {
		return fmt.Errorf("the SwitchCommand belongs to another Switch object named %s (UID %s), not to this switch's", s.cfg.Name, ref.UID)
	}
	return nil
}

func describe(req *api.SwitchCommandRequest) string {
	parts := []string{string(req.Command)}
	if req.Interface != "" {
		parts = append(parts, "interface="+req.Interface)
	}
	if req.VRF != "" {
		parts = append(parts, "vrf="+req.VRF)
	}
	return strings.Join(parts, " ")
}

func refusalReason(err error) string {
	switch {
	case errors.Is(err, switchcommand.ErrOutsideWriteCeiling):
		return api.SwitchCommandReasonOutsideWriteCeiling
	case errors.Is(err, switchcommand.ErrNotSupported):
		return api.SwitchCommandReasonNotSupported
	}
	return api.SwitchCommandReasonInvalidRequest
}

func finish(st *api.SwitchCommandStatus, end metav1.Time, phase api.SwitchCommandPhase, reason, message string, out *switchcommand.LimitedBuffer) {
	st.Phase, st.Reason, st.Message, st.CompletionTime = phase, reason, truncate(message, commandMessageLimit), &end
	if out != nil {
		st.Output, st.OutputBytes, st.OutputTruncated = out.String(), out.Total(), out.Truncated()
	}
}

func (s *Switchlet) outputLimit() int {
	switch {
	case s.cfg.MaxCommandOutput <= 0:
		return DefaultCommandOutput
	case s.cfg.MaxCommandOutput > MaxCommandOutput:
		return MaxCommandOutput
	}
	return s.cfg.MaxCommandOutput
}

// finishCommand writes the final status of the request. If the write fails,
// the result is kept and written again; the request is not run again.
func (s *Switchlet) finishCommand(ctx context.Context, cmd *api.SwitchCommand, st api.SwitchCommandStatus) time.Duration {
	s.commands.handled.uid, s.commands.handled.id = cmd.UID, st.RequestID
	s.commands.mu.Lock()
	s.commands.pending = &pendingResult{uid: cmd.UID, status: st}
	s.commands.mu.Unlock()
	retry, _ := s.flushPendingResult(ctx)
	return retry
}

// flushPendingResult writes a kept result. done is false while it could not
// be written.
func (s *Switchlet) flushPendingResult(ctx context.Context) (time.Duration, bool) {
	s.commands.mu.Lock()
	p := s.commands.pending
	s.commands.mu.Unlock()
	if p == nil {
		return 0, true
	}
	// Only this goroutine starts requests, so no later request can have
	// started; the result is written onto the object it was run for.
	err := s.patchCommandStatus(ctx, p.uid, func(*api.SwitchCommand) error { return nil }, p.status)
	if err != nil && !errors.Is(err, ErrReplaced) {
		s.cfg.Logf("writing the result of SwitchCommand %s: %v", p.status.RequestID, err)
		return retryBackoff, false
	}
	if err != nil {
		s.cfg.Logf("dropping the result of SwitchCommand %s: %v", p.status.RequestID, err)
	}
	s.commands.mu.Lock()
	if s.commands.pending == p {
		s.commands.pending = nil
	}
	s.commands.mu.Unlock()
	return 0, true
}

// patchCommandStatus replaces the status of the switch's SwitchCommand with
// uid, after check accepted the current object, with the resourceVersion
// that was read as precondition (see patchStatus).
func (s *Switchlet) patchCommandStatus(ctx context.Context, uid types.UID, check func(*api.SwitchCommand) error, st api.SwitchCommandStatus) error {
	if uid == "" {
		return errors.New("status write without the SwitchCommand's UID")
	}
	ctx, cancel := context.WithTimeout(ctx, s.cfg.RequestTimeout)
	defer cancel()
	k := s.clients
	for attempt := 1; ; attempt++ {
		cur := &api.SwitchCommand{}
		err := k.switchConfigs.Get().Namespace(s.cfg.Namespace).Resource("switchcommands").Name(s.cfg.Name).Do(ctx).Into(cur)
		if apierrors.IsNotFound(err) {
			return fmt.Errorf("%w: SwitchCommand %s/%s with UID %s no longer exists", ErrReplaced, s.cfg.Namespace, s.cfg.Name, uid)
		}
		if err != nil {
			return err
		}
		if cur.UID != uid {
			return fmt.Errorf("%w: SwitchCommand %s/%s now has UID %s, not %s", ErrReplaced, s.cfg.Namespace, s.cfg.Name, cur.UID, uid)
		}
		if err := check(cur); err != nil {
			return err
		}
		cur.Status = st
		cur.APIVersion, cur.Kind = api.GroupVersion.String(), "SwitchCommand"
		body, err := json.Marshal(cur)
		if err != nil {
			return err
		}
		// An update of the status subresource carries the resourceVersion
		// read above; kube-apiserver refuses it if the object changed.
		err = k.switchConfigs.Put().Namespace(s.cfg.Namespace).Resource("switchcommands").Name(s.cfg.Name).SubResource("status").Body(body).Do(ctx).Error()
		if !apierrors.IsConflict(err) || attempt >= statusWriteAttempts {
			return err
		}
	}
}

// diff compares the switch's SwitchConfig with the running configuration and
// writes a report of at most limit bytes (see switchcommand.DiffReport.Fit).
// note is set when the report had to be cut.
func (s *Switchlet) diff(ctx context.Context, out io.Writer, limit int) (note string, err error) {
	sc := s.current()
	if sc == nil {
		return "", fmt.Errorf("the switch has no SwitchConfig %s/%s", s.cfg.Namespace, s.cfg.Name)
	}
	rep := switchcommand.DiffReport{SwitchConfig: sc.Name, Generation: sc.Generation, AppliedGeneration: sc.Status.AppliedGeneration}
	var secrets map[string][]byte
	if keys := ReferencedSecretKeys(&sc.Spec); len(keys) > 0 {
		if secrets, err = s.secretValues(ctx, keys); err != nil {
			return "", err
		}
	}
	d, err := Translate(sc, confirmedOwnership(sc), secrets)
	if err != nil {
		rep.NotTranslated = truncate(err.Error(), 2048)
	} else {
		for _, e := range d.Entries {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			rep.Entries = append(rep.Entries, s.diffEntry(ctx, e))
		}
		if d.Ownership != nil {
			held, err := s.cfg.Applier.Claims(ctx)
			if err != nil {
				return "", fmt.Errorf("reading the switch's claims: %w", err)
			}
			want := map[string]bool{}
			for _, c := range d.Ownership.Claims {
				want[c] = true
			}
			extra := map[string]bool{}
			for _, c := range held {
				if _, owner, ok := strings.Cut(c, "/"); ok && owner != "*" && !want[c] {
					extra[c] = true
				}
			}
			rep.ExtraClaims = slices.Sorted(maps.Keys(extra))
		}
	}
	b, err := rep.Fit(limit)
	if err != nil {
		return "", err
	}
	if _, err := out.Write(b); err != nil {
		return "", err
	}
	if rep.Truncated {
		return fmt.Sprintf("the diff report was cut at the output limit of %d bytes: %d differing entries and %d extra claims are listed, %d and %d are not; raise --switchlet-command-output-bytes to see them all",
			limit, len(rep.Entries), len(rep.ExtraClaims), rep.OmittedEntries, rep.OmittedExtraClaims), nil
	}
	return "", nil
}

func (s *Switchlet) diffEntry(ctx context.Context, e agent.SwitchConfigEntry) switchcommand.DiffEntry {
	de := switchcommand.DiffEntry{Source: e.Source, Kind: e.Network.Kind, OwnerID: e.Network.OwnerID, Desired: switchcommand.Redact(e.Network.Spec)}
	res, err := s.cfg.Commander.Observe(ctx, e)
	switch {
	case err != nil:
		de.State, de.Message = switchcommand.DiffError, truncate(err.Error(), 1024)
	case res == nil:
		de.State, de.Message = switchcommand.DiffError, "the switch returned no result"
	case !res.Exists:
		de.State = switchcommand.DiffMissing
	case res.ConfigurationVerified:
		de.State = switchcommand.DiffInSync
	default:
		de.State = switchcommand.DiffDrifted
	}
	if res != nil {
		de.Observed = switchcommand.Redact(res.Observed)
		if res.Message != "" {
			de.Message = truncate(res.Message, 1024)
		}
	}
	return de
}
