// SPDX-License-Identifier: Apache-2.0
package controller

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

const rolloutNS = "fleet"

// rolloutLab is a fake API server with the generation bookkeeping of a real
// one for SwitchArtifacts, and a clock.
type rolloutLab struct {
	t      *testing.T
	c      client.Client
	r      *ArtifactRolloutReconciler
	now    time.Time
	reject map[string]bool  // SwitchArtifact names whose writes are refused
	broken map[string]error // SwitchArtifact names whose writes fail
	uid    int
}

func newRolloutLab(t *testing.T, objs ...client.Object) *rolloutLab {
	t.Helper()
	scheme := runtime.NewScheme()
	_ = api.AddToScheme(scheme)
	l := &rolloutLab{t: t, now: time.Date(2026, 12, 19, 3, 0, 0, 0, time.UTC), reject: map[string]bool{}, broken: map[string]error{}}
	refuse := func(obj client.Object) error {
		if err := l.broken[obj.GetName()]; err != nil {
			return err
		}
		if l.reject[obj.GetName()] {
			return apierrors.NewInvalid(schema.GroupKind{Group: api.GroupVersion.Group, Kind: "SwitchArtifact"}, obj.GetName(), nil)
		}
		return nil
	}
	l.c = fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&api.SwitchArtifact{}, &api.SwitchArtifactRollout{}).
		WithObjects(objs...).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if a, ok := obj.(*api.SwitchArtifact); ok {
					if err := refuse(a); err != nil {
						return err
					}
					l.uid++
					a.Generation = 1
					a.UID = types.UID(fmt.Sprintf("created-%d", l.uid))
				}
				return c.Create(ctx, obj, opts...)
			},
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if a, ok := obj.(*api.SwitchArtifact); ok {
					if err := refuse(a); err != nil {
						return err
					}
					old := &api.SwitchArtifact{}
					if err := c.Get(ctx, client.ObjectKeyFromObject(a), old); err != nil {
						return err
					}
					a.Generation = old.Generation
					if !reflect.DeepEqual(old.Spec, a.Spec) {
						a.Generation++
					}
				}
				return c.Update(ctx, obj, opts...)
			},
		}).Build()
	l.r = &ArtifactRolloutReconciler{Client: l.c, APIReader: l.c, Now: func() time.Time { return l.now }}
	return l
}

func rolloutSwitch(name string, labels map[string]string) *api.Switch {
	if labels == nil {
		labels = map[string]string{}
	}
	labels["fleet"] = "yes"
	return &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}
}

func rolloutTemplate(binary string) api.SwitchArtifactTemplateSpec {
	return api.SwitchArtifactTemplateSpec{
		Baseline: "base", ManagementPolicy: "Manage", Activation: "AgentRestart",
		Bootstrap: &api.ArtifactBootstrapSpec{SupervisorSHA256: strings.Repeat("1", 64), PolicySHA256: strings.Repeat("2", 64), UnitSHA256: strings.Repeat("3", 64)},
		Files:     []api.ArtifactFile{{Slot: "AgentBinary", SHA256: binary, Chunks: []api.ArtifactContentRef{{Kind: "ConfigMap", Name: "agent", UID: "agent-uid", Key: "data"}}}},
	}
}

func newRollout(template api.SwitchArtifactTemplateSpec) *api.SwitchArtifactRollout {
	return &api.SwitchArtifactRollout{
		ObjectMeta: metav1.ObjectMeta{Name: "agents", Namespace: rolloutNS, Generation: 1},
		Spec: api.SwitchArtifactRolloutSpec{
			Selector: metav1.LabelSelector{MatchLabels: map[string]string{"fleet": "yes"}},
			Template: template, BatchSize: 1, ProgressDeadlineSeconds: 900,
			SpineSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"role": "spine"}},
		},
	}
}

func (l *rolloutLab) step() *api.SwitchArtifactRollout {
	l.t.Helper()
	for range 3 {
		res, err := l.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: rolloutNS, Name: "agents"}})
		if err != nil {
			if len(l.broken) > 0 {
				break
			}
			l.t.Fatal(err)
		}
		if !res.Requeue { //nolint:staticcheck // Requeue is what the reconciler sets on a conflict.
			break
		}
	}
	return l.rollout()
}

func (l *rolloutLab) rollout() *api.SwitchArtifactRollout {
	l.t.Helper()
	ro := &api.SwitchArtifactRollout{}
	if err := l.c.Get(context.Background(), types.NamespacedName{Namespace: rolloutNS, Name: "agents"}, ro); err != nil {
		l.t.Fatal(err)
	}
	return ro
}

func (l *rolloutLab) editRollout(fn func(*api.SwitchArtifactRollout)) {
	l.t.Helper()
	ro := l.rollout()
	fn(ro)
	ro.Generation++
	if err := l.c.Update(context.Background(), ro); err != nil {
		l.t.Fatal(err)
	}
}

