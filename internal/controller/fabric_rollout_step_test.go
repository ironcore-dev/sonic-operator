// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apivalidation "k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/yaml"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// stepFixture builds the input of stepRollout by hand, so that a test can
// set up states that are hard to reach through the controllers, such as a
// compile that lands between two steps.
type stepFixture struct {
	t  *testing.T
	in rolloutInput
}

const stepFabric = "unit"

func newStepFixture(t *testing.T, spec api.FabricRollout) *stepFixture {
	return &stepFixture{t: t, in: rolloutInput{
		fabric: stepFabric, spec: &spec, push: true,
		now:     time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC),
		members: map[string]*api.Switch{}, configs: map[string]*api.SwitchConfig{}, peers: map[string][]string{},
		inputs: map[string]string{},
	}}
}

func unitSpec(vrf string) api.SwitchConfigSpec {
	return api.SwitchConfigSpec{VRFs: []api.SwitchConfigVRF{{Name: "Vrf" + vrf}}}
}

func unitRevision(vrf string) string {
	s := unitSpec(vrf)
	return switchConfigRevision(&s)
}

// converged adds a member that applied the SwitchConfig with VRF Old
// and that the compiler compiled against its current inputs.
func (f *stepFixture) converged(name string, labels map[string]string) {
	l := map[string]string{api.FabricLabel: stepFabric}
	for k, v := range labels {
		l[k] = v
	}
	sw := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: l, Generation: 1}}
	sw.Status.SwitchConfigRevision = unitRevision("Old")
	f.in.members[name] = sw
	sc := &api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Name: name, Generation: 2}, Spec: unitSpec("Old")}
	f.in.configs[name] = sc
	f.applied(name)
	f.compiled(name, "inputs-Old")
}

// compiled records that the compiler compiled the switch against inputs,
// which are its current inputs.
func (f *stepFixture) compiled(name, inputs string) {
	f.in.members[name].Status.SwitchConfigInputs = inputs
	f.in.inputs[name] = inputs
}

// changedInputs plays a change of the switch's inputs that the compiler has
// not compiled yet.
func (f *stepFixture) changedInputs(name string) {
	f.in.inputs[name] = f.in.members[name].Status.SwitchConfigInputs + "-changed"
}

func (f *stepFixture) pending(name, vrf string) {
	f.in.members[name].Status.PendingSwitchConfig = &api.PendingSwitchConfig{Revision: unitRevision(vrf), Fabric: stepFabric, Since: metav1.Time{Time: f.in.now.Add(-time.Hour)}}
	f.compiled(name, "inputs-"+vrf)
}

// written plays the compiler writing the released revision: a new
// generation, recorded on the Switch, not sent unless sent is set.
func (f *stepFixture) written(name, vrf string, sent bool) {
	sc := f.in.configs[name]
	sc.Spec = unitSpec(vrf)
	sc.Generation++
	sc.Status.AttemptedGeneration = 0
	if sent {
		sc.Status.AttemptedGeneration = sc.Generation
	}
	sw := f.in.members[name]
	sw.Status.SwitchConfigRevision = unitRevision(vrf)
	sw.Status.PendingSwitchConfig = nil
	f.compiled(name, "inputs-"+vrf)
}

func (f *stepFixture) applied(name string) {
	sc := f.in.configs[name]
	sc.Status.AttemptedGeneration, sc.Status.AppliedGeneration = sc.Generation, sc.Generation
	sc.Status.FailedGeneration = 0
	sc.Status.Conditions = nil
	for _, c := range []string{api.SwitchConfigConditionConfigured, api.SwitchConfigConditionRunning, api.SwitchConfigConditionPersisted} {
		meta.SetStatusCondition(&sc.Status.Conditions, metav1.Condition{Type: c, Status: metav1.ConditionTrue, Reason: "Applied", ObservedGeneration: sc.Generation})
	}
}

func (f *stepFixture) failed(name string) {
	sc := f.in.configs[name]
	sc.Status.AttemptedGeneration, sc.Status.FailedGeneration = sc.Generation, sc.Generation
	sc.Status.Conditions = nil
}

func (f *stepFixture) mlag(a, b string) {
	f.in.peers[a] = append(f.in.peers[a], b)
	f.in.peers[b] = append(f.in.peers[b], a)
}

func (f *stepFixture) step(prev *api.FabricRolloutStatus) *api.FabricRolloutStatus {
	f.t.Helper()
	st, _ := stepRollout(f.in, prev)
	if err := validateRolloutStatus(f.in.spec, st); err != nil {
		f.t.Fatalf("the step produced a status the Fabric CRD rejects, so the status write would fail on every attempt: %v", err)
	}
	return st
}

