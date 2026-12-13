// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// A switchlet watches its SwitchConfig: writing it is the delivery, and the
// switchlet reports attemptedGeneration only when it confirms or reports a
// result. On a manager that also delivers by push (--deliver-switchconfig),
// a switchlet switch whose released revision is superseded mid-apply still
// applies it: it stays in its batch, and the rollout neither lets it leave
// (that would release more switches than batchSize at once) nor pauses as
// Superseded (it converges by itself).
func TestRolloutWaitsForASwitchletSwitchWhoseRevisionIsSuperseded(t *testing.T) {
	for _, sent := range []bool{false, true} {
		name := "not reported yet"
		if sent {
			name = "confirmed, not applied"
		}
		t.Run(name, func(t *testing.T) {
			enableSwitchletDelivery(t, true)
			f := newStepFixture(t, api.FabricRollout{})
			f.converged("s", nil)
			f.converged("t", nil)
			f.in.members["s"].Spec.ConfigDelivery = api.ConfigDeliverySwitchlet
			f.written("s", "R1", sent)
			f.pending("s", "R2")
			f.pending("t", "R2")
			prev := &api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing, BatchNumber: 1,
				Batch: []api.FabricRolloutRelease{{Switch: "s", Revision: unitRevision("R1")}}, BatchStartedAt: &metav1.Time{Time: f.in.now}}
			st := f.step(prev)
			want := []api.FabricRolloutRelease{{Switch: "s", Revision: unitRevision("R1"), Switchlet: true}}
			if !slices.Equal(st.Batch, want) {
				t.Fatalf("want the switchlet switch s to stay the only release until it converges, got %v (%s/%s: %s)", releaseNames(st.Batch), st.Phase, st.Reason, st.Message)
			}
			if st.Phase != api.FabricRolloutProgressing {
				t.Fatalf("want Progressing while the switchlet applies its revision, got %s/%s: %s", st.Phase, st.Reason, st.Message)
			}
		})
	}

	// The same switch delivered by push leaves its batch or pauses, as before.
	f := newStepFixture(t, api.FabricRollout{})
	f.converged("s", nil)
	f.written("s", "R1", true)
	f.pending("s", "R2")
	st := f.step(&api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing, BatchNumber: 1,
		Batch: []api.FabricRolloutRelease{{Switch: "s", Revision: unitRevision("R1")}}, BatchStartedAt: &metav1.Time{Time: f.in.now}})
	if st.Reason != api.FabricRolloutReasonSuperseded {
		t.Fatalf("a push switch sent a superseded revision pauses as Superseded, got %s/%s: %s", st.Phase, st.Reason, st.Message)
	}
}

// For a switchlet switch the compiler does not treat a written generation as
// unsent: writing it delivered it, so holding it back after an abort would
// report a held revision the switch applies anyway. A push switch's unsent
// generation is still held.
func TestRolloutDecisionTreatsAWrittenSwitchletConfigAsDelivered(t *testing.T) {
	enableSwitchletDelivery(t, true)
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = api.AddToScheme(scheme)
	for _, tc := range []struct {
		delivery api.ConfigDelivery
		held     bool
	}{
		{api.ConfigDeliverySwitchlet, false},
		{api.ConfigDeliveryPush, true},
	} {
		t.Run(string(tc.delivery), func(t *testing.T) {
			fabric := &api.Fabric{ObjectMeta: metav1.ObjectMeta{Name: "dc1"}, Spec: api.FabricSpec{Rollout: &api.FabricRollout{}},
				Status: api.FabricStatus{Rollout: &api.FabricRolloutStatus{Aborted: true, Phase: api.FabricRolloutAborted}}}
			sw := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: "s", Labels: map[string]string{api.FabricLabel: "dc1"}}}
			sw.Spec.ConfigDelivery = tc.delivery
			// A change, written, not yet reported by the switch.
			current := &api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "s", Generation: 2}, Spec: unitSpec("R1")}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(fabric, sw, current).Build()
			if err := c.Get(context.Background(), client.ObjectKeyFromObject(current), current); err != nil {
				t.Fatal(err)
			}
			if current.Generation != 2 {
				t.Fatalf("the fake client changed the generation to %d", current.Generation)
			}
			r := &SwitchConfigReconciler{Client: c, APIReader: c, StagedRollout: true, Delivery: &SwitchConfigDelivery{}}
			desired := current.DeepCopy()
			_, held, err := r.rolloutDecision(context.Background(), sw, current, true, desired)
			if err != nil {
				t.Fatal(err)
			}
			if (held != "") != tc.held {
				t.Fatalf("want held=%t for a %s switch, got revision %q", tc.held, tc.delivery, held)
			}
		})
	}
}

