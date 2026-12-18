// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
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
	// BootID returns the kernel's boot ID, which changes with every boot
	// and not with steps of the wall clock. A Reboot found running after a
	// restart of the switchlet completed only if it differs from the boot
	// ID recorded when the request started.
	BootID() (string, error)
}

// Output limits of a SwitchCommand.
const (
	DefaultCommandOutput = 64 * 1024
	MaxCommandOutput     = 256 * 1024
	commandMessageLimit  = 4096
	// maxStatusBody bounds the encoded SwitchCommand the switchlet writes
	// with a result. etcd refuses a request above 1.5 MiB by default, and
	// JSON escapes some bytes of the output up to six-fold (< is \u003c).
	maxStatusBody = 1 << 20
	// resultWriteAttempts bounds the attempts to write a result that
	// kube-apiserver answers with an error, before the output is dropped
	// from it, and then before the result is given up.
	resultWriteAttempts = 6
)

// DefaultRebootApplyHold is the default of Config.RebootApplyHold.
const DefaultRebootApplyHold = 10 * time.Minute

// commandRunner serves the switch's SwitchCommand: one request at a time.
type commandRunner struct {
	informer cache.SharedIndexInformer
	wake     chan struct{}
	// record is the switch's durable record of the destructive requests
	// it started; nil without Config.CommandRecordDir.
	record *executedRecord
	// release, when set, releases the claim on the record (see
	// executedRecord.claim) that this process keeps while the result of the
	// destructive request it handled is pending.
	release func()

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
	// started is set when status showed the request Running before the
	// result: the result then replaces only a status of this request.
	started bool
	// attempts counts the writes kube-apiserver refused; reduced is set
	// once the output was dropped from status.
	attempts int
	reduced  bool
}

func (s *Switchlet) newCommandRunner() error {
	lw := cache.NewListWatchFromClient(s.clients.switchConfigs, "switchcommands", s.cfg.Namespace, fields.OneTermEqualSelector("metadata.name", s.cfg.Name))
	r := &commandRunner{wake: make(chan struct{}, 1), record: newExecutedRecord(s.cfg.CommandRecordDir)}
	if r.record != nil {
		r.record.elapsed = s.cfg.Elapsed
	}
	r.informer = cache.NewSharedIndexInformer(lw, &api.SwitchCommand{}, 10*time.Minute, cache.Indexers{})
	// A refused watch or list of SwitchCommand is handled like one of
	// SwitchConfig: reconnect on a 401 with a valid certificate, and read
	// the bootstrap's identity on a 401 or 403.
	if err := r.informer.SetWatchErrorHandlerWithContext(func(ctx context.Context, rf *cache.Reflector, err error) {
		cache.DefaultWatchErrorHandler(ctx, rf, err)
		s.refused(err)
	}); err != nil {
		return err
	}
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
	s.logCommandRecord()
	return nil
}

// logCommandRecord names the record of executed requests at startup, and
// says whether a Reboot can run with it. It only reads the record.
func (s *Switchlet) logCommandRecord() {
	if s.cfg.CommandRecordDir == "" {
		s.cfg.Logf("SwitchCommand: no record of executed requests is configured; every Reboot request is refused")
		return
	}
	s.cfg.Logf("SwitchCommand: the record of executed Reboot requests is %s; it must be on host storage that survives a reboot, a replacement of the agent (container) and a change of the SONiC image (/host, not /var/lib)",
		s.commands.record.path())
	switch _, err := s.commands.record.Lookup(""); {
	case errors.Is(err, errRecordMissing):
		s.cfg.Logf("SwitchCommand: the record of executed requests %s does not exist; it is created once kube-apiserver's clock can be read", s.commands.record.path())
		if w := recordLocationWarning(s.commands.record.dir, legacyCommandRecordDir); w != "" {
			s.cfg.Logf("SwitchCommand: WARNING: %s", w)
		}
	case err != nil:
		s.cfg.Logf("SwitchCommand: %v; every Reboot request is refused until it is usable", err)
	}
}

// legacyCommandRecordDir is the default record directory of earlier
// releases, in the overlay of one SONiC image.
const legacyCommandRecordDir = "/var/lib/sonic-operator/switchlet-commands"

// recordLocationWarning says, for a record that does not exist in dir,
// what suggests that dir is not where the record was kept, or not on
// storage that outlives the agent's container: legacy (the default of
// earlier releases) holds a record, which is not migrated; or dir itself
// does not exist, so it is created now, which is what happens in a
// container without the host directory mounted, every time the container
// is replaced. Whether a directory is on such storage cannot be told for
// sure; "" when nothing suggests otherwise.
func recordLocationWarning(dir, legacy string) string {
	var why []string
	if legacy != "" && filepath.Clean(legacy) != filepath.Clean(dir) {
		if _, err := os.Lstat(filepath.Join(legacy, executedRecordFile)); err == nil {
			why = append(why, fmt.Sprintf("a record exists at %s, the default of earlier releases; it is not migrated, and the new record created here refuses every Reboot issued before its creation plus %s (to keep using the old record, set --switchlet-command-record-dir=%s)", legacy, freshRecordMargin, legacy))
		}
	}
	if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		why = append(why, fmt.Sprintf("the directory %s does not exist and is created with the record; if the agent runs in a container, mount it from the host at the same path, or every new container starts with an empty record and refuses every Reboot for about an hour", dir))
	}
	if len(why) == 0 {
		return ""
	}
	return "no record of executed requests in " + dir + ": " + strings.Join(why, "; ")
}