// children returns the SwitchArtifacts by switch.
func (l *rolloutLab) children() map[string]*api.SwitchArtifact {
	l.t.Helper()
	list := &api.SwitchArtifactList{}
	if err := l.c.List(context.Background(), list); err != nil {
		l.t.Fatal(err)
	}
	out := map[string]*api.SwitchArtifact{}
	for i := range list.Items {
		out[list.Items[i].Spec.SwitchName] = &list.Items[i]
	}
	return out
}

func (l *rolloutLab) binaryOf(sw string) string {
	c := l.children()[sw]
	if c == nil {
		return ""
	}
	for _, f := range c.Spec.Files {
		if f.Slot == "AgentBinary" {
			return f.SHA256
		}
	}
	return ""
}

// play sets the status the ArtifactReconciler would report for the switch's
// current declaration.
func (l *rolloutLab) play(sw, phase string) {
	l.t.Helper()
	c := l.children()[sw]
	if c == nil {
		l.t.Fatalf("no SwitchArtifact for %s", sw)
	}
	c.Status.ObservedGeneration = c.Generation
	c.Status.RecoveryPhase = phase
	c.Status.Identity = "identity-" + sw + "-" + fmt.Sprint(c.Generation)
	ok := phase == "Confirmed"
	c.Status.ConfigurationVerified, c.Status.RuntimeVerified, c.Status.PersistenceVerified = ok, ok, ok
	if ok {
		c.Status.ConfirmedGeneration = c.Generation
	}
	if phase == "RolledBack" {
		c.Status.RolledBackGeneration = c.Generation
	}
	if err := l.c.Status().Update(context.Background(), c); err != nil {
		l.t.Fatal(err)
	}
}

func batchSwitches(ro *api.SwitchArtifactRollout) []string {
	out := []string{}
	for _, r := range ro.Status.Batch {
		out = append(out, r.Switch)
	}
	return out
}

func expectPhase(t *testing.T, ro *api.SwitchArtifactRollout, phase, reason string) {
	t.Helper()
	if ro.Status.Phase != phase || ro.Status.Reason != reason {
		t.Fatalf("phase %s/%s (%s), want %s/%s", ro.Status.Phase, ro.Status.Reason, ro.Status.Message, phase, reason)
	}
}

var (
	binA = strings.Repeat("a", 64)
	binB = strings.Repeat("b", 64)
	binC = strings.Repeat("c", 64)
)

func TestArtifactRolloutReleasesStagesInBatchesAndWaitsForConfirmation(t *testing.T) {
	ro := newRollout(rolloutTemplate(binA))
	ro.Spec.BatchSize = 2
	ro.Spec.Stages = []api.SwitchArtifactRolloutStage{{Name: "canary", Selector: metav1.LabelSelector{MatchLabels: map[string]string{"canary": "yes"}}}}
	l := newRolloutLab(t, ro,
		rolloutSwitch("leaf-1", nil), rolloutSwitch("leaf-2", nil), rolloutSwitch("leaf-3", nil),
		rolloutSwitch("zcanary", map[string]string{"canary": "yes"}),
		&api.Switch{ObjectMeta: metav1.ObjectMeta{Name: "other"}})

	got := l.step()
	expectPhase(t, got, api.ArtifactRolloutProgressing, api.ArtifactRolloutReasonBatchReleased)
	if b := batchSwitches(got); !reflect.DeepEqual(b, []string{"zcanary"}) {
		t.Fatalf("first batch %v, want the canary stage alone", b)
	}
	if got.Status.PendingSwitches != 3 || got.Status.BatchNumber != 1 {
		t.Fatalf("pending %d batch %d", got.Status.PendingSwitches, got.Status.BatchNumber)
	}
	c := l.children()["zcanary"]
	if c == nil || c.Name != "agents-zcanary" || c.Labels[api.SwitchArtifactRolloutLabel] != "agents" || c.Annotations[api.SwitchArtifactRolloutRevisionAnnotation] != got.Status.Revision {
		t.Fatalf("canary SwitchArtifact %+v", c)
	}
	if len(l.children()) != 1 {
		t.Fatal("a switch outside the batch got a SwitchArtifact")
	}
	// Not confirmed yet: nothing else is released.
	l.play("zcanary", "AwaitingConfirmation")
	l.now = l.now.Add(time.Minute)
	if got = l.step(); got.Status.BatchNumber != 1 || len(l.children()) != 1 {
		t.Fatal("the next batch was released before the canary was confirmed")
	}
	l.play("zcanary", "Confirmed")
	got = l.step()
	if b := batchSwitches(got); !reflect.DeepEqual(b, []string{"leaf-1", "leaf-2"}) {
		t.Fatalf("second batch %v", b)
	}
	if _, ok := l.children()["other"]; ok {
		t.Fatal("an unselected switch got a SwitchArtifact")
	}
	l.play("leaf-1", "Confirmed")
	if got = l.step(); got.Status.BatchNumber != 2 {
		t.Fatal("released while leaf-2 of the batch was not confirmed")
	}
	l.play("leaf-2", "Confirmed")
	got = l.step()
	if b := batchSwitches(got); !reflect.DeepEqual(b, []string{"leaf-3"}) {
		t.Fatalf("third batch %v", b)
	}
	l.play("leaf-3", "Confirmed")
	got = l.step()
	expectPhase(t, got, api.ArtifactRolloutComplete, api.ArtifactRolloutReasonComplete)
	if got.Status.UpdatedSwitches != 4 || got.Status.PendingSwitches != 0 {
		t.Fatalf("updated %d pending %d", got.Status.UpdatedSwitches, got.Status.PendingSwitches)
	}
}