// countingReader counts the Gets that reach it.
type countingReader struct {
	client.Reader
	gets int
}

func (c *countingReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	c.gets++
	return c.Reader.Get(ctx, key, obj, opts...)
}

// One rollout step reads an object that the inputs of many switches refer
// to without the cache only once, and hands each caller its own copy.
func TestRolloutStepReaderReadsAnObjectOnce(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = api.AddToScheme(scheme)
	subnet := &api.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "blue"}}
	counter := &countingReader{Reader: fake.NewClientBuilder().WithScheme(scheme).WithObjects(subnet).Build()}
	r := newStepReader(counter)
	for range 3 {
		got := &api.Subnet{}
		if err := r.Get(context.Background(), client.ObjectKey{Name: "blue"}, got); err != nil || got.Name != "blue" {
			t.Fatalf("got %q, %v", got.Name, err)
		}
		got.Name = "changed by the caller"
	}
	for range 2 {
		if err := r.Get(context.Background(), client.ObjectKey{Name: "missing"}, &api.Subnet{}); err == nil {
			t.Fatal("want NotFound for a missing Subnet")
		}
	}
	if counter.gets != 2 {
		t.Fatalf("want 2 reads, one per object, got %d", counter.gets)
	}
}

// flipDelivery plays a change of the switch's spec.configDelivery.
func (f *stepFixture) flipDelivery(name string, delivery api.ConfigDelivery) {
	sw := f.in.members[name]
	sw.Spec.ConfigDelivery = delivery
	sw.Generation++
}

// supersededUnsent plays a push switch whose released R1 was written, never
// sent, and superseded by R2: it leaves its batch. The rollout is paused
// (spec.rollout.paused) so that R2 is not released at once.
func supersededUnsent(t *testing.T, f *stepFixture, name string) *api.FabricRolloutStatus {
	t.Helper()
	f.pending(name, "R1")
	st := f.step(&api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing})
	if len(st.Batch) != 1 || !containsRelease(st.Batch, name, unitRevision("R1")) {
		t.Fatalf("setup: want batch [%s], got %v (%s)", name, releaseNames(st.Batch), st.Message)
	}
	f.written(name, "R1", false)
	f.pending(name, "R2")
	f.in.spec.Paused = true
	if st = f.step(st); inBatch(st, name) {
		t.Fatalf("setup: a push switch whose released revision was never sent leaves the batch when it is superseded: %v", releaseNames(st.Batch))
	}
	return st
}