// ensureCommandRecord creates the record of executed requests if it does
// not exist, and gives a record of an earlier release, which has none, its
// since: in both cases the latest of recordClockReadings readings of
// kube-apiserver's clock, each within ClockSkew of the switch's clock (see
// executedRecord). It returns true once the record exists with a since, or
// when no record is configured or another try does not help.
//
// A record that does not exist where one existed before (a new disk, a
// container without the host directory, a removed directory) has lost the
// ids of the Reboots the switch ran: a new record refuses every Reboot
// issued before it was created plus freshRecordMargin, so none of them can
// run again. That is logged loudly, and louder when the switch's
// SwitchCommand shows a request this switch handled.
func (s *Switchlet) ensureCommandRecord(ctx context.Context) bool {
	rec := s.commands.record
	if rec == nil {
		return true
	}
	_, err := rec.Lookup("")
	missing := errors.Is(err, errRecordMissing)
	if err != nil && !missing {
		return true
	}
	if !missing {
		if since, err := rec.Since(); err != nil || !since.IsZero() {
			return true
		}
	}
	server, err := s.recordClock(ctx)
	if err != nil {
		s.cfg.Logf("SwitchCommand: not setting up the record of executed requests yet: %v", err)
		return false
	}
	if !missing {
		if err := rec.rebase(server); err != nil {
			s.cfg.Logf("SwitchCommand: setting the creation time of the record of executed requests %s, written by an earlier release: %v; every Reboot request is refused until it has one", rec.path(), err)
			return false
		}
		s.cfg.Logf("SwitchCommand: the record of executed requests %s, written by an earlier release, had no creation time; it is trusted from %s (kube-apiserver's clock) on, "+
			"and every Reboot issued before %s is refused", rec.path(), server.UTC().Format(time.RFC3339), server.Add(freshRecordMargin).UTC().Format(time.RFC3339))
		return true
	}
	created, err := rec.Create(server)
	switch {
	case err != nil:
		s.cfg.Logf("SwitchCommand: creating the record of executed requests %s: %v; every Reboot request is refused until it exists", rec.path(), err)
		return false
	case !created:
		return true
	}
	s.cfg.Logf("SwitchCommand: WARNING: created a new, empty record of executed requests %s at %s (kube-apiserver's clock). "+
		"If this switch ran Reboot requests before, their record was lost (a new disk, an agent container without the host directory mounted, a removed directory); "+
		"every Reboot issued before %s is refused, so none of them runs again",
		rec.path(), server.UTC().Format(time.RFC3339), server.Add(freshRecordMargin).UTC().Format(time.RFC3339))
	if cmd := s.currentCommand(); cmd != nil && cmd.Status.RequestID != "" && cmd.Status.ExecutedBy != "" && cmd.Status.ExecutedBy == s.Username() {
		s.cfg.Logf("SwitchCommand: WARNING: the SwitchCommand's status shows request %s (%s), handled by this switch (%s), but the switch had no record of executed requests: "+
			"the record was lost or removed. Check %s", cmd.Status.RequestID, cmd.Status.Command, cmd.Status.ExecutedBy, rec.path())
	}
	return true
}

// recordClockReadings is how many readings of kube-apiserver's clock set a
// record's since: the latest counts, so that one replica whose clock lags
// does not set it early.
const recordClockReadings = 3

// recordClock reads kube-apiserver's clock recordClockReadings times, each
// checked against the switch's clock (see checkServerClock), and returns
// the latest reading.
func (s *Switchlet) recordClock(ctx context.Context) (time.Time, error) {
	return latestReading(recordClockReadings, func() (time.Time, error) {
		return s.checkServerClock(ctx, &api.SwitchCommandRequest{})
	}, s.commands.record.Observe)
}

// latestReading takes n readings with read, passes each to observe, and
// returns the latest; the first error ends it.
func latestReading(n int, read func() (time.Time, error), observe func(time.Time)) (time.Time, error) {
	var latest time.Time
	for range n {
		t, err := read()
		if err != nil {
			return time.Time{}, err
		}
		observe(t)
		if t.After(latest) {
			latest = t
		}
	}
	return latest, nil
}

