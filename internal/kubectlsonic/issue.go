// SPDX-License-Identifier: Apache-2.0

// Package kubectlsonic is the kubectl sonic plugin: fleet and per-switch
// status, the diff of desired against running configuration, and one-off
// commands. It reads Switches, SwitchConfigs and SwitchCommands, and the
// only object it ever writes is a switch's SwitchCommand: every command goes
// through kube-apiserver, so RBAC decides who may run it and the audit log
// records who did. It never connects to a switch.
package kubectlsonic

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/switchcommand"
)

// LabelSwitch on a SwitchCommand names its switch, like on the switch's other
// objects in sonic-switches.
const LabelSwitch = "sonic.k8c.io/switch"

// NewRequestID returns a new request id: the time and a random suffix.
func NewRequestID(now time.Time) string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return fmt.Sprintf("%s-%s", now.UTC().Format("20060102t150405"), hex.EncodeToString(b))
}

// ErrPending is returned when the switch has not finished the previous
// request.
var ErrPending = errors.New("the previous request has not finished")

// WithValidity sets the request's issuedAt to now and notAfter to validity
// later, both in whole seconds as kube-apiserver keeps them: the switch
// starts the request only until notAfter.
func WithValidity(req api.SwitchCommandRequest, now time.Time, validity time.Duration) api.SwitchCommandRequest {
	issued := now.Truncate(time.Second)
	req.IssuedAt = ptr(metav1.NewTime(issued))
	req.NotAfter = ptr(metav1.NewTime(issued.Add(validity.Truncate(time.Second))))
	return req
}

// Issue writes req as the pending request of the switch's SwitchCommand,
// creating the SwitchCommand with a controller owner reference to the
// Switch if it does not exist. A request without a validity gets
// switchcommand.DefaultValidity from now. It refuses a request the
// allowlist does not accept and a request while the previous one has not
// finished. It writes nothing else.
func Issue(ctx context.Context, c client.Client, namespace, switchName string, req api.SwitchCommandRequest) (*api.SwitchCommand, error) {
	if req.IssuedAt == nil && req.NotAfter == nil {
		req = WithValidity(req, time.Now(), switchcommand.DefaultValidity)
	}
	if _, err := switchcommand.Validate(&req); err != nil {
		return nil, err
	}
	sw := &api.Switch{}
	if err := c.Get(ctx, client.ObjectKey{Name: switchName}, sw); err != nil {
		return nil, fmt.Errorf("read Switch %s: %w", switchName, err)
	}
	var cmd *api.SwitchCommand
	// A conflict is the switch writing status in between: read again and
	// check again.
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var err error
		cmd, err = issue(ctx, c, namespace, sw, req)
		return err
	})
	return cmd, err
}

func issue(ctx context.Context, c client.Client, namespace string, sw *api.Switch, req api.SwitchCommandRequest) (*api.SwitchCommand, error) {
	switchName := sw.Name
	owner := metav1.OwnerReference{APIVersion: api.GroupVersion.String(), Kind: "Switch", Name: sw.Name, UID: sw.UID, Controller: ptr(true)}
	cmd := &api.SwitchCommand{}
	err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: switchName}, cmd)
	if apierrors.IsNotFound(err) {
		cmd = &api.SwitchCommand{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: namespace, Name: switchName,
				Labels:          map[string]string{LabelSwitch: switchName},
				OwnerReferences: []metav1.OwnerReference{owner},
			},
			Spec: api.SwitchCommandSpec{Request: &req},
		}
		if err := c.Create(ctx, cmd); err != nil {
			if apierrors.IsAlreadyExists(err) {
				// Created by someone else in between: check it like an
				// existing one.
				return nil, apierrors.NewConflict(api.GroupVersion.WithResource("switchcommands").GroupResource(), switchName, err)
			}
			return nil, fmt.Errorf("create SwitchCommand %s/%s: %w", namespace, switchName, err)
		}
		return cmd, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read SwitchCommand %s/%s: %w", namespace, switchName, err)
	}
	if ref := metav1.GetControllerOf(cmd); ref == nil || ref.UID != sw.UID {
		return nil, fmt.Errorf("SwitchCommand %s/%s is not controlled by the current Switch %s (UID %s); the switch does not serve it. Delete it, and it is created again on the next command", namespace, switchName, switchName, sw.UID)
	}
	if p := cmd.Spec.Request; p != nil && !finished(cmd, p.ID) {
		return nil, fmt.Errorf("%w: request %s (%s) on %s is %s; %s", ErrPending, p.ID, p.Command, switchName, phaseOf(cmd, p.ID), pendingHint(cmd, switchName, time.Now()))
	}
	cmd.Spec.Request = &req
	// The update carries the resourceVersion that was read, so a request
	// another user wrote in between is never overwritten.
	if err := c.Update(ctx, cmd); err != nil {
		if apierrors.IsConflict(err) {
			return nil, err
		}
		return nil, fmt.Errorf("write SwitchCommand %s/%s: %w", namespace, switchName, err)
	}
	return cmd, nil
}