// Push to Switchlet: a push switch whose released revision was written and
// never sent left its batch when a newer revision superseded it. Once its
// delivery changes to Switchlet, the switchlet applies the written
// generation, although no batch lists it. The rollout tracks it as in
// flight: in the batch (counting toward batchSize, holding back its MLAG
// peer and the spines, under the progress deadline) until it converged.
func TestRolloutTracksASwitchWhoseDeliveryChangesToSwitchlet(t *testing.T) {
	enableSwitchletDelivery(t, true)
	f := newStepFixture(t, api.FabricRollout{})
	f.converged("s", nil)
	f.converged("t", nil)
	st := supersededUnsent(t, f, "s")
	f.pending("t", "R2")

	f.flipDelivery("s", api.ConfigDeliverySwitchlet)
	st = f.step(st)
	if len(st.Batch) != 1 || !containsRelease(st.Batch, "s", unitRevision("R1")) || !st.Batch[0].Switchlet {
		t.Fatalf("want s tracked alone in the batch with the generation its switchlet applies (R1), got %v (%s/%s: %s)", st.Batch, st.Phase, st.Reason, st.Message)
	}
	if st.BatchStartedAt == nil {
		t.Fatalf("want a started batch, got %s/%s: %s", st.Phase, st.Reason, st.Message)
	}
	// Nothing else is released while s applies R1 (batchSize 1).
	f.in.spec.Paused = false
	if st = f.step(st); len(st.Batch) != 1 || st.Batch[0].Switch != "s" {
		t.Fatalf("want s to stay the only switch in flight, got %v", releaseNames(st.Batch))
	}
	f.applied("s")
	if st = f.step(st); inBatch(st, "s") && containsRelease(st.Batch, "s", unitRevision("R1")) {
		t.Fatalf("s converged on R1 and leaves the batch: %v", st.Batch)
	}

	// Its MLAG peer not converged: the rollout pauses and says what to do.
	g := newStepFixture(t, api.FabricRollout{})
	g.converged("p", nil)
	g.converged("s", nil)
	g.mlag("p", "s")
	st = supersededUnsent(t, g, "s")
	g.written("p", "R0", true) // sent, not applied, nothing newer pending
	st.Stalled = []string{"p"}
	g.flipDelivery("s", api.ConfigDeliverySwitchlet)
	st = g.step(st)
	if st.Phase != api.FabricRolloutPaused || st.Reason != api.FabricRolloutReasonOutOfOrderApply {
		t.Fatalf("want Paused/%s, got %s/%s: %s", api.FabricRolloutReasonOutOfOrderApply, st.Phase, st.Reason, st.Message)
	}
	for _, want := range []string{"s", "MLAG peer p of s is stalled", "resume"} {
		if !strings.Contains(st.Message, want) {
			t.Fatalf("the message must contain %q: %s", want, st.Message)
		}
	}
	if !inBatch(st, "s") {
		t.Fatalf("want s tracked in the batch, got %v", st.Batch)
	}
	g.in.spec.Paused, g.in.spec.Resume = false, "1"
	if st = g.step(st); st.Phase == api.FabricRolloutPaused || !inBatch(st, "s") {
		t.Fatalf("want the resume to continue while s stays tracked, got %v %s/%s: %s", releaseNames(st.Batch), st.Phase, st.Reason, st.Message)
	}

	// While the rollout is aborted, the switch is listed as stalled instead.
	h := newStepFixture(t, api.FabricRollout{})
	h.converged("u", nil)
	st = supersededUnsent(t, h, "u")
	h.in.spec.Abort = "stop"
	st = h.step(st)
	h.flipDelivery("u", api.ConfigDeliverySwitchlet)
	if st = h.step(st); len(st.Batch) != 0 || !slices.Contains(st.Stalled, "u") {
		t.Fatalf("want u listed as stalled while aborted, got batch %v stalled %v (%s)", releaseNames(st.Batch), st.Stalled, st.Message)
	}

	// The same switch still delivered by push is not in flight: nothing
	// sends the written generation.
	k := newStepFixture(t, api.FabricRollout{})
	k.converged("s", nil)
	st = supersededUnsent(t, k, "s")
	if st = k.step(st); len(st.Stalled) != 0 || (inBatch(st, "s") && containsRelease(st.Batch, "s", unitRevision("R1"))) {
		t.Fatalf("a push switch with an unsent generation is not tracked as in flight: batch %v stalled %v", st.Batch, st.Stalled)
	}
}