var (
	fabricSchemaOnce      sync.Once
	fabricSchemaValidator apivalidation.SchemaCreateValidator
	errFabricSchema       error
)

// validateRolloutStatus validates a Fabric carrying the rollout spec and
// status against the schema of the generated Fabric CRD, as kube-apiserver
// does on a status write: every maxItems, maxLength, minimum, maximum and
// enum of status.rollout (CEL rules are not evaluated).
func validateRolloutStatus(spec *api.FabricRollout, st *api.FabricRolloutStatus) error {
	fabricSchemaOnce.Do(func() {
		data, err := os.ReadFile(filepath.Join("..", "..", "config", "crd", "bases", "sonic.k8c.io_fabrics.yaml"))
		if err != nil {
			errFabricSchema = err
			return
		}
		crd := &apiextensionsv1.CustomResourceDefinition{}
		if errFabricSchema = yaml.Unmarshal(data, crd); errFabricSchema != nil {
			return
		}
		internal := &apiextensions.JSONSchemaProps{}
		if errFabricSchema = apiextensionsv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(crd.Spec.Versions[0].Schema.OpenAPIV3Schema, internal, nil); errFabricSchema != nil {
			return
		}
		fabricSchemaValidator, _, errFabricSchema = apivalidation.NewSchemaValidator(internal)
	})
	if errFabricSchema != nil {
		return fmt.Errorf("load the Fabric CRD schema: %w", errFabricSchema)
	}
	fabric := &api.Fabric{TypeMeta: metav1.TypeMeta{APIVersion: api.GroupVersion.String(), Kind: "Fabric"}, ObjectMeta: metav1.ObjectMeta{Name: stepFabric},
		Spec: api.FabricSpec{Rollout: spec}, Status: api.FabricStatus{Rollout: st}}
	obj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(fabric)
	if err != nil {
		return err
	}
	if errs := apivalidation.ValidateCustomResource(nil, obj, fabricSchemaValidator); len(errs) > 0 {
		return errs.ToAggregate()
	}
	return nil
}

func TestRolloutWaitsForEarlierStagesToBeCompiled(t *testing.T) {
	f := newStepFixture(t, api.FabricRollout{Stages: []api.FabricRolloutStage{
		{Name: "canary", Selector: metav1.LabelSelector{MatchLabels: map[string]string{"canary": "true"}}},
	}})
	f.converged("a-canary", map[string]string{"canary": "true"})
	f.converged("z-leaf", nil)
	f.pending("z-leaf", "New")
	f.changedInputs("a-canary") // the change reached the canary's objects, not yet its compile

	st := f.step(&api.FabricRolloutStatus{})
	if len(st.Batch) != 0 {
		t.Fatalf("released %v before the canary stage was compiled", releaseNames(st.Batch))
	}
	if st.Phase != api.FabricRolloutProgressing || st.Reason != api.FabricRolloutReasonWaitingForCompile || !strings.Contains(st.Message, "a-canary") {
		t.Fatalf("want Progressing/%s naming a-canary, got %s/%s: %s", api.FabricRolloutReasonWaitingForCompile, st.Phase, st.Reason, st.Message)
	}

	// compiling the canary without a change for it: the leaf may go.
	f.compiled("a-canary", "inputs-Old")
	if st = f.step(st); !slices.Equal(releaseNames(st.Batch), []string{"z-leaf"}) {
		t.Fatalf("want batch [z-leaf] once the canary is compiled without a change, got %v (%s)", releaseNames(st.Batch), st.Message)
	}

	// compiling the canary with a change: the canary goes first.
	g := newStepFixture(t, *f.in.spec)
	g.converged("a-canary", map[string]string{"canary": "true"})
	g.converged("z-leaf", nil)
	g.pending("z-leaf", "New")
	g.pending("a-canary", "New")
	if st = g.step(&api.FabricRolloutStatus{}); !slices.Equal(releaseNames(st.Batch), []string{"a-canary"}) {
		t.Fatalf("want batch [a-canary], got %v", releaseNames(st.Batch))
	}

	// a later stage that is not compiled does not hold back an earlier one.
	h := newStepFixture(t, *f.in.spec)
	h.converged("a-canary", map[string]string{"canary": "true"})
	h.converged("z-leaf", nil)
	h.pending("a-canary", "New")
	h.changedInputs("z-leaf")
	if st = h.step(&api.FabricRolloutStatus{}); !slices.Equal(releaseNames(st.Batch), []string{"a-canary"}) {
		t.Fatalf("want batch [a-canary] while only a later stage waits for the compiler, got %v (%s)", releaseNames(st.Batch), st.Message)
	}

	// nothing pending, but a switch not compiled: not Complete.
	k := newStepFixture(t, api.FabricRollout{})
	k.converged("a", nil)
	k.changedInputs("a")
	if st = k.step(&api.FabricRolloutStatus{}); st.Phase == api.FabricRolloutComplete {
		t.Fatalf("a switch the compiler has not compiled against its current inputs is not Complete: %s", st.Message)
	}
}