// pendingHint says what can be done about the unfinished request of cmd:
// remove it if the switch has not started it, or wait for a started one,
// and abandon it once it is overdue (see Abandon).
//
// A request status does not show is not claimed to have never run: the
// switch may have started it and its result been dropped because someone
// wrote the status of another request in between.
func pendingHint(cmd *api.SwitchCommand, switchName string, now time.Time) string {
	p := cmd.Spec.Request
	if cmd.Status.RequestID != p.ID {
		hint := fmt.Sprintf("the switch has not reported starting it: kubectl sonic cancel %s removes it, and the switch does not start it after that", switchName)
		if p.NotAfter != nil {
			hint += fmt.Sprintf(", or wait until %s, after which the switch refuses it as Expired", p.NotAfter.UTC().Format(time.RFC3339))
		}
		return hint
	}
	return fmt.Sprintf("the switch started it: wait for its result (kubectl sonic result %s). %s", switchName, abandonHint(cmd, switchName, now))
}

// abandonHint says when kubectl sonic cancel --abandon removes the started
// request of cmd. now is only for the wording.
func abandonHint(cmd *api.SwitchCommand, switchName string, now time.Time) string {
	what := fmt.Sprintf("kubectl sonic cancel %s --abandon deletes it from the SwitchCommand without stopping it", switchName)
	due, ok := abandonDue(cmd)
	switch {
	case !ok:
		return fmt.Sprintf("kube-apiserver recorded no time for the status write that started it, so kubectl sonic cancel %s --abandon cannot tell when it is overdue and refuses it", switchName)
	case now.Before(due):
		return fmt.Sprintf("If the switch has not reported it by %s (kube-apiserver's clock), %s", due.UTC().Format(time.RFC3339), what)
	}
	return fmt.Sprintf("The switch should have reported it by %s (kube-apiserver's clock): %s", due.UTC().Format(time.RFC3339), what)
}

// abandonDue is when the started request of cmd may be abandoned: when its
// switch should have reported it (switchcommand.ReportDue), counted from
// statusWrittenAt, a time kube-apiserver set. status.startTime is the
// switch's clock, which may be hours off (often right after a boot), and is
// never used for it. ok is false when kube-apiserver recorded no time.
func abandonDue(cmd *api.SwitchCommand) (time.Time, bool) {
	written, ok := statusWrittenAt(cmd)
	if !ok {
		return time.Time{}, false
	}
	return switchcommand.ReportDue(cmd.Spec.Request, written), true
}

// statusWrittenAt is the latest time kube-apiserver recorded for a write of
// cmd's status, on its own clock: the latest time of the managedFields
// entries of the status subresource. It is no earlier than the write that
// started the request status shows, so an abandon is never early. ok is
// false without such an entry. It is advisory like the whole check:
// whoever may update the SwitchCommand can rewrite managedFields, and can
// remove spec.request anyway.
func statusWrittenAt(cmd *api.SwitchCommand) (time.Time, bool) {
	var latest time.Time
	for _, f := range cmd.ManagedFields {
		if f.Subresource == "status" && f.Time != nil && f.Time.After(latest) {
			latest = f.Time.Time
		}
	}
	return latest, !latest.IsZero()
}