// Switchlet to Push: a switchlet switch was released R1, which its
// switchlet has not confirmed yet, and R2 supersedes it. After its delivery
// changes to Push the manager has not sent R1, but the switchlet may still
// be applying it: the switch stays in its batch instead of leaving it as
// never sent. The same holds when the switch was delivered by push at the
// release and a rollout step saw it as Switchlet since, and when the
// manager flag --enable-switchlet-delivery is toggled by a restart (which
// changes no generation).
func TestRolloutWaitsForASwitchWhoseDeliveryChangesToPush(t *testing.T) {
	for _, tc := range []struct {
		name  string
		start api.ConfigDelivery
		// flips are applied one per step, each followed by a step.
		flips []api.ConfigDelivery
		// flag is the manager's --enable-switchlet-delivery at each step
		// after the release (true when empty).
		flag []bool
	}{
		{name: "switchlet to push", start: api.ConfigDeliverySwitchlet, flips: []api.ConfigDelivery{api.ConfigDeliveryPush}},
		{name: "push to switchlet and back", start: api.ConfigDeliveryPush, flips: []api.ConfigDelivery{api.ConfigDeliverySwitchlet, api.ConfigDeliveryPush}},
		{name: "flag toggled by restarts", start: api.ConfigDeliverySwitchlet, flag: []bool{false, true, false}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			enableSwitchletDelivery(t, true)
			if len(tc.flag) > 0 {
				enableSwitchletDelivery(t, false)
			}
			f := newStepFixture(t, api.FabricRollout{})
			f.converged("s", nil)
			f.converged("t", nil)
			f.in.members["s"].Spec.ConfigDelivery = tc.start
			f.pending("s", "R1")
			st := f.step(&api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing})
			if len(st.Batch) != 1 || st.Batch[0].Switch != "s" {
				t.Fatalf("setup: want batch [s], got %v", releaseNames(st.Batch))
			}
			f.written("s", "R1", false)
			f.pending("s", "R2")
			f.pending("t", "R2")
			check := func() {
				t.Helper()
				if st = f.step(st); !inBatch(st, "s") || !containsRelease(st.Batch, "s", unitRevision("R1")) {
					t.Fatalf("want s to stay in its batch while its switchlet may apply R1, got %v (%s/%s: %s)", releaseNames(st.Batch), st.Phase, st.Reason, st.Message)
				}
				if inBatch(st, "t") {
					t.Fatalf("released t while s may still apply R1 (batchSize 1): %v", releaseNames(st.Batch))
				}
			}
			for _, d := range tc.flips {
				f.flipDelivery("s", d)
				check()
			}
			for _, on := range tc.flag {
				enableSwitchletDelivery(t, on)
				check()
			}
		})
	}
}

// A switch that joins the batch (its switchlet applies a generation outside
// the rollout's order) never takes status.rollout.batch past its MaxItems
// of 500: the API server would reject the status write on every attempt,
// and the rollout status would never change again. A switch that does not
// fit is listed as stalled instead.
func TestRolloutListsAJoinThatDoesNotFitTheBatchAsStalled(t *testing.T) {
	enableSwitchletDelivery(t, true)
	f := newStepFixture(t, api.FabricRollout{BatchSize: 500})
	prev := &api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing, BatchNumber: 1, BatchStartedAt: &metav1.Time{Time: f.in.now}}
	for i := range 500 {
		n := fmt.Sprintf("in-%03d", i)
		f.converged(n, nil)
		f.pending(n, "R1")
		prev.Batch = append(prev.Batch, api.FabricRolloutRelease{Switch: n, Revision: unitRevision("R1")})
	}
	// One switch whose push-written R1 was never sent and was superseded,
	// and whose delivery now changes to Switchlet.
	f.converged("x", nil)
	f.written("x", "R1", false)
	f.pending("x", "R2")
	f.flipDelivery("x", api.ConfigDeliverySwitchlet)
	st := f.step(prev)
	if len(st.Batch) > 500 {
		t.Fatalf("status.rollout.batch has %d entries, above its MaxItems of 500: the status write is rejected", len(st.Batch))
	}
	if !slices.Contains(st.Stalled, "x") || inBatch(st, "x") {
		t.Fatalf("want x listed as stalled, got stalled %v (%s/%s: %s)", st.Stalled, st.Phase, st.Reason, st.Message)
	}
}