func TestRolloutSettlesBeforeReleasing(t *testing.T) {
	f := newStepFixture(t, api.FabricRollout{SettleSeconds: ptrTo(int32(10))})
	f.converged("a", nil)
	f.pending("a", "New")
	f.in.members["a"].Status.PendingSwitchConfig.Since = metav1.Time{Time: f.in.now.Add(-3 * time.Second)}
	st, requeue := stepRollout(f.in, &api.FabricRolloutStatus{})
	if err := validateRolloutStatus(f.in.spec, st); err != nil {
		t.Fatal(err)
	}
	if len(st.Batch) != 0 || st.Reason != api.FabricRolloutReasonSettling {
		t.Fatalf("want no batch with reason %s, got %v %s: %s", api.FabricRolloutReasonSettling, releaseNames(st.Batch), st.Reason, st.Message)
	}
	if requeue < 7*time.Second || requeue > 8*time.Second {
		t.Fatalf("want a requeue when the settle period ends, got %s", requeue)
	}
	f.in.now = f.in.now.Add(7 * time.Second)
	if st = f.step(st); !slices.Equal(releaseNames(st.Batch), []string{"a"}) {
		t.Fatalf("want batch [a] after the settle period, got %v (%s)", releaseNames(st.Batch), st.Message)
	}
	f.in.spec.SettleSeconds = ptrTo(int32(0))
	f.in.now = f.in.now.Add(-7 * time.Second)
	if st = f.step(&api.FabricRolloutStatus{}); len(st.Batch) != 1 {
		t.Fatalf("settleSeconds 0 releases at once, got %v", releaseNames(st.Batch))
	}
}

func TestRolloutKeepsMLAGPeerOfAnUnconvergedSwitch(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(f *stepFixture, prev *api.FabricRolloutStatus)
	}{
		{"stalled", func(f *stepFixture, prev *api.FabricRolloutStatus) {
			f.written("a", "New", true)
			prev.Stalled = []string{"a"}
		}},
		{"unconverged and not listed", func(f *stepFixture, _ *api.FabricRolloutStatus) {
			f.written("a", "New", true)
		}},
		{"failed", func(f *stepFixture, prev *api.FabricRolloutStatus) {
			f.written("a", "New", true)
			f.failed("a")
			prev.Failed = []api.FabricRolloutRelease{{Switch: "a", Revision: unitRevision("New")}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStepFixture(t, api.FabricRollout{PauseOnFailure: ptrTo(false)})
			f.converged("a", nil)
			f.converged("b", nil)
			f.converged("c", nil)
			f.mlag("a", "b")
			prev := &api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing, ObservedResume: "r"}
			tc.setup(f, prev)
			f.pending("b", "New")
			st := f.step(prev)
			if len(st.Batch) != 0 {
				t.Fatalf("released %v while its MLAG peer a has not applied its revision", releaseNames(st.Batch))
			}
			if !strings.Contains(st.Message, "b") || !strings.Contains(st.Message, "a") || st.Reason != api.FabricRolloutReasonBlocked {
				t.Fatalf("want reason %s naming b and its peer a, got %s: %s", api.FabricRolloutReasonBlocked, st.Reason, st.Message)
			}
			// releasing b once a converged.
			f.in.configs["a"].Status.FailedGeneration = 0
			f.applied("a")
			if st = f.step(st); !slices.Equal(releaseNames(st.Batch), []string{"b"}) {
				t.Fatalf("want batch [b] once a converged, got %v (%s)", releaseNames(st.Batch), st.Message)
			}
		})
	}
}