// Cancellation is what Cancel found and did.
type Cancellation struct {
	// ID is the request in spec.request; empty when there was none.
	ID string
	// Command is its command.
	Command api.SwitchCommandName
	// Removed is set when Cancel removed it.
	Removed bool
	// Abandoned is set when Abandon removed a request the switch started
	// and has not finished.
	Abandoned bool
	// Phase is the request's phase as the switch reported it; empty when
	// the switch had not started it.
	Phase api.SwitchCommandPhase
	// StartTime is when the switch started it, if it did, on the switch's
	// clock.
	StartTime *metav1.Time
	// StartedAt is, for an abandoned request, the latest time
	// kube-apiserver recorded for a write of status (see statusWrittenAt):
	// the switch started the request by then.
	StartedAt *time.Time
	// hint says what can be done about a request that was not removed.
	hint string
}

// ErrAlreadyRunning is returned by Cancel for a request the switch already
// started and has not finished: it cannot be cancelled and runs to its end.
var ErrAlreadyRunning = errors.New("the switch already started the request; it cannot be cancelled and runs to its end")

// ErrNotOverdue is returned by Abandon for a started request that its
// switch may still report.
var ErrNotOverdue = errors.New("the switch may still report the request")

// AnnotationAbandoned on a SwitchCommand records the last request that
// kubectl sonic cancel --abandon removed while the switch had started it and
// not reported it. The API audit log records who did. The switch ignores it.
const AnnotationAbandoned = "sonic.k8c.io/abandoned-request"

// Cancel removes the pending request if the switch has not started it, so
// that it never runs, or if the switch has finished it. A request the switch
// is running is left in place, and Cancel returns ErrAlreadyRunning: removing
// it would not stop it. The update carries the resourceVersion that was
// read, so a request the switch starts in between is never reported as
// cancelled.
func Cancel(ctx context.Context, c client.Client, namespace, switchName string) (Cancellation, error) {
	return cancel(ctx, c, namespace, switchName, time.Time{}, false)
}

// Abandon is Cancel that also removes a request the switch started and has
// not reported by switchcommand.ReportDue counted from the time
// kube-apiserver recorded for the status write that started it (see
// abandonDue): for a switch that does not come back after a Reboot, a
// result the switch gave up, a Switch that is gone, or a switch that does
// not serve the SwitchCommand. now must be kube-apiserver's clock. It does
// not stop the request: the switch may still be running it, or may have run
// it. It records the request in the annotation AnnotationAbandoned, in the
// same update, which carries the resourceVersion that was read. A request
// that is not overdue yet, or for which kube-apiserver recorded no time, is
// left in place, and Abandon returns ErrNotOverdue.
//
// The check is advisory: whoever may update the SwitchCommand can remove
// spec.request without it. At most once per id still holds: the switch's
// record refuses the id of a Reboot it started, kube-apiserver refuses a new
// request with the id status reports. A new command gets a new id, and a
// new Reboot reboots the switch again once it is back.
func Abandon(ctx context.Context, c client.Client, namespace, switchName string, now time.Time) (Cancellation, error) {
	return cancel(ctx, c, namespace, switchName, now, true)
}

func cancel(ctx context.Context, c client.Client, namespace, switchName string, now time.Time, abandon bool) (Cancellation, error) {
	var res Cancellation
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		res = Cancellation{}
		cmd := &api.SwitchCommand{}
		if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: switchName}, cmd); err != nil {
			return err
		}
		if cmd.Spec.Request == nil {
			return nil
		}
		res.ID, res.Command = cmd.Spec.Request.ID, cmd.Spec.Request.Command
		if cmd.Status.RequestID == res.ID {
			res.Phase, res.StartTime = cmd.Status.Phase, cmd.Status.StartTime
			if !api.SwitchCommandTerminal(cmd.Status.Phase) {
				if !abandon {
					res.hint = abandonHint(cmd, switchName, time.Now())
					return nil
				}
				due, ok := abandonDue(cmd)
				switch {
				case !ok:
					res.hint = "kube-apiserver recorded no time for the status write that started it, so the plugin cannot tell when it is overdue"
					return nil
				case !now.After(due):
					res.hint = fmt.Sprintf("it can be abandoned after %s (kube-apiserver's clock, now %s), when the switch should have reported it",
						due.UTC().Format(time.RFC3339), now.UTC().Format(time.RFC3339))
					return nil
				}
				written, _ := statusWrittenAt(cmd)
				res.StartedAt = &written
				if cmd.Annotations == nil {
					cmd.Annotations = map[string]string{}
				}
				cmd.Annotations[AnnotationAbandoned] = abandonRecord(cmd, now)
				res.Abandoned = true
			}
		}
		cmd.Spec.Request = nil
		if err := c.Update(ctx, cmd); err != nil {
			return err
		}
		res.Removed = true
		return nil
	})
	if err != nil {
		return res, err
	}
	if res.ID != "" && !res.Removed {
		if abandon {
			return res, fmt.Errorf("%w: request %s (%s) on %s is %s; %s", ErrNotOverdue, res.ID, res.Command, switchName, dash(string(res.Phase)), res.hint)
		}
		return res, fmt.Errorf("%w: request %s on %s is %s. %s", ErrAlreadyRunning, res.ID, switchName, dash(string(res.Phase)), res.hint)
	}
	return res, nil
}