// An edit of a push switch's spec that does not touch spec.configDelivery
// (here spec.management.host, which the manager's own host controller
// patches) bumps the Switch's metadata.generation. A released revision that
// was written, never sent and superseded still leaves its batch: nothing
// sends it (the compiler holds the newer revision), and waiting for it
// would only end at the progress deadline with a pause.
func TestRolloutLetsAnUnsentSupersededReleaseLeaveAfterAnUnrelatedSpecEdit(t *testing.T) {
	f := newStepFixture(t, api.FabricRollout{})
	f.converged("s", nil)
	f.converged("t", nil)
	f.pending("s", "R1")
	st := f.step(&api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing})
	if len(st.Batch) != 1 || st.Batch[0].Switch != "s" {
		t.Fatalf("setup: want batch [s], got %v", releaseNames(st.Batch))
	}
	f.written("s", "R1", false) // written, never sent (push delivery)
	f.pending("s", "R2")        // superseded
	f.pending("t", "R2")
	// Unrelated spec edit; delivery stays Push.
	f.in.members["s"].Spec.Management.Host = "10.0.0.9"
	f.in.members["s"].Generation++

	st = f.step(st)
	if inBatch(st, "s") && containsRelease(st.Batch, "s", unitRevision("R1")) {
		// Show where this ends: the deadline.
		f.in.now = f.in.now.Add(f.in.deadline() + 1)
		st2 := f.step(st)
		t.Fatalf("push switch s (delivery never changed) keeps an unsent, superseded R1 in its batch after an unrelated spec edit; nothing sends R1, so the batch only ends at the deadline: %s/%s: %s", st2.Phase, st2.Reason, st2.Message)
	}
}

// A failure that happens while the rollout is in another sticky pause
// (here OutOfOrderApply) is named in that pause's message: the resume that
// ends the pause acknowledges it, so it must have been reported.
func TestRolloutReportsAFailureDuringAnOutOfOrderApplyPause(t *testing.T) {
	enableSwitchletDelivery(t, true)
	f := newStepFixture(t, api.FabricRollout{})
	f.converged("p", nil)
	f.converged("s", nil)
	f.converged("z", nil)
	f.mlag("p", "s")
	st := supersededUnsent(t, f, "s")
	f.written("p", "R0", true)
	st.Stalled = []string{"p"}
	f.flipDelivery("s", api.ConfigDeliverySwitchlet)
	st = f.step(st)
	if st.Reason != api.FabricRolloutReasonOutOfOrderApply {
		t.Fatalf("setup: want OutOfOrderApply, got %s/%s: %s", st.Phase, st.Reason, st.Message)
	}
	// z rolls back a written revision while paused.
	f.written("z", "R9", true)
	f.failed("z")
	st = f.step(st)
	reported := strings.Contains(st.Message, "z")
	f.in.spec.Paused, f.in.spec.Resume = false, "1"
	st = f.step(st)
	reported = reported || (st.Reason == api.FabricRolloutReasonFailed && strings.Contains(st.Message, "z"))
	if !reported {
		t.Fatalf("z's rollback was never reported as a failure, yet the resume for OutOfOrderApply acknowledged it: %s/%s: %s", st.Phase, st.Reason, st.Message)
	}
}