func TestRolloutKeepsSpinesWhileAnotherSpineIsUnconverged(t *testing.T) {
	f := newStepFixture(t, api.FabricRollout{SpineSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"role": "spine"}}})
	spine := map[string]string{"role": "spine"}
	f.converged("spine-1", spine)
	f.converged("spine-2", spine)
	f.converged("leaf", nil)
	f.written("spine-1", "New", true)
	f.pending("spine-2", "New")
	f.pending("leaf", "New")
	prev := &api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing, Stalled: []string{"spine-1"}}
	st := f.step(prev)
	if slices.Contains(releaseNames(st.Batch), "spine-2") {
		t.Fatalf("released spine-2 while spine-1 is stalled: %v", releaseNames(st.Batch))
	}
	f.in.spec.BatchSize = 2
	if st = f.step(prev); !slices.Equal(releaseNames(st.Batch), []string{"leaf"}) {
		t.Fatalf("want batch [leaf], got %v (%s)", releaseNames(st.Batch), st.Message)
	}
}

func TestRolloutAbortHoldsEverythingUntilResume(t *testing.T) {
	f := newStepFixture(t, api.FabricRollout{})
	f.converged("a", nil)
	f.converged("b", nil)
	f.converged("c", nil)
	f.pending("a", "New")
	f.in.spec.Abort = "stop"
	st := f.step(&api.FabricRolloutStatus{})
	if st.Phase != api.FabricRolloutAborted || len(st.Batch) != 0 {
		t.Fatalf("want Aborted without a batch, got %s %v", st.Phase, releaseNames(st.Batch))
	}

	// The same change compiled for b after the abort, and a newer change
	// for c, are held as well.
	f.pending("b", "New")
	f.pending("c", "Other")
	for range 3 {
		st = f.step(st)
		if st.Phase != api.FabricRolloutAborted || len(st.Batch) != 0 {
			t.Fatalf("an abort holds every revision until a resume; got %s %v (%s)", st.Phase, releaseNames(st.Batch), st.Message)
		}
	}

	f.in.spec.Resume = "go"
	if st = f.step(st); !slices.Equal(releaseNames(st.Batch), []string{"a"}) || st.Phase != api.FabricRolloutProgressing {
		t.Fatalf("want batch [a] after the resume, got %s %v", st.Phase, releaseNames(st.Batch))
	}
}

func TestRolloutAbortWithNothingPendingIsVisible(t *testing.T) {
	f := newStepFixture(t, api.FabricRollout{Abort: "stop"})
	f.converged("a", nil)
	st := f.step(&api.FabricRolloutStatus{})
	if st.Phase != api.FabricRolloutAborted || st.Reason != api.FabricRolloutReasonAborted {
		t.Fatalf("want Aborted, got %s/%s: %s", st.Phase, st.Reason, st.Message)
	}
	if st = f.step(st); st.Phase != api.FabricRolloutAborted {
		t.Fatalf("the abort stays visible until a resume, got %s", st.Phase)
	}
}

func TestRolloutPausesWhenAStalledSwitchFails(t *testing.T) {
	f := newStepFixture(t, api.FabricRollout{})
	f.converged("a", nil)
	f.converged("b", nil)
	f.written("a", "New", true)
	f.pending("b", "New")
	// a passed the deadline and the operator resumed past it.
	prev := &api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing, Stalled: []string{"a"}, ObservedResume: "1", BatchNumber: 1}
	f.failed("a")
	st := f.step(prev)
	if st.Phase != api.FabricRolloutPaused || st.Reason != api.FabricRolloutReasonFailed || len(st.Batch) != 0 {
		t.Fatalf("want Paused/Failed without a batch, got %s/%s %v: %s", st.Phase, st.Reason, releaseNames(st.Batch), st.Message)
	}
	if !strings.Contains(st.Message, "a") {
		t.Fatalf("the message names the failed switch: %s", st.Message)
	}
	f.in.spec.Resume = "2"
	if st = f.step(st); !slices.Equal(releaseNames(st.Batch), []string{"b"}) {
		t.Fatalf("want batch [b] after the resume, got %s/%s %v", st.Phase, st.Reason, releaseNames(st.Batch))
	}
	f.applied("b")
	f.written("b", "New", true)
	f.applied("b")
	if st = f.step(st); st.Phase == api.FabricRolloutPaused {
		t.Fatalf("a failure the operator resumed past does not pause again: %s", st.Message)
	}
}