// abandonRecord is the value of AnnotationAbandoned for the started request
// of cmd, abandoned at now.
func abandonRecord(cmd *api.SwitchCommand, now time.Time) string {
	started := "-"
	if t := cmd.Status.StartTime; t != nil {
		started = t.UTC().Format(time.RFC3339)
	}
	return fmt.Sprintf("%s %s %s since %s, abandoned at %s", cmd.Spec.Request.ID, cmd.Spec.Request.Command, dash(string(cmd.Status.Phase)), started, now.UTC().Format(time.RFC3339))
}

// abandonedID is the id of the request AnnotationAbandoned names, or "".
func abandonedID(cmd *api.SwitchCommand) string {
	id, _, _ := strings.Cut(cmd.Annotations[AnnotationAbandoned], " ")
	return id
}

// Withdrawal is what Withdraw did with a request.
type Withdrawal int

const (
	// Withdrawn: the request was removed before the switch started it; it
	// never runs.
	Withdrawn Withdrawal = iota
	// AlreadyStarted: the switch had started or finished the request; it
	// runs to its end.
	AlreadyStarted
	// Gone: the SwitchCommand holds another request, or none.
	Gone
)

// Withdraw removes request id if the switch has not started it yet, and
// leaves the SwitchCommand alone otherwise. The update carries the
// resourceVersion that was read, so it never removes a request the switch
// started in between, nor another request.
func Withdraw(ctx context.Context, c client.Client, namespace, switchName, id string) (Withdrawal, error) {
	var w Withdrawal
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		cmd := &api.SwitchCommand{}
		if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: switchName}, cmd); err != nil {
			if apierrors.IsNotFound(err) {
				w = Gone
				return nil
			}
			return err
		}
		switch {
		case cmd.Spec.Request == nil || cmd.Spec.Request.ID != id:
			w = Gone
			return nil
		case cmd.Status.RequestID == id:
			w = AlreadyStarted
			return nil
		}
		cmd.Spec.Request = nil
		w = Withdrawn
		return c.Update(ctx, cmd)
	})
	return w, err
}

func finished(cmd *api.SwitchCommand, id string) bool {
	return cmd.Status.RequestID == id && api.SwitchCommandTerminal(cmd.Status.Phase)
}

func phaseOf(cmd *api.SwitchCommand, id string) string {
	if cmd.Status.RequestID != id || cmd.Status.Phase == "" {
		return "not reported as started by the switch"
	}
	return string(cmd.Status.Phase)
}

// ErrWaitTimeout is returned when the switch did not finish a request in time.
var ErrWaitTimeout = errors.New("the switch did not report the request in time")

// Wait polls the SwitchCommand until its status reports request id as
// finished, and returns that status.
func Wait(ctx context.Context, c client.Client, namespace, switchName, id string, timeout, interval time.Duration) (*api.SwitchCommandStatus, error) {
	var last *api.SwitchCommand
	err := wait.PollUntilContextTimeout(ctx, interval, timeout, true, func(ctx context.Context) (bool, error) {
		cmd := &api.SwitchCommand{}
		if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: switchName}, cmd); err != nil {
			return false, err
		}
		last = cmd
		return finished(cmd, id), nil
	})
	if err != nil {
		if wait.Interrupted(err) {
			state := "not started by the switch"
			if last != nil {
				state = phaseOf(last, id)
			}
			return nil, fmt.Errorf("%w: request %s on %s is %s after %s; is the switchlet running with --switchlet-commands?", ErrWaitTimeout, id, switchName, state, timeout)
		}
		return nil, err
	}
	return &last.Status, nil
}

func ptr[T any](v T) *T { return &v }