// A switch whose switchlet starts applying a generation while its MLAG
// peer is unsettled is reported also when the rollout is already paused
// for another reason (here the peer's failure): the report is added to
// that pause's message, which the resume acknowledges. After the resume
// the MLAG rule holds on its own: nothing else is released while the
// switch is in flight, and its newer revision is not released while its
// peer is rolled back without a fix.
func TestRolloutReportsADeliveryChangeConflictDuringAnotherPause(t *testing.T) {
	enableSwitchletDelivery(t, true)
	f := newStepFixture(t, api.FabricRollout{})
	f.converged("p", nil)
	f.converged("s", nil)
	f.mlag("p", "s")
	st := supersededUnsent(t, f, "s") // s: R1 written, never sent, R2 held; rollout manually paused
	// p rolls back a revision written to it (e.g. raced release): Failed pause.
	f.written("p", "R0", true)
	f.failed("p")
	st = f.step(st)
	if st.Reason != api.FabricRolloutReasonFailed {
		t.Fatalf("setup: want Paused/Failed for p, got %s/%s: %s", st.Phase, st.Reason, st.Message)
	}
	f.flipDelivery("s", api.ConfigDeliverySwitchlet)
	st = f.step(st)
	if !inBatch(st, "s") {
		t.Fatalf("setup: s should be tracked in the batch, got %v", releaseNames(st.Batch))
	}
	seen := strings.Contains(st.Message, "configDelivery")
	f.in.spec.Paused, f.in.spec.Resume = false, "1"
	st = f.step(st)
	seen = seen || st.Reason == api.FabricRolloutReasonOutOfOrderApply || strings.Contains(st.Message, "configDelivery")
	if !seen {
		t.Fatalf("s's switchlet applies R1 while its MLAG peer p is rolled back, but the rollout never reported it (DeliveryChanged suppressed by the Failed pause, and the resume for p continued): %s/%s: %s", st.Phase, st.Reason, st.Message)
	}
	if len(st.Batch) != 1 || st.Batch[0].Switch != "s" {
		t.Fatalf("after the resume, want only s in flight, got %v", releaseNames(st.Batch))
	}
	f.applied("s")
	if st = f.step(st); inBatch(st, "s") || inBatch(st, "p") {
		t.Fatalf("s's newer revision must wait while its MLAG peer p is rolled back without a fix, got batch %v (%s/%s: %s)", releaseNames(st.Batch), st.Phase, st.Reason, st.Message)
	}
}

// A switch that joins a batch which already holds batchSize switches takes
// it past batchSize: its switchlet applies the generation on its own, so
// the rollout cannot prevent it, but it pauses and says so.
func TestRolloutPausesWhenAJoinTakesTheBatchPastBatchSize(t *testing.T) {
	enableSwitchletDelivery(t, true)
	f := newStepFixture(t, api.FabricRollout{})
	f.converged("a", nil)
	f.converged("x", nil)
	f.pending("a", "R1")
	f.written("x", "R1", false)
	f.pending("x", "R2")
	prev := &api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing, BatchNumber: 1, BatchStartedAt: &metav1.Time{Time: f.in.now},
		Batch: []api.FabricRolloutRelease{{Switch: "a", Revision: unitRevision("R1")}}}
	f.flipDelivery("x", api.ConfigDeliverySwitchlet)
	st := f.step(prev)
	if len(st.Batch) > f.in.batchSize() && st.Phase != api.FabricRolloutPaused {
		t.Fatalf("%d switches in flight with batchSize %d and no pause or notice: %v %s/%s: %s", len(st.Batch), f.in.batchSize(), releaseNames(st.Batch), st.Phase, st.Reason, st.Message)
	}
	if !strings.Contains(st.Message, "2 switches in flight, more than batchSize 1") {
		t.Fatalf("want the message to say that the batch exceeds batchSize: %s", st.Message)
	}
}