// runCommands is the only goroutine that runs requests, so that requests do
// not run concurrently on the switch.
func (s *Switchlet) runCommands(ctx context.Context) {
	r := s.commands
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); r.informer.Run(ctx.Done()) }()
	defer wg.Wait()
	// The claim on the record (see keepClaim) goes with the command loop,
	// as it goes with the process when the process ends: a result still
	// pending is then judged as after a restart by whoever handles the
	// request next.
	defer r.dropClaim()
	backoff := s.cfg.MinBackoff
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	recordReady := false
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
		if !recordReady {
			recordReady = s.ensureCommandRecord(ctx)
		}
		retry := s.SyncCommand(ctx)
		if !recordReady && retry == 0 {
			retry = retryBackoff
		}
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
// runs in another boot than the one its record holds for the request (see
// reportFoundRunning), which is reported as succeeded. A request this
// process handled but whose result it gave up is finished as interrupted
// once it is long overdue (see finishStaleRunning). For a destructive request (Reboot) the switch's durable
// record of the ids it started (see executedRecord), written before the
// request runs, refuses an id it holds whatever status and the object say,
// and the switch's clock is checked against kube-apiserver's (see
// checkServerClock). For reads, at most once relies on the integrity of
// status: whoever may write switchcommands/status can reset
// status.requestID and so have a pending read run again.
//
// A request is started only within its validity (see
// switchcommand.CheckValidity); one the switch comes to later, for example
// after an outage of the switchlet, is refused as Expired. A Reboot is
// refused while a SwitchConfig transaction or its commit-confirm window is
// in flight (see holdTransactions); no generation is applied while it runs,
// and after the switch accepted it none is applied until the process ends
// or Config.RebootApplyHold passed.
//
// One switchlet serves a switch. A second switchlet process for the same
// switch that shares the record directory leaves a destructive request alone
// while the first one handles it (see executedRecord.claim); one that does
// not share it would take the first one's Running request for an
// interrupted one.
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
	now := metav1.NewTime(s.cfg.Now())
	if h := s.commands.handled; h.uid == cmd.UID && h.id == req.ID {
		s.finishStaleRunning(ctx, cmd, now)
		return 0
	}
	unclaim, claimed := s.claimCommand(cmd)
	if !claimed {
		return retryBackoff
	}
	defer s.commands.keepClaim(unclaim)
	if cmd.Status.RequestID == req.ID {
		return s.reportFoundRunning(ctx, cmd, now)
	}
	st := api.SwitchCommandStatus{RequestID: req.ID, Command: req.Command, StartTime: &now, ExecutedBy: s.Username()}
	def, verified, reason, err := s.admitCommand(ctx, cmd, now.Time)
	switch {
	case errors.Is(err, errServerTimeUnavailable), errors.Is(err, errRecordLocked):
		// Both pass: the request is tried again, and refused as Expired if
		// it is no longer valid by then.
		s.cfg.Logf("not running SwitchCommand %s yet: %v", req.ID, err)
		return retryBackoff
	case err != nil:
		finish(&st, now, api.SwitchCommandRefused, reason, err.Error(), nil)
		s.cfg.Logf("SwitchCommand %s refused: %v", req.ID, err)
		return s.finishCommand(ctx, cmd, st, false)
	}
	destructive := def.Writes != ""
	var release func()
	defer func() {
		if release != nil {
			release()
		}
	}()
	if def.Name == api.SwitchCommandReboot {
		var why string
		if release, why = s.holdTransactions(ctx); why != "" {
			finish(&st, now, api.SwitchCommandRefused, api.SwitchCommandReasonTransactionInFlight, why, nil)
			s.cfg.Logf("SwitchCommand %s refused: %s", req.ID, why)
			return s.finishCommand(ctx, cmd, st, false)
		}
	}
	// The boot ID tells a Reboot found Running after a restart of the
	// switchlet that completed from one that did not.
	if id, err := s.cfg.Commander.BootID(); err != nil {
		s.cfg.Logf("reading the switch's boot ID for SwitchCommand %s: %v", req.ID, err)
	} else {
		st.BootID = id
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
	if destructive {
		// Recorded durably before it runs: a request the switch may have
		// started is never started again, whatever status says later.
		if err := s.commands.record.Add(entryFor(req, cmd.UID, st.BootID, now.Time), verified); err != nil {
			reason, msg := api.SwitchCommandReasonRecordUnavailable, fmt.Sprintf("%v; the %s did not run", err, def.Name)
			if errors.Is(err, errAlreadyRecorded) {
				reason = api.SwitchCommandReasonAlreadyRun
				msg = alreadyRecordedMessage(s.commands.record, req, def.Name)
			}
			finish(&st, metav1.NewTime(s.cfg.Now()), api.SwitchCommandRefused, reason, msg, nil)
			s.cfg.Logf("SwitchCommand %s refused: %s", req.ID, msg)
			return s.finishCommand(ctx, cmd, st, true)
		}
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
	if def.Name == api.SwitchCommandReboot && err == nil {
		// The switch shuts down now: no generation is applied until the
		// process ends, or the hold passes if the switch did not go down.
		s.holdAfterReboot(release)
		release = nil
	}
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
	return s.finishCommand(ctx, cmd, st, true)
}

// alreadyRecordedMessage says why a destructive request that was admitted
// could not be recorded because the record holds its id by now: another
// switchlet process that shares the record recorded it in between, as one
// it started or as one it found Running without an entry.
func alreadyRecordedMessage(rec *executedRecord, req *api.SwitchCommandRequest, name api.SwitchCommandName) string {
	e, err := rec.Lookup(req.ID)
	switch {
	case err != nil:
		return fmt.Sprintf("another switchlet process for this switch recorded request %s after this one admitted it, and the record cannot be read now (%v); the %s did not run on this process. Issue a new command with a new id", req.ID, err, name)
	case e != nil && e.NeverStarted:
		return fmt.Sprintf("another switchlet process for this switch found request %s Running before this one recorded it, and recorded it as never started, so it never runs; the %s did not run. Issue a new command with a new id", req.ID, name)
	default:
		return fmt.Sprintf("another switchlet process for this switch recorded request %s as started after this one admitted it; the switch runs each id at most once, and this process did not run the %s", req.ID, name)
	}
}

// reportFoundRunning reports a request that status shows as started by
// this switch and not finished, after a restart of the switchlet: it is
// never run again.
//
// A Reboot is judged by the switch's own record, never by status, which
// others may be able to write: the record entry is written before every
// reboot, so a record without an entry for the id proves that this switch
// never started it (the switchlet stopped between the Running write and the
// record, or status was written by someone else) when the record vouches
// for the request (see executedRecord.vouches), judged at a reading of
// kube-apiserver's clock checked against the switch's (see
// checkServerClock): otherwise an earlier copy that held it may be gone, or
// the clocks do not let the switch tell, and no claim is made. Only the boot ID in the
// record tells whether the switch booted since the reboot started.
func (s *Switchlet) reportFoundRunning(ctx context.Context, cmd *api.SwitchCommand, now metav1.Time) time.Duration {
	req := cmd.Spec.Request
	if api.SwitchCommandTerminal(cmd.Status.Phase) {
		return 0
	}
	// A Running request of a SwitchCommand of another Switch object of
	// the same name was not started by this switch: it is left alone.
	if err := s.checkCommandOwner(cmd); err != nil {
		s.commands.handled.uid, s.commands.handled.id = cmd.UID, req.ID
		s.cfg.Logf("SwitchCommand %s is %s but not this switch's; not reporting it: %v", req.ID, cmd.Status.Phase, err)
		return 0
	}
	st := cmd.Status
	msg := "the switchlet restarted while the request was running; it is not run again"
	if req.Command == api.SwitchCommandReboot {
		rec := s.commands.record
		e, err := rec.Lookup(req.ID)
		switch {
		case err != nil:
			msg = fmt.Sprintf("the switchlet restarted while the reboot request was marked running, and the switch's record of executed requests could not be read (%v), so the switch cannot tell whether it started the reboot; it is not reported as completed, and the switch does not run it while it cannot read the record", err)
		case e != nil && e.NeverStarted:
			msg = "status showed the reboot request running, and the switch's record of executed requests holds it as one this switch never started: it did not run, and it is not run again on this switch while the record holds its id"
		case e != nil:
			if done, ok := s.rebootCompleted(req, e.BootID); ok {
				finish(&st, now, api.SwitchCommandSucceeded, api.SwitchCommandReasonRebooted, done, nil)
				s.cfg.Logf("SwitchCommand %s: %s", req.ID, done)
				return s.finishCommand(ctx, cmd, st, true)
			}
			msg += ". The switch runs in the boot in which the request started, or that cannot be told, so the reboot is not reported as completed"
		default:
			// No entry. That proves the switch never started it only if
			// the record would hold it: kube-apiserver's clock is read to
			// check that (see executedRecord.vouches), and checked against
			// the switch's clock like for admission, so that one Date far
			// off neither moves the estimated start of this process nor
			// passes for the time a record entry is verified at.
			server, err := s.checkServerClock(ctx, &api.SwitchCommandRequest{})
			if errors.Is(err, errServerTimeUnavailable) {
				return s.reportPending(ctx, cmd, truncate(fmt.Sprintf("status shows the reboot request running, and the switch's record of executed requests holds no entry for it; the switch could not read kube-apiserver's clock yet to check whether the record would hold it (%v), so it cannot tell yet whether it started the reboot, and tries again. It does not run the reboot while status shows it Running",
					err), commandMessageLimit))
			}
			if err != nil {
				msg = fmt.Sprintf("the switchlet restarted while the reboot request was marked running, and the switch's record of executed requests holds no entry for it, but kube-apiserver's clock could not be checked against the switch's (%v), so the switch cannot tell whether its record would hold the request, nor whether it started the reboot. It is not reported as completed, and the switch does not run it",
					err)
				break
			}
			if err := rec.vouches(req, server); err != nil {
				// An entry would be missing from a record that was lost,
				// created again or went back: no claim either way. The
				// record refuses the request anyway.
				msg = fmt.Sprintf("the switchlet restarted while the reboot request was marked running, and the switch's record of executed requests holds no entry for it but cannot vouch for it (%v): an earlier record may have been lost or replaced, so the switch cannot tell whether it started the reboot. It is not reported as completed, and the switch refuses to run it",
					err)
				break
			}
			// The final status says the id never runs; that is true only
			// once the record holds it, whatever status says later. Until
			// then status stays Running and says why, and this is retried.
			if err := s.recordNeverStarted(cmd, server); errors.Is(err, errRecordedAsStarted) {
				// Another switchlet process started it after the lookup:
				// it is judged again by its entry.
				s.cfg.Logf("SwitchCommand %s: %v since it was found Running without an entry; judging it again", req.ID, err)
				return retryBackoff
			} else if err != nil {
				return s.reportRecordPending(ctx, cmd, err)
			}
			msg = "status showed the reboot request running, but the switch's record of executed requests, which it writes before every reboot, held no entry for it: this switch never started it (the switchlet stopped before it could, or status was written by someone else). It did not run, and its id is now recorded, so it is not run again on this switch; issue a new command with a new id if the reboot is still wanted"
		}
	}
	finish(&st, now, api.SwitchCommandFailed, api.SwitchCommandReasonInterrupted, msg, nil)
	s.cfg.Logf("SwitchCommand %s: %s", req.ID, msg)
	return s.finishCommand(ctx, cmd, st, true)
}

// errRecordedAsStarted marks an id that the record holds as a Reboot a
// switchlet started, found when recording it as never started: another
// process recorded it in between (see recordNeverStarted).
var errRecordedAsStarted = errors.New("the record holds the request as started")

// recordNeverStarted records the Reboot of cmd, found Running without an
// entry in a record that vouches for it, as never started (see
// neverStartedEntry), so that it is not run later. verified is
// kube-apiserver's clock as just read: a full record may drop an entry
// only with it (see droppable).
//
// An id that is already recorded counts only if it is recorded as never
// started: an entry of a started Reboot, written by another switchlet
// process since the lookup, is errRecordedAsStarted.
func (s *Switchlet) recordNeverStarted(cmd *api.SwitchCommand, verified time.Time) error {
	err := s.commands.record.Add(neverStartedEntry(cmd.Spec.Request, cmd.UID, verified), verified)
	if !errors.Is(err, errAlreadyRecorded) {
		return err
	}
	e, lerr := s.commands.record.Lookup(cmd.Spec.Request.ID)
	switch {
	case lerr != nil:
		return lerr
	case e == nil || !e.NeverStarted:
		return fmt.Errorf("request %s: %w", cmd.Spec.Request.ID, errRecordedAsStarted)
	}
	return nil
}

// reportRecordPending keeps the Reboot of cmd Running and says in
// status.message that the switch never started it but could not record its
// id yet (cause), so that no final status claims what the record does not
// hold. The message is written only when it changes, so that the write does
// not wake the switchlet again at once.
func (s *Switchlet) reportRecordPending(ctx context.Context, cmd *api.SwitchCommand, cause error) time.Duration {
	return s.reportPending(ctx, cmd, truncate(fmt.Sprintf("status showed the reboot request running, but the switch's record of executed requests holds no entry for it, so this switch never started it; the switch could not record its id yet (%v) and tries again. It does not run the reboot while status shows it Running",
		cause), commandMessageLimit))
}

// reportPending keeps the Reboot of cmd Running with msg in status.message
// (see reportRecordPending).
func (s *Switchlet) reportPending(ctx context.Context, cmd *api.SwitchCommand, msg string) time.Duration {
	req := cmd.Spec.Request
	s.cfg.Logf("SwitchCommand %s: %s", req.ID, msg)
	if cmd.Status.Message == msg {
		return retryBackoff
	}
	st := cmd.Status
	st.Message = msg
	if err := s.patchCommandStatus(ctx, cmd.UID, func(cur *api.SwitchCommand) error {
		if cur.Status.RequestID != req.ID || api.SwitchCommandTerminal(cur.Status.Phase) {
			return fmt.Errorf("%w: status no longer shows request %s unfinished", errStatusMoved, req.ID)
		}
		return s.checkCommandOwner(cur)
	}, st); err != nil {
		s.cfg.Logf("SwitchCommand %s: writing that its id is not recorded yet: %v", req.ID, err)
	}
	return retryBackoff
}

// finishStaleRunning finishes a request this process already handled that
// status still shows Running long after it should have been reported
// (switchcommand.ReportDue): its result was given up (see
// flushPendingResult). It is reported Failed, reason Interrupted, so that
// it does not block the switch's SwitchCommand for good; it is never run
// again. The write replaces only a status that still shows this request
// unfinished.
func (s *Switchlet) finishStaleRunning(ctx context.Context, cmd *api.SwitchCommand, now metav1.Time) {
	req := cmd.Spec.Request
	st := cmd.Status
	if st.RequestID != req.ID || api.SwitchCommandTerminal(st.Phase) || st.StartTime == nil || s.checkCommandOwner(cmd) != nil {
		return
	}
	due := switchcommand.ReportDue(req, st.StartTime.Time)
	if !now.After(due) {
		return
	}
	msg := fmt.Sprintf("the switch could not write the result of this request and gave it up; as it was still not reported at %s, it is reported as interrupted. Its outcome is not known to the cluster (a Reboot may have run). It is not run again",
		due.UTC().Format(time.RFC3339))
	finish(&st, now, api.SwitchCommandFailed, api.SwitchCommandReasonInterrupted, msg, nil)
	err := s.patchCommandStatus(ctx, cmd.UID, func(cur *api.SwitchCommand) error {
		if cur.Status.RequestID != req.ID || api.SwitchCommandTerminal(cur.Status.Phase) {
			return fmt.Errorf("%w: status no longer shows request %s unfinished", errStatusMoved, req.ID)
		}
		return s.checkCommandOwner(cur)
	}, st)
	if err != nil {
		s.cfg.Logf("finishing the stale SwitchCommand %s: %v", req.ID, err)
		return
	}
	s.cfg.Logf("SwitchCommand %s: %s", req.ID, msg)
}

// admitCommand checks a new request before anything about it is written:
// the owner, the switch's record of executed requests, the allowlist, the
// validity, the write ceiling, and for a destructive request
// kube-apiserver's clock and a record that exists, did not lose history the
// request may be part of, and can take the request. It returns the refusal
// reason with an error, or errServerTimeUnavailable when the check is to be
// tried again. For a destructive request verified is kube-apiserver's clock
// as read for the check (see checkServerClock).
func (s *Switchlet) admitCommand(ctx context.Context, cmd *api.SwitchCommand, now time.Time) (def switchcommand.Definition, verified time.Time, reason string, err error) {
	req := cmd.Spec.Request
	if err := s.checkCommandOwner(cmd); err != nil {
		return switchcommand.Definition{}, time.Time{}, api.SwitchCommandReasonNotForThisSwitch, err
	}
	// The switch's record of the destructive requests it started decides,
	// not status or the object's UID: an id it holds never runs again.
	rec := s.commands.record
	ran, recordErr := rec.Lookup(req.ID)
	if ran != nil && ran.NeverStarted {
		return switchcommand.Definition{}, time.Time{}, api.SwitchCommandReasonAlreadyRun, fmt.Errorf(
			"the switch recorded request %s (%s) as one it never started (status showed it running without an entry in its record) and does not run it later; it did not run. Issue a new command with a new id",
			req.ID, ran.Command)
	}
	if ran != nil {
		return switchcommand.Definition{}, time.Time{}, api.SwitchCommandReasonAlreadyRun, fmt.Errorf(
			"the switch already started request %s (%s) at %s (on its clock) and runs each id at most once; it did not run again. Issue a new command with a new id",
			req.ID, ran.Command, ran.StartedAt.UTC().Format(time.RFC3339))
	}
	// A record that does not exist or went back is set up again below,
	// with kube-apiserver's clock (see executedRecord.admits).
	rebuild := errors.Is(recordErr, errRecordMissing) || errors.Is(recordErr, errRecordBehind)
	def, err = switchcommand.Validate(req)
	if err == nil {
		err = switchcommand.CheckValidity(req, now)
	}
	if err == nil {
		err = s.cfg.Commander.Permits(def)
	}
	if err != nil {
		return def, time.Time{}, refusalReason(err), err
	}
	if def.Writes == "" {
		if recordErr != nil && !rebuild {
			s.cfg.Logf("SwitchCommand %s: %v", req.ID, recordErr)
		}
		return def, time.Time{}, "", nil
	}
	if recordErr != nil && !rebuild {
		// Fail closed: without the record, the switch cannot tell whether
		// it already ran this id.
		return def, time.Time{}, api.SwitchCommandReasonRecordUnavailable, fmt.Errorf("%w; the %s did not run, since the switch cannot tell whether it already ran this id", recordErr, def.Name)
	}
	// The switch's clock alone decides validity otherwise: one that is
	// behind would start a request that really expired. kube-apiserver's
	// clock is also the only one the record trusts.
	server, err := s.checkServerClock(ctx, req)
	if err != nil {
		return def, time.Time{}, refusalReason(err), err
	}
	if since, serr := rec.Since(); rebuild || (serr == nil && since.IsZero()) {
		// The record is created or rebased below: its since is the latest
		// of recordClockReadings more readings, as at startup (see
		// ensureCommandRecord), so that one replica whose clock lags does
		// not set it early.
		latest, err := s.recordClock(ctx)
		if err != nil {
			return def, time.Time{}, refusalReason(err), err
		}
		if latest.After(server) {
			server = latest
		}
	}
	changed, err := rec.admits(req, server)
	if changed != "" {
		s.cfg.Logf("SwitchCommand: WARNING: record of executed requests %s: %s (%s, kube-apiserver's clock), while a %s was pending; every Reboot issued before %s is refused",
			rec.path(), changed, server.UTC().Format(time.RFC3339), def.Name, server.Add(freshRecordMargin).UTC().Format(time.RFC3339))
	}
	if err != nil {
		return def, time.Time{}, api.SwitchCommandReasonRecordUnavailable, fmt.Errorf("%w; the %s did not run", err, def.Name)
	}
	return def, server, "", nil
}

// errServerTimeUnavailable marks a failure to read kube-apiserver's clock
// that may pass: the request is tried again later.
var errServerTimeUnavailable = errors.New("kube-apiserver's clock could not be read")

// checkServerClock reads kube-apiserver's clock (see serverClock) and checks
// the request against it (see switchcommand.CheckServerClock). It returns
// kube-apiserver's clock as read: a lower bound of its time at any later
// moment.
func (s *Switchlet) checkServerClock(ctx context.Context, req *api.SwitchCommandRequest) (time.Time, error) {
	before := s.cfg.Now()
	server, rtt, err := s.serverClock(ctx)
	if err != nil {
		return time.Time{}, err
	}
	if err := switchcommand.CheckServerClock(req, before.Add(rtt/2), server, rtt/2+time.Second); err != nil {
		return time.Time{}, err
	}
	return server, nil
}

// serverClock reads kube-apiserver's clock from the Date header of a read of
// the switch's SwitchCommand. Only checkServerClock calls it: a reading
// that is not checked against the switch's clock must not reach the record
// (its since, the estimated start of this process, eviction) nor a claim in
// status. It reads over the switchlet's own connection (the switch's client
// certificate, kube-apiserver's pinned CA). Nobody who may only write the
// SwitchCommand can set that header. rtt is the round trip
// on the switch's clock. A response without a usable Date header is
// switchcommand.ErrClockMismatch; a failed read is errServerTimeUnavailable.
func (s *Switchlet) serverClock(ctx context.Context) (server time.Time, rtt time.Duration, err error) {
	ctx, cancel := context.WithTimeout(ctx, s.cfg.RequestTimeout)
	defer cancel()
	u := s.clients.switchConfigs.Get().Namespace(s.cfg.Namespace).Resource("switchcommands").Name(s.cfg.Name).URL()
	hreq, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return time.Time{}, 0, err
	}
	hreq.Header.Set("Accept", "application/json")
	hreq.Header.Set("User-Agent", "sonic-switchlet")
	before := s.cfg.Now()
	resp, err := (&http.Client{Transport: s.clients.transport}).Do(hreq)
	after := s.cfg.Now()
	if err != nil {
		return time.Time{}, 0, fmt.Errorf("%w: %v", errServerTimeUnavailable, err)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxStatusBody))
	_ = resp.Body.Close()
	// A switch without a SwitchCommand yet still learns the clock.
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNotFound {
		return time.Time{}, 0, fmt.Errorf("%w: kube-apiserver answered %s", errServerTimeUnavailable, resp.Status)
	}
	server, err = http.ParseTime(resp.Header.Get("Date"))
	if err != nil {
		return time.Time{}, 0, fmt.Errorf("%w: kube-apiserver's response carries no usable Date header (%q), so the switch cannot check its clock; the request did not run",
			switchcommand.ErrClockMismatch, resp.Header.Get("Date"))
	}
	return server, max(after.Sub(before), 0), nil
}