func TestArtifactRolloutPausesOnRollbackAndResumes(t *testing.T) {
	ro := newRollout(rolloutTemplate(binA))
	l := newRolloutLab(t, ro, rolloutSwitch("sw-1", nil), rolloutSwitch("sw-2", nil), rolloutSwitch("sw-3", nil))
	l.step()
	l.play("sw-1", "Confirmed")
	l.step()
	l.play("sw-2", "Confirmed")
	l.step()
	l.play("sw-3", "Confirmed")
	expectPhase(t, l.step(), api.ArtifactRolloutComplete, api.ArtifactRolloutReasonComplete)

	// A bad build: sw-1 rolls it back.
	l.editRollout(func(ro *api.SwitchArtifactRollout) { ro.Spec.Template = rolloutTemplate(binB) })
	got := l.step()
	if b := batchSwitches(got); !reflect.DeepEqual(b, []string{"sw-1"}) || l.binaryOf("sw-1") != binB {
		t.Fatalf("batch %v, sw-1 declares %s", b, l.binaryOf("sw-1"))
	}
	l.play("sw-1", "RolledBack")
	identity := l.children()["sw-1"].Status.Identity
	got = l.step()
	expectPhase(t, got, api.ArtifactRolloutPaused, api.ArtifactRolloutReasonFailed)
	if !strings.Contains(got.Status.Message, "sw-1") || !strings.Contains(got.Status.Message, identity) {
		t.Fatalf("pause message %q does not name the switch and the artifact identity %s", got.Status.Message, identity)
	}
	if len(got.Status.Failed) != 1 || got.Status.Failed[0].Switch != "sw-1" || got.Status.Failed[0].Identity != identity || got.Status.Failed[0].Reason != api.ArtifactRolloutFailureRolledBack {
		t.Fatalf("failed %+v", got.Status.Failed)
	}
	for range 3 {
		l.now = l.now.Add(time.Hour)
		got = l.step()
	}
	expectPhase(t, got, api.ArtifactRolloutPaused, api.ArtifactRolloutReasonFailed)
	if l.binaryOf("sw-2") != binA || l.binaryOf("sw-3") != binA {
		t.Fatal("a paused rollout released the bad build to further switches")
	}

	// Resume continues past the recorded failure, without pausing again.
	l.editRollout(func(ro *api.SwitchArtifactRollout) { ro.Spec.Resume = "1" })
	got = l.step()
	if b := batchSwitches(got); !reflect.DeepEqual(b, []string{"sw-2"}) {
		t.Fatalf("batch after resume %v", b)
	}
	l.play("sw-2", "Confirmed")
	l.step()
	l.play("sw-3", "Confirmed")
	got = l.step()
	expectPhase(t, got, api.ArtifactRolloutDegraded, api.ArtifactRolloutReasonUnconverged)

	// A fixed template is released to every switch, sw-1 again first.
	l.editRollout(func(ro *api.SwitchArtifactRollout) { ro.Spec.Template = rolloutTemplate(binC) })
	got = l.step()
	if b := batchSwitches(got); !reflect.DeepEqual(b, []string{"sw-1"}) || len(got.Status.Failed) != 0 {
		t.Fatalf("batch %v failed %+v", b, got.Status.Failed)
	}
}

func TestArtifactRolloutWithoutPauseOnFailureContinues(t *testing.T) {
	ro := newRollout(rolloutTemplate(binA))
	no := false
	ro.Spec.PauseOnFailure = &no
	l := newRolloutLab(t, ro, rolloutSwitch("sw-1", nil), rolloutSwitch("sw-2", nil))
	l.step()
	l.play("sw-1", "RolledBack")
	got := l.step()
	if b := batchSwitches(got); !reflect.DeepEqual(b, []string{"sw-2"}) || len(got.Status.Failed) != 1 {
		t.Fatalf("batch %v failed %+v", b, got.Status.Failed)
	}
}