// The pause for a switchlet that applies a generation the rollout did not
// release does not claim that the switch's delivery changed: here the
// switch was a switchlet switch from the start, and its generation was
// written before the rollout tracked it.
func TestRolloutOutOfOrderApplyDoesNotClaimADeliveryChange(t *testing.T) {
	enableSwitchletDelivery(t, true)
	f := newStepFixture(t, api.FabricRollout{})
	f.converged("p", nil)
	f.converged("s", nil)
	f.mlag("p", "s")
	f.in.members["s"].Spec.ConfigDelivery = api.ConfigDeliverySwitchlet // from the start
	f.written("s", "R1", false)                                         // written before the rollout tracked it, switchlet applying
	f.pending("s", "R2")
	f.written("p", "R0", true) // p sent, not applied
	st := f.step(&api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing, Stalled: []string{"p"}})
	if st.Reason == api.FabricRolloutReasonOutOfOrderApply && strings.Contains(st.Message, "configDelivery of s changed") {
		t.Fatalf("s never changed its delivery, but the message says it did: %s", st.Message)
	}
	if st.Reason != api.FabricRolloutReasonOutOfOrderApply || !strings.Contains(st.Message, "the switchlet of s applies a written generation the rollout did not release") ||
		!strings.Contains(st.Message, "MLAG peer p of s is stalled") {
		t.Fatalf("want a pause that says what the rollout sees, got %s/%s: %s", st.Phase, st.Reason, st.Message)
	}
}

// The compiler writes a held revision only while the batch lists the
// revision it has just compiled: a batch that lists an older revision of the
// switch (compiled from inputs that changed since) gets the switch nothing,
// and the freshly compiled revision is held. So the rollout's compile check
// on a release only keeps such a release from taking a place in the batch;
// it is not what keeps a stale revision off the switch.
func TestRolloutDecisionWritesOnlyTheReleasedRevision(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = api.AddToScheme(scheme)
	for _, tc := range []struct {
		name     string
		released string
		held     bool
	}{
		{"an older revision is released", "Stale", true},
		{"the compiled revision is released", "New", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fabric := &api.Fabric{ObjectMeta: metav1.ObjectMeta{Name: "dc1"}, Spec: api.FabricSpec{Rollout: &api.FabricRollout{}},
				Status: api.FabricStatus{Rollout: &api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing,
					Batch: []api.FabricRolloutRelease{{Switch: "s", Revision: unitRevision(tc.released)}}}}}
			sw := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: "s", Labels: map[string]string{api.FabricLabel: "dc1"}}}
			current := &api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "s", Generation: 2}, Spec: unitSpec("Old")}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(fabric, sw, current).Build()
			if err := c.Get(context.Background(), client.ObjectKeyFromObject(current), current); err != nil {
				t.Fatal(err)
			}
			r := &SwitchConfigReconciler{Client: c, APIReader: c, StagedRollout: true}
			desired := current.DeepCopy()
			desired.Spec = unitSpec("New")
			_, held, err := r.rolloutDecision(context.Background(), sw, current, true, desired)
			if err != nil {
				t.Fatal(err)
			}
			if (held != "") != tc.held || (tc.held && held != unitRevision("New")) {
				t.Fatalf("want held=%t (the freshly compiled revision), got %q", tc.held, held)
			}
		})
	}
}

// A status paused by a previous manager with the reason's earlier name,
// DeliveryChanged, stays paused until an operator resumes.
func TestRolloutKeepsAPauseWithTheEarlierReasonName(t *testing.T) {
	f := newStepFixture(t, api.FabricRollout{})
	f.converged("a", nil)
	f.pending("a", "R1")
	prev := &api.FabricRolloutStatus{Phase: api.FabricRolloutPaused, Reason: reasonDeliveryChanged, Message: "paused by an earlier manager"}
	if st := f.step(prev); st.Phase != api.FabricRolloutPaused || st.Reason != reasonDeliveryChanged || len(st.Batch) != 0 {
		t.Fatalf("want the pause kept, got %v %s/%s: %s", releaseNames(st.Batch), st.Phase, st.Reason, st.Message)
	}
	f.in.spec.Resume = "1"
	if st := f.step(prev); !inBatch(st, "a") {
		t.Fatalf("want the resume to continue, got %v %s/%s: %s", releaseNames(st.Batch), st.Phase, st.Reason, st.Message)
	}
}