func TestRolloutTracksAReleaseSentWhileItLeftTheBatch(t *testing.T) {
	f := newStepFixture(t, api.FabricRollout{})
	f.converged("s", nil)
	f.converged("t", nil)
	f.mlag("s", "t")
	f.written("s", "R1", false)
	f.pending("s", "R2")
	f.compiled("s", "inputs-R2")
	prev := &api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing, BatchNumber: 1, Batch: []api.FabricRolloutRelease{{Switch: "s", Revision: unitRevision("R1")}}, BatchStartedAt: &metav1.Time{Time: f.in.now}}
	st := f.step(prev)
	if inBatch(st, "s") && st.Batch[0].Revision == unitRevision("R1") {
		t.Fatalf("an unsent superseded revision leaves the batch")
	}

	// The change is reverted to R1, and a compile that read the Fabric
	// before s left the batch sends R1.
	f.in.members["s"].Status.PendingSwitchConfig = nil
	f.compiled("s", "inputs-R1")
	f.in.configs["s"].Status.AttemptedGeneration = f.in.configs["s"].Generation
	f.pending("t", "R2")
	st = f.step(&api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing, BatchNumber: st.BatchNumber})
	if !slices.Contains(st.Stalled, "s") {
		t.Fatalf("the rollout keeps tracking s, which has not applied the revision it was sent: stalled %v (%s)", st.Stalled, st.Message)
	}
	if st.Phase == api.FabricRolloutComplete || len(st.Batch) != 0 {
		t.Fatalf("want s's MLAG peer t held while s has not converged, got %s %v", st.Phase, releaseNames(st.Batch))
	}
}

func TestRolloutBoundsTheStalledList(t *testing.T) {
	f := newStepFixture(t, api.FabricRollout{BatchSize: 10, ProgressDeadlineSeconds: 1})
	prev := &api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing, BatchNumber: 1, BatchStartedAt: &metav1.Time{Time: f.in.now.Add(-time.Hour)}}
	for i := range maxStalledListed + 10 {
		name := fmt.Sprintf("s-%04d", i)
		f.converged(name, nil)
		f.written(name, "New", true)
		if i < maxStalledListed {
			prev.Stalled = append(prev.Stalled, name)
		} else {
			prev.Batch = append(prev.Batch, api.FabricRolloutRelease{Switch: name, Revision: unitRevision("New")})
		}
	}
	st := f.step(prev)
	if len(st.Stalled) > maxStalledListed {
		t.Fatalf("stalled lists %d switches, more than %d", len(st.Stalled), maxStalledListed)
	}
	if st.StalledNotListed != 10 {
		t.Fatalf("want 10 stalled switches not listed, got %d", st.StalledNotListed)
	}
	for _, r := range prev.Batch {
		if !slices.Contains(st.Stalled, r.Switch) {
			t.Fatalf("a switch of the batch that passed the deadline is listed first: %s is missing", r.Switch)
		}
	}
	f.in.spec.Resume = "go"
	if st = f.step(st); len(st.Batch) != 0 || st.StalledNotListed != 10 || !strings.Contains(st.Message, "10 more not listed") {
		t.Fatalf("want no batch and 10 switches not listed after the resume, got %v %d: %s", releaseNames(st.Batch), st.StalledNotListed, st.Message)
	}
}

func TestCompileInputsDigest(t *testing.T) {
	vrf := func(name string, generation int64) compileSource {
		return compileSource{Kind: "VRF", Obj: &api.SwitchVRF{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID("uid-" + name), Generation: generation}}}
	}
	a, b := vrf("a", 1), vrf("b", 1)
	base := compileInputs(1, []compileSource{a, b})
	if compileInputs(1, []compileSource{b, a}) != base {
		t.Fatal("the digest depends on the order of the sources")
	}
	for name, other := range map[string]string{
		"generation":     compileInputs(1, []compileSource{vrf("a", 2), b}),
		"removed object": compileInputs(1, []compileSource{a}),
		"schema version": compileInputs(2, []compileSource{a, b}),
	} {
		if other == base {
			t.Fatalf("a change of the %s does not change the digest", name)
		}
	}
	status := a.Obj.DeepCopyObject().(*api.SwitchVRF)
	status.Status.Conditions = []metav1.Condition{{Type: ConditionCompiled, Status: metav1.ConditionTrue}}
	status.ResourceVersion = "42"
	if compileInputs(1, []compileSource{{Kind: "VRF", Obj: status}, b}) != base {
		t.Fatal("the compiler's own status writes on a source change the digest")
	}
	admin := &api.SwitchInterface{ObjectMeta: metav1.ObjectMeta{Name: "p", Annotations: map[string]string{interfaceManageAdminAnnotation: "true"}}}
	if compileInputs(1, []compileSource{{Kind: "Port", Obj: admin}}) == compileInputs(1, []compileSource{{Kind: "Port", Obj: &api.SwitchInterface{ObjectMeta: metav1.ObjectMeta{Name: "p"}}}}) {
		t.Fatal("the manage-admin-state annotation, which the compiler reads, does not change the digest")
	}
}