func TestArtifactRolloutDeadlineStallsAndPauses(t *testing.T) {
	ro := newRollout(rolloutTemplate(binA))
	l := newRolloutLab(t, ro, rolloutSwitch("sw-1", nil), rolloutSwitch("sw-2", nil))
	l.step()
	l.play("sw-1", "AwaitingConfirmation")
	l.now = l.now.Add(899 * time.Second)
	expectPhase(t, l.step(), api.ArtifactRolloutProgressing, api.ArtifactRolloutReasonBatchReleased)
	l.now = l.now.Add(time.Second)
	got := l.step()
	expectPhase(t, got, api.ArtifactRolloutPaused, api.ArtifactRolloutReasonDeadlineExceeded)
	if len(got.Status.Stalled) != 1 || got.Status.Stalled[0].Switch != "sw-1" || len(got.Status.Batch) != 0 {
		t.Fatalf("stalled %+v batch %+v", got.Status.Stalled, got.Status.Batch)
	}
	if _, ok := l.children()["sw-2"]; ok {
		t.Fatal("released past the deadline")
	}
	// The stalled switch rolls back later: recorded as a failure.
	l.play("sw-1", "RolledBack")
	got = l.step()
	expectPhase(t, got, api.ArtifactRolloutPaused, api.ArtifactRolloutReasonFailed)
	if !strings.Contains(got.Status.Message, "not confirmed within") || !strings.Contains(got.Status.Message, "rolled back") {
		t.Fatalf("message %q", got.Status.Message)
	}
	if len(got.Status.Stalled) != 0 || len(got.Status.Failed) != 1 {
		t.Fatalf("stalled %+v failed %+v", got.Status.Stalled, got.Status.Failed)
	}
}

func TestArtifactRolloutSpinesAndMLAGPairsOneAtATime(t *testing.T) {
	ro := newRollout(rolloutTemplate(binA))
	ro.Spec.BatchSize = 10
	ro.Spec.SpineSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"role": "spine"}}
	mlag := &api.SwitchMLAG{ObjectMeta: metav1.ObjectMeta{Name: "pair", Namespace: rolloutNS}}
	mlag.Spec.SwitchRef.Name = "leaf-a"
	mlag.Spec.PeerSwitchRef.Name = "leaf-b"
	l := newRolloutLab(t, ro, mlag,
		rolloutSwitch("leaf-a", nil), rolloutSwitch("leaf-b", nil), rolloutSwitch("leaf-c", nil),
		rolloutSwitch("spine-1", map[string]string{"role": "spine"}), rolloutSwitch("spine-2", map[string]string{"role": "spine"}))
	got := l.step()
	if b := batchSwitches(got); !reflect.DeepEqual(b, []string{"leaf-a", "leaf-c", "spine-1"}) {
		t.Fatalf("first batch %v", b)
	}
	l.play("leaf-a", "Confirmed")
	l.play("leaf-c", "Confirmed")
	l.play("spine-1", "AwaitingConfirmation")
	if got = l.step(); got.Status.BatchNumber != 1 {
		t.Fatal("released while spine-1 was unconfirmed")
	}
	l.play("spine-1", "Confirmed")
	got = l.step()
	if b := batchSwitches(got); !reflect.DeepEqual(b, []string{"leaf-b", "spine-2"}) {
		t.Fatalf("second batch %v", b)
	}

	// After a resume past a stalled spine, the other spine waits for it.
	l.play("leaf-b", "Confirmed")
	l.play("spine-2", "Confirmed")
	l.step()
	l.editRollout(func(ro *api.SwitchArtifactRollout) { ro.Spec.Template = rolloutTemplate(binB) })
	got = l.step()
	if b := batchSwitches(got); !reflect.DeepEqual(b, []string{"leaf-a", "leaf-c", "spine-1"}) {
		t.Fatalf("batch %v", b)
	}
	l.play("leaf-a", "Confirmed")
	l.play("leaf-c", "Confirmed")
	l.now = l.now.Add(time.Hour)
	expectPhase(t, l.step(), api.ArtifactRolloutPaused, api.ArtifactRolloutReasonDeadlineExceeded)
	l.editRollout(func(ro *api.SwitchArtifactRollout) { ro.Spec.Resume = "go" })
	got = l.step()
	if b := batchSwitches(got); !reflect.DeepEqual(b, []string{"leaf-b"}) {
		t.Fatalf("batch after resume %v, want leaf-b alone (spine-2 waits for spine-1)", b)
	}
	l.play("leaf-b", "Confirmed")
	got = l.step()
	expectPhase(t, got, api.ArtifactRolloutPaused, api.ArtifactRolloutReasonBlocked)
	if !strings.Contains(got.Status.Message, "spine-2 (waits for spine-1") {
		t.Fatalf("message %q", got.Status.Message)
	}
	l.play("spine-1", "Confirmed")
	if b := batchSwitches(l.step()); !reflect.DeepEqual(b, []string{"spine-2"}) {
		t.Fatalf("batch %v", b)
	}
}

