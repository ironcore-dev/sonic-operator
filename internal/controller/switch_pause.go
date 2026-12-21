// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"reflect"
	"time"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	switchutil "github.com/kubermatic-labs/sonic-operator/internal/switch_util"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// A per-switch pause (Switch spec.paused) holds every new write the manager
// would make to the switch. Two layers enforce it:
//
//   - Every agent connection the manager opens carries a gate
//     (switchutil.StartsChange) that refuses each call that can start a
//     change on a paused switch before it leaves the manager. Only reads
//     and the confirmations of a transaction the switch already applied
//     (ApplySwitchConfig with confirm_only, HostService.Confirm,
//     ArtifactService.Confirm) pass.
//   - Each writer checks the pause itself, without the cache, right before
//     its write, so that the hold is reported with reason SwitchPaused and
//     a message naming the field to clear, and deletions keep their
//     finalizers.
const (
	reasonSwitchPaused = api.SwitchReasonPaused
	// switchPausedRetry is how often a held write checks the pause again.
	// A change of spec.paused also triggers the Switch's reconcilers that
	// watch it.
	switchPausedRetry = 30 * time.Second
)

// switchPaused returns the message of a refusal caused by the switch's
// pause, and whether err is one.
func switchPaused(err error) (string, bool) {
	var paused *switchutil.PausedError
	if !errors.As(err, &paused) {
		return "", false
	}
	return truncateMessage(paused.Message), true
}

// pausedNow reads the Switch name without the cache and returns its pause
// refusal (a *switchutil.PausedError), nil when it is not paused, or the
// read error: a writer that cannot tell writes nothing.
func pausedNow(ctx context.Context, reader client.Reader, name string) error {
	return switchutil.PausedNow(ctx, reader, name)
}

// sameSwitchSpecIgnoringPause reports whether a and b have the same spec
// apart from spec.paused and spec.pauseReason. The freshness checks before
// a confirmation use it: pausing a switch must not stop the confirmation of
// a transaction it already applied.
func sameSwitchSpecIgnoringPause(a, b *api.Switch) bool {
	x, y := a.Spec.DeepCopy(), b.Spec.DeepCopy()
	x.Paused, x.PauseReason = false, ""
	y.Paused, y.PauseReason = false, ""
	return reflect.DeepEqual(x, y)
}

// setPausedCondition reports spec.paused in the Switch's Paused condition.
// A Switch that was never paused gets no condition.
func setPausedCondition(s *api.Switch) {
	if !s.Spec.Paused {
		if meta.FindStatusCondition(s.Status.Conditions, api.SwitchConditionPaused) != nil {
			meta.SetStatusCondition(&s.Status.Conditions, metav1.Condition{
				Type: api.SwitchConditionPaused, Status: metav1.ConditionFalse, Reason: api.SwitchReasonNotPaused, ObservedGeneration: s.Generation,
				Message: "spec.paused is not set: the manager writes to the switch",
			})
		}
		return
	}
	message := switchutil.PauseMessage(s)
	if switchutil.DeliveredBySwitchlet(s) {
		message += ". The switch is delivered by its switchlet: the compiler writes no new SwitchConfig generation for it, but a generation written before the pause, " +
			"and SwitchCommand requests such as Reboot, are executed by the switch itself and are not held by the manager"
	}
	meta.SetStatusCondition(&s.Status.Conditions, metav1.Condition{
		Type: api.SwitchConditionPaused, Status: metav1.ConditionTrue, Reason: api.SwitchReasonPaused, ObservedGeneration: s.Generation,
		Message: truncateMessage(message),
	})
}