// rebootCompleted reports whether a Reboot found Running after a restart of
// the switchlet completed: the switch runs in another boot than started,
// the boot ID the switch recorded in its record of executed requests before
// the reboot was asked for. The kernel's boot ID does not follow steps of
// the wall clock, unlike a boot time. It cannot tell a boot the request
// caused from another one after it, so the message says what was observed.
func (s *Switchlet) rebootCompleted(req *api.SwitchCommandRequest, started string) (string, bool) {
	if req.Command != api.SwitchCommandReboot || started == "" {
		return "", false
	}
	boot, err := s.cfg.Commander.BootID()
	if err != nil {
		s.cfg.Logf("reading the switch's boot ID for SwitchCommand %s: %v", req.ID, err)
		return "", false
	}
	if boot == "" || boot == started {
		return "", false
	}
	return fmt.Sprintf("the switch runs in boot %s, not in boot %s in which the reboot request started; the switchlet restarted before it could report the result, and the request was not run again",
		boot, started), true
}

// holdAfterReboot keeps release, the hold on applying generations, until
// Config.RebootApplyHold passed: the switch shuts down after it accepted a
// Reboot, and a generation applied meanwhile would be cut off by it.
func (s *Switchlet) holdAfterReboot(release func()) {
	if release == nil {
		return
	}
	until := s.cfg.Now().Add(s.cfg.RebootApplyHold)
	s.mu.Lock()
	s.rebootHeldUntil = until
	s.mu.Unlock()
	time.AfterFunc(s.cfg.RebootApplyHold, func() {
		s.mu.Lock()
		s.rebootHeldUntil = time.Time{}
		s.mu.Unlock()
		s.cfg.Logf("the switch is still up %s after it accepted a reboot; applying generations again", s.cfg.RebootApplyHold)
		release()
	})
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
	s.mu.Lock()
	held := s.rebootHeldUntil
	s.mu.Unlock()
	if !held.IsZero() {
		return nil, fmt.Sprintf("the switch accepted a reboot and is shutting down (held until %s); the reboot did not run again", held.UTC().Format(time.RFC3339))
	}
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
	case errors.Is(err, switchcommand.ErrExpired):
		return api.SwitchCommandReasonExpired
	case errors.Is(err, switchcommand.ErrNotYetValid):
		return api.SwitchCommandReasonNotYetValid
	case errors.Is(err, switchcommand.ErrClockMismatch):
		return api.SwitchCommandReasonClockMismatch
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
func (s *Switchlet) finishCommand(ctx context.Context, cmd *api.SwitchCommand, st api.SwitchCommandStatus, started bool) time.Duration {
	s.commands.handled.uid, s.commands.handled.id = cmd.UID, st.RequestID
	s.commands.mu.Lock()
	s.commands.pending = &pendingResult{uid: cmd.UID, status: st, started: started}
	s.commands.mu.Unlock()
	retry, _ := s.flushPendingResult(ctx)
	return retry
}

// flushPendingResult writes a kept result. done is false while it could not
// be written; later requests wait for it.
//
// A result kube-apiserver refuses for good (too large for etcd, invalid,
// forbidden), or answers with an error resultWriteAttempts times, would hold
// up every later request: its output is dropped then, with a message that
// says so, and if even that cannot be written, the result is given up. The
// status then still shows the request as Running, and a restarted switchlet
// reports it as interrupted. The request is never run again either way.
// Errors that did not come from kube-apiserver, such as an unreachable
// server, are retried without a bound: no request can be read then either.
func (s *Switchlet) flushPendingResult(ctx context.Context) (time.Duration, bool) {
	s.commands.mu.Lock()
	p := s.commands.pending
	s.commands.mu.Unlock()
	if p == nil {
		return 0, true
	}
	for {
		// Only this goroutine starts requests, so no later request can have
		// started; the result is written onto the object it was run for,
		// and a started request's result only over a status of that
		// request (see resultFits). The request may have been removed from spec meanwhile (kubectl
		// sonic cancel --abandon): its result still names its own id.
		err := s.patchCommandStatus(ctx, p.uid, func(cur *api.SwitchCommand) error {
			return resultFits(cur, p)
		}, p.status)
		if err == nil || errors.Is(err, errCommandGone) || errors.Is(err, errStatusMoved) {
			if err != nil {
				s.cfg.Logf("dropping the result of SwitchCommand %s: %v", p.status.RequestID, err)
			}
			break
		}
		s.cfg.Logf("writing the result of SwitchCommand %s: %v", p.status.RequestID, err)
		if !refusedByServer(err) {
			return retryBackoff, false
		}
		p.attempts++
		if !permanentWriteError(err) && p.attempts < resultWriteAttempts {
			return retryBackoff, false
		}
		if p.reduced {
			s.cfg.Logf("giving up the result of SwitchCommand %s; it is not run again", p.status.RequestID)
			break
		}
		p.status = withoutOutput(p.status, err)
		p.reduced, p.attempts = true, 0
	}
	s.commands.mu.Lock()
	if s.commands.pending == p {
		s.commands.pending = nil
	}
	var release func()
	if s.commands.pending == nil {
		release, s.commands.release = s.commands.release, nil
	}
	s.commands.mu.Unlock()
	if release != nil {
		release()
	}
	return 0, true
}

// claimCommand takes the claim on the record (see executedRecord.claim) for
// the destructive request of cmd that is not finished: another process that
// shares the record may be handling it, and holds the claim until its result
// is written; this process holds it likewise (see keepClaim). claimed is
// false while another process holds it: the request and its status are left
// alone and tried again. Without a destructive request, or when the claim
// cannot be taken for another reason (the record's own checks then fail
// closed), release does nothing.
func (s *Switchlet) claimCommand(cmd *api.SwitchCommand) (release func(), claimed bool) {
	req := cmd.Spec.Request
	def, ok := switchcommand.Lookup(req.Command)
	if !ok || def.Writes == "" || cmd.Status.RequestID == req.ID && api.SwitchCommandTerminal(cmd.Status.Phase) {
		return func() {}, true
	}
	release, err := s.commands.record.claim()
	switch {
	case errors.Is(err, errClaimed):
		s.cfg.Logf("SwitchCommand %s: not handling it now: %v; trying again", req.ID, err)
		return nil, false
	case err != nil:
		s.cfg.Logf("SwitchCommand %s: %v", req.ID, err)
		return func() {}, true
	}
	return release, true
}

// dropClaim releases a claim keepClaim kept for a pending result.
func (r *commandRunner) dropClaim() {
	r.mu.Lock()
	release := r.release
	r.release = nil
	r.mu.Unlock()
	if release != nil {
		release()
	}
}

// keepClaim releases the claim on the record once the request it was taken
// for is finished: at once, or, while its result is pending, when that is
// written or given up (see flushPendingResult).
func (r *commandRunner) keepClaim(release func()) {
	r.mu.Lock()
	pending := r.pending != nil
	if pending {
		r.release = release
	}
	r.mu.Unlock()
	if !pending {
		release()
	}
}

// resultFits checks that p may replace cur's status: the result of a
// started request replaces only the status of that request. If status
// describes another request now (someone wrote it in between), the result
// is dropped rather than written over it. A refusal is written whatever
// status describes: the request never ran.
func resultFits(cur *api.SwitchCommand, p *pendingResult) error {
	if id := p.status.RequestID; p.started && cur.Status.RequestID != id {
		return fmt.Errorf("%w: it now describes request %q, not %s, which this result is of", errStatusMoved, cur.Status.RequestID, id)
	}
	return nil
}

// errCommandGone is returned by a status write for a SwitchCommand that was
// deleted, or deleted and created again: the write is dropped.
var errCommandGone = errors.New("the SwitchCommand was deleted or replaced")

// errStatusMoved is returned by a status write whose status no longer
// describes the request it is of: someone wrote another request's status in
// between. The write is dropped.
var errStatusMoved = errors.New("the SwitchCommand's status no longer describes this request")

// bootIDPattern is the CRD's pattern of status.bootID.
var bootIDPattern = regexp.MustCompile(`^[A-Za-z0-9-]{0,64}$`)

// fitCommandStatus fits the strings of st into the CRD's bounds, so that a
// result is never refused for a field the switch reports: a message is cut
// with a marker, a boot ID the CRD would not accept is dropped (a Reboot
// found Running after a restart is then reported as interrupted), and the
// identity is cut with a marker.
func fitCommandStatus(st api.SwitchCommandStatus) api.SwitchCommandStatus {
	st.Message = truncate(strings.ToValidUTF8(st.Message, "?"), commandMessageLimit)
	if !bootIDPattern.MatchString(st.BootID) {
		st.BootID = ""
	}
	st.ExecutedBy = truncate(strings.Map(func(r rune) rune {
		if r < '!' || r > '~' {
			return '?'
		}
		return r
	}, st.ExecutedBy), maxExecutedBy)
	return st
}

// maxExecutedBy is the CRD's bound of status.executedBy.
const maxExecutedBy = 320

// errStatusTooLarge is returned by patchCommandStatus for a status that
// would make the object larger than maxStatusBody.
var errStatusTooLarge = errors.New("the encoded SwitchCommand with this result is larger than the switchlet writes")

// refusedByServer reports whether kube-apiserver answered err, or the
// switchlet refused the write itself.
func refusedByServer(err error) bool {
	var status apierrors.APIStatus
	return errors.Is(err, errStatusTooLarge) || errors.As(err, &status)
}

// permanentWriteError reports whether writing the same status again cannot
// succeed.
func permanentWriteError(err error) bool {
	return errors.Is(err, errStatusTooLarge) || apierrors.IsInvalid(err) || apierrors.IsBadRequest(err) || apierrors.IsForbidden(err) ||
		apierrors.IsRequestEntityTooLargeError(err) || apierrors.IsMethodNotSupported(err) || apierrors.IsNotAcceptable(err) ||
		apierrors.IsUnsupportedMediaType(err) || strings.Contains(err.Error(), "request is too large")
}

// withoutOutput returns st without its output, and says why in its message.
func withoutOutput(st api.SwitchCommandStatus, cause error) api.SwitchCommandStatus {
	note := fmt.Sprintf("the output (%d bytes) was dropped: the switch could not write it to status (%s)", st.OutputBytes, truncate(cause.Error(), 512))
	if st.Message != "" {
		note = st.Message + "; " + note
	}
	st.Message = truncate(note, commandMessageLimit)
	st.Output, st.OutputTruncated = "", st.OutputBytes > 0
	return st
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
			return fmt.Errorf("%w: SwitchCommand %s/%s with UID %s no longer exists", errCommandGone, s.cfg.Namespace, s.cfg.Name, uid)
		}
		if err != nil {
			s.refused(err)
			return err
		}
		if cur.UID != uid {
			return fmt.Errorf("%w: SwitchCommand %s/%s now has UID %s, not %s", errCommandGone, s.cfg.Namespace, s.cfg.Name, cur.UID, uid)
		}
		if err := check(cur); err != nil {
			return err
		}
		cur.Status = fitCommandStatus(st)
		cur.APIVersion, cur.Kind = api.GroupVersion.String(), "SwitchCommand"
		body, err := json.Marshal(cur)
		if err != nil {
			return err
		}
		if len(body) > maxStatusBody {
			return fmt.Errorf("%w (%d bytes encoded, at most %d)", errStatusTooLarge, len(body), maxStatusBody)
		}
		// An update of the status subresource carries the resourceVersion
		// read above; kube-apiserver refuses it if the object changed.
		err = k.switchConfigs.Put().Namespace(s.cfg.Namespace).Resource("switchcommands").Name(s.cfg.Name).SubResource("status").Body(body).Do(ctx).Error()
		if err != nil {
			s.refused(err)
		}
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
	rep, b, err := rep.Fit(limit)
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