func TestArtifactRolloutAdoptsLabelledArtifactAndHoldsForeignOwner(t *testing.T) {
	ro := newRollout(rolloutTemplate(binB))
	ro.Spec.RetainSlots = []string{"AgentCertificate"}
	cert := api.ArtifactFile{Slot: "AgentCertificate", SHA256: strings.Repeat("e", 64), Chunks: []api.ArtifactContentRef{{Kind: "Secret", Name: "tls", UID: "tls-uid", Key: "data"}}}
	adopted := &api.SwitchArtifact{
		ObjectMeta: metav1.ObjectMeta{Name: "hand-made", Namespace: rolloutNS, UID: "kept", Generation: 3, Labels: map[string]string{api.SwitchArtifactRolloutLabel: "agents"}},
		Spec:       api.SwitchArtifactSpec{SwitchName: "sw-1", Baseline: "base", ManagementPolicy: "Manage", Files: []api.ArtifactFile{{Slot: "AgentBinary", SHA256: binA}, cert}},
	}
	foreign := &api.SwitchArtifact{
		ObjectMeta: metav1.ObjectMeta{Name: "other-owner", Namespace: "elsewhere", UID: "foreign", Generation: 1},
		Spec:       api.SwitchArtifactSpec{SwitchName: "sw-2", Baseline: "base", ManagementPolicy: "Manage", Files: []api.ArtifactFile{{Slot: "AgentBinary", SHA256: binA}}},
	}
	l := newRolloutLab(t, ro, adopted, foreign, rolloutSwitch("sw-1", nil), rolloutSwitch("sw-2", nil), rolloutSwitch("sw-3", nil))
	got := l.step()
	if b := batchSwitches(got); !reflect.DeepEqual(b, []string{"sw-1"}) || got.Status.Batch[0].Artifact != "hand-made" {
		t.Fatalf("batch %+v", got.Status.Batch)
	}
	c := l.children()["sw-1"]
	if c.UID != "kept" || c.Name != "hand-made" || l.binaryOf("sw-1") != binB {
		t.Fatalf("adopted SwitchArtifact %s/%s declares %s", c.Name, c.UID, l.binaryOf("sw-1"))
	}
	kept := false
	for _, f := range c.Spec.Files {
		kept = kept || reflect.DeepEqual(f, cert)
	}
	if !kept {
		t.Fatalf("retained certificate lost: %+v", c.Spec.Files)
	}
	l.play("sw-1", "Confirmed")
	got = l.step()
	// sw-2 belongs to another owner, sw-3 has no certificate to retain.
	expectPhase(t, got, api.ArtifactRolloutPaused, api.ArtifactRolloutReasonHeld)
	if !strings.Contains(got.Status.Message, "elsewhere/other-owner") || !strings.Contains(got.Status.Message, "retained slot AgentCertificate") {
		t.Fatalf("message %q", got.Status.Message)
	}
	if l.children()["sw-2"].UID != "foreign" || l.binaryOf("sw-2") != binA {
		t.Fatal("the rollout wrote another owner's SwitchArtifact")
	}
	if _, ok := l.children()["sw-3"]; ok {
		t.Fatal("created a SwitchArtifact without the retained slot")
	}
}

func TestArtifactRolloutAbortStopsReleases(t *testing.T) {
	ro := newRollout(rolloutTemplate(binA))
	l := newRolloutLab(t, ro, rolloutSwitch("sw-1", nil), rolloutSwitch("sw-2", nil))
	l.step()
	l.editRollout(func(ro *api.SwitchArtifactRollout) { ro.Spec.Abort = "stop" })
	got := l.step()
	expectPhase(t, got, api.ArtifactRolloutAborted, api.ArtifactRolloutReasonAborted)
	if len(got.Status.Stalled) != 1 || len(got.Status.Batch) != 0 {
		t.Fatalf("stalled %+v batch %+v", got.Status.Stalled, got.Status.Batch)
	}
	l.play("sw-1", "Confirmed")
	got = l.step()
	expectPhase(t, got, api.ArtifactRolloutAborted, api.ArtifactRolloutReasonAborted)
	if _, ok := l.children()["sw-2"]; ok {
		t.Fatal("an aborted rollout released a batch")
	}
	l.editRollout(func(ro *api.SwitchArtifactRollout) { ro.Spec.Resume = "go" })
	if b := batchSwitches(l.step()); !reflect.DeepEqual(b, []string{"sw-2"}) {
		t.Fatalf("batch after resume %v", b)
	}
}

func TestArtifactRolloutManualPauseKeepsBatch(t *testing.T) {
	ro := newRollout(rolloutTemplate(binA))
	ro.Spec.Paused = true
	l := newRolloutLab(t, ro, rolloutSwitch("sw-1", nil))
	expectPhase(t, l.step(), api.ArtifactRolloutPaused, api.ArtifactRolloutReasonManual)
	if len(l.children()) != 0 {
		t.Fatal("a paused rollout released a batch")
	}
}

func TestArtifactRolloutRecordsRefusedWrite(t *testing.T) {
	ro := newRollout(rolloutTemplate(binA))
	l := newRolloutLab(t, ro, rolloutSwitch("sw-1", nil), rolloutSwitch("sw-2", nil))
	l.reject["agents-sw-1"] = true
	got := l.step()
	expectPhase(t, got, api.ArtifactRolloutPaused, api.ArtifactRolloutReasonFailed)
	if len(got.Status.Failed) != 1 || got.Status.Failed[0].Reason != api.ArtifactRolloutFailureRejected || len(got.Status.Batch) != 0 {
		t.Fatalf("failed %+v batch %+v", got.Status.Failed, got.Status.Batch)
	}
	if len(l.children()) != 0 {
		t.Fatal("released past a refused write")
	}
	l.editRollout(func(ro *api.SwitchArtifactRollout) { ro.Spec.Resume = "go" })
	if b := batchSwitches(l.step()); !reflect.DeepEqual(b, []string{"sw-2"}) {
		t.Fatalf("batch after resume %v", b)
	}
}

// The batch is recorded before the SwitchArtifact is written. A manager that
// stops in between writes it on the next step, and never writes a release
// whose template has moved on.
func TestArtifactRolloutWritesRecordedReleaseAfterRestart(t *testing.T) {
	ro := newRollout(rolloutTemplate(binA))
	rev := artifactRolloutRevision(&ro.Spec.Template)
	ro.Status = api.SwitchArtifactRolloutStatus{Revision: rev, Phase: api.ArtifactRolloutProgressing, BatchNumber: 1,
		Batch: []api.SwitchArtifactRolloutRelease{{Switch: "sw-1", Artifact: "agents-sw-1", Revision: rev}}}
	start := metav1.NewTime(time.Date(2026, 12, 19, 3, 0, 0, 0, time.UTC))
	ro.Status.BatchStartedAt = &start
	l := newRolloutLab(t, ro, rolloutSwitch("sw-1", nil), rolloutSwitch("sw-2", nil))
	got := l.step()
	if l.binaryOf("sw-1") != binA || got.Status.BatchNumber != 1 || len(l.children()) != 1 {
		t.Fatalf("recorded release not written: batch %d, children %d", got.Status.BatchNumber, len(l.children()))
	}

	ro2 := newRollout(rolloutTemplate(binB))
	ro2.Status = *ro.Status.DeepCopy()
	l2 := newRolloutLab(t, ro2, rolloutSwitch("sw-1", nil))
	got = l2.step()
	if got.Status.BatchNumber != 2 || l2.binaryOf("sw-1") != binB {
		t.Fatalf("batch %d, sw-1 declares %q: the outdated release must be dropped and the current one released", got.Status.BatchNumber, l2.binaryOf("sw-1"))
	}
}

func TestArtifactRolloutSwitchLeavingSelectionLeavesBatch(t *testing.T) {
	ro := newRollout(rolloutTemplate(binA))
	l := newRolloutLab(t, ro, rolloutSwitch("sw-1", nil), rolloutSwitch("sw-2", nil))
	l.step()
	sw := &api.Switch{}
	if err := l.c.Get(context.Background(), types.NamespacedName{Name: "sw-1"}, sw); err != nil {
		t.Fatal(err)
	}
	delete(sw.Labels, "fleet")
	if err := l.c.Update(context.Background(), sw); err != nil {
		t.Fatal(err)
	}
	// Released and possibly changing: kept until it settles, and reported.
	got := l.step()
	if b := batchSwitches(got); !reflect.DeepEqual(b, []string{"sw-1"}) || !strings.Contains(got.Status.Message, "sw-1 (left the selection") {
		t.Fatalf("batch %v message %q", b, got.Status.Message)
	}
	if l.children()["sw-1"] == nil || l.children()["sw-2"] != nil {
		t.Fatal("the departed switch's SwitchArtifact was deleted, or the next batch released")
	}
	l.play("sw-1", "Confirmed")
	if b := batchSwitches(l.step()); !reflect.DeepEqual(b, []string{"sw-2"}) {
		t.Fatalf("batch %v", b)
	}
}

// A release whose SwitchArtifact cannot be written is retried until the
// progress deadline, which then pauses and reports the last error.
func TestArtifactRolloutDeadlineReportsUnwrittenRelease(t *testing.T) {
	ro := newRollout(rolloutTemplate(binA))
	l := newRolloutLab(t, ro, rolloutSwitch("sw-1", nil), rolloutSwitch("sw-2", nil))
	l.broken["agents-sw-1"] = apierrors.NewInternalError(fmt.Errorf("etcd is sad"))
	got := l.step()
	if len(got.Status.Batch) != 1 || !strings.Contains(got.Status.Batch[0].Message, "etcd is sad") {
		t.Fatalf("batch %+v", got.Status.Batch)
	}
	l.now = l.now.Add(901 * time.Second)
	got = l.step()
	expectPhase(t, got, api.ArtifactRolloutPaused, api.ArtifactRolloutReasonDeadlineExceeded)
	if !strings.Contains(got.Status.Message, "not written") || !strings.Contains(got.Status.Message, "etcd is sad") || len(got.Status.Batch) != 0 {
		t.Fatalf("message %q batch %+v", got.Status.Message, got.Status.Batch)
	}
	if len(l.children()) != 0 {
		t.Fatal("released past the deadline")
	}
}

// A release recorded with another one in the same batch, whose write failed,
// is not written once the other one rolled back.
func TestArtifactRolloutDoesNotWriteRecordedReleaseAfterFailure(t *testing.T) {
	ro := newRollout(rolloutTemplate(binA))
	ro.Spec.BatchSize = 2
	l := newRolloutLab(t, ro, rolloutSwitch("sw-a", nil), rolloutSwitch("sw-b", nil))
	l.broken["agents-sw-b"] = apierrors.NewInternalError(fmt.Errorf("try again"))
	got := l.step()
	if b := batchSwitches(got); !reflect.DeepEqual(b, []string{"sw-a", "sw-b"}) || l.children()["sw-b"] != nil {
		t.Fatalf("batch %v", b)
	}
	delete(l.broken, "agents-sw-b")
	l.play("sw-a", "RolledBack")
	got = l.step()
	expectPhase(t, got, api.ArtifactRolloutPaused, api.ArtifactRolloutReasonFailed)
	if l.children()["sw-b"] != nil || len(got.Status.Batch) != 0 {
		t.Fatalf("the bad template was written to sw-b after sw-a rolled it back: batch %+v", got.Status.Batch)
	}
}

// A switch that has a SwitchArtifact but no Switch may be anything: it holds
// back every release while its SwitchArtifact is changing.
func TestArtifactRolloutWaitsForSwitchArtifactWithoutSwitch(t *testing.T) {
	ro := newRollout(rolloutTemplate(binA))
	ghost := &api.SwitchArtifact{ObjectMeta: metav1.ObjectMeta{Name: "ghost", Namespace: "elsewhere", Generation: 2},
		Spec: api.SwitchArtifactSpec{SwitchName: "gone", Baseline: "base", ManagementPolicy: "Manage", Files: []api.ArtifactFile{{Slot: "AgentBinary", SHA256: binA}}}}
	l := newRolloutLab(t, ro, ghost, rolloutSwitch("sw-1", nil))
	got := l.step()
	expectPhase(t, got, api.ArtifactRolloutPaused, api.ArtifactRolloutReasonBlocked)
	if !strings.Contains(got.Status.Message, "waits for gone: Switch gone does not exist; delete the SwitchArtifact elsewhere/ghost once the device is gone") || len(l.children()) != 1 {
		t.Fatalf("message %q children %d", got.Status.Message, len(l.children()))
	}
	g := l.children()["gone"]
	g.Status.ObservedGeneration, g.Status.RolledBackGeneration = 2, 2
	if err := l.c.Status().Update(context.Background(), g); err != nil {
		t.Fatal(err)
	}
	if b := batchSwitches(l.step()); !reflect.DeepEqual(b, []string{"sw-1"}) {
		t.Fatalf("batch %v", b)
	}
}

// #211 item 9: the switch's refusal, not only the deadline, is in the status.
// A shared agent TLS Secret is reported the same way.
func TestArtifactRolloutReportsTheRefusalOfTheSwitch(t *testing.T) {
	for _, tc := range []struct{ reason, message string }{
		{"Blocked", "removing owned artifact slots is unsupported"},
		{artifactReasonTLSSecretShared, "agent TLS Secret ns/tls is also declared for switch sw-2 by SwitchArtifact ns/other; each switch needs its own TLS pair"},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			ro := newRollout(rolloutTemplate(binA))
			l := newRolloutLab(t, ro, rolloutSwitch("sw-1", nil), rolloutSwitch("sw-2", nil))
			l.step()
			c := l.children()["sw-1"]
			c.Status.ObservedGeneration = c.Generation
			c.Status.RecoveryPhase = "Unknown"
			meta.SetStatusCondition(&c.Status.Conditions, metav1.Condition{Type: "Ready", Status: metav1.ConditionFalse, Reason: tc.reason, Message: tc.message, ObservedGeneration: c.Generation})
			if err := l.c.Status().Update(context.Background(), c); err != nil {
				t.Fatal(err)
			}
			got := l.step()
			if !strings.Contains(got.Status.Message, tc.message) {
				t.Fatalf("batch message %q does not carry the refusal", got.Status.Message)
			}
			l.now = l.now.Add(time.Hour)
			got = l.step()
			expectPhase(t, got, api.ArtifactRolloutPaused, api.ArtifactRolloutReasonDeadlineExceeded)
			if !strings.Contains(got.Status.Message, tc.message) {
				t.Fatalf("deadline message %q does not carry the refusal", got.Status.Message)
			}
		})
	}
}

// #211 item 5: an invalid spec is reported, and does not end a pause.
func TestArtifactRolloutInvalidSpecIsDegradedAndKeepsThePause(t *testing.T) {
	ro := newRollout(rolloutTemplate(binA))
	l := newRolloutLab(t, ro, rolloutSwitch("sw-1", nil), rolloutSwitch("sw-2", nil))
	l.step()
	l.play("sw-1", "RolledBack")
	got := l.step()
	expectPhase(t, got, api.ArtifactRolloutPaused, api.ArtifactRolloutReasonFailed)
	paused := got.Status.Message

	l.editRollout(func(ro *api.SwitchArtifactRollout) {
		ro.Spec.Selector = metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "fleet", Operator: "Near"}}}
	})
	got = l.step()
	if got.Status.Phase != api.ArtifactRolloutDegraded || !strings.Contains(got.Status.Message, "spec.selector") || !strings.Contains(got.Status.Message, paused) {
		t.Fatalf("invalid spec reported as %s/%s %q", got.Status.Phase, got.Status.Reason, got.Status.Message)
	}
	if got.Status.ObservedGeneration != got.Generation {
		t.Fatalf("observed generation %d of %d", got.Status.ObservedGeneration, got.Generation)
	}

	// Fixed: still paused by the failure, and nothing else is released.
	l.editRollout(func(ro *api.SwitchArtifactRollout) {
		ro.Spec.Selector = metav1.LabelSelector{MatchLabels: map[string]string{"fleet": "yes"}}
	})
	got = l.step()
	expectPhase(t, got, api.ArtifactRolloutPaused, api.ArtifactRolloutReasonFailed)
	if got.Status.Message != paused {
		t.Fatalf("pause message %q, want %q", got.Status.Message, paused)
	}
	if l.children()["sw-2"] != nil {
		t.Fatal("released past the failure after an invalid spec")
	}

	// Not paused: an invalid spec reads InvalidSpec.
	l.editRollout(func(ro *api.SwitchArtifactRollout) { ro.Spec.Resume = "1" })
	if b := batchSwitches(l.step()); !reflect.DeepEqual(b, []string{"sw-2"}) {
		t.Fatalf("batch after resume %v", b)
	}
	l.editRollout(func(ro *api.SwitchArtifactRollout) {
		ro.Spec.SpineSelector = &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "role", Operator: "Near"}}}
	})
	got = l.step()
	expectPhase(t, got, api.ArtifactRolloutDegraded, api.ArtifactRolloutReasonInvalidSpec)
}

// Review of #220, item 7: without CRD validation ratcheting, a rollout that
// breaks a newer schema rule cannot have its status written; an Event says
// why.
func TestArtifactRolloutEmitsAnEventWhenTheStatusIsRejected(t *testing.T) {
	ro := newRollout(rolloutTemplate(binA))
	ro.Spec.SpineSelector = &metav1.LabelSelector{}
	scheme := runtime.NewScheme()
	_ = api.AddToScheme(scheme)
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&api.SwitchArtifactRollout{}).WithObjects(ro).
		WithInterceptorFuncs(interceptor.Funcs{SubResourceUpdate: func(_ context.Context, _ client.Client, _ string, obj client.Object, _ ...client.SubResourceUpdateOption) error {
			return apierrors.NewInvalid(schema.GroupKind{Group: api.GroupVersion.Group, Kind: "SwitchArtifactRollout"}, obj.GetName(), nil)
		}}).Build()
	recorder := events.NewFakeRecorder(10)
	r := &ArtifactRolloutReconciler{Client: c, APIReader: c, Recorder: recorder}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ro)}); err == nil {
		t.Fatal("rejected status write not returned")
	}
	select {
	case e := <-recorder.Events:
		if !strings.Contains(e, "StatusRejected") || !strings.Contains(e, "Warning") {
			t.Fatalf("event %q", e)
		}
	default:
		t.Fatal("no Event for a rejected status write")
	}
}
