// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// The tests in this file cover the release rule for MLAG pairs and spines:
// never two members of a pair, and never two spines, change at the same
// time; the one unsettled member whose newer revision is pending is released
// first, whatever its stage; and an unsettled member without a newer
// revision holds back the others with a message that says what clears it.

var canaryStage = api.FabricRolloutStage{Name: "canary", Selector: metav1.LabelSelector{MatchLabels: map[string]string{"canary": "true"}}}

// stepUntilBatch steps the rollout up to five times and returns the first
// status with a batch.
func (f *stepFixture) stepUntilBatch(st *api.FabricRolloutStatus) *api.FabricRolloutStatus {
	f.t.Helper()
	for range 5 {
		st = f.step(st)
		if len(st.Batch) > 0 {
			return st
		}
	}
	f.t.Fatalf("no batch is ever released: %s/%s: %s", st.Phase, st.Reason, st.Message)
	return nil
}

// An MLAG pair split across stages: the canary leaf-1a, and leaf-1b in a
// later stage. leaf-1b rolled back R1 or never applied it, the operator
// resumed past it, and a fix is compiled for both. The canary must wait for
// its peer, and the compiler holds the peer's fix until it is released, so
// the peer goes first although its stage comes later.
func TestRolloutReleasesTheUnsettledMLAGPeerOfAnEarlierStageFirst(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(f *stepFixture) *api.FabricRolloutStatus
	}{
		{"failed", func(f *stepFixture) *api.FabricRolloutStatus {
			f.written("leaf-1b", "R1", true)
			f.failed("leaf-1b")
			prev := &api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing,
				Failed: []api.FabricRolloutRelease{{Switch: "leaf-1b", Revision: unitRevision("R1")}}}
			return f.step(prev)
		}},
		{"stalled", func(f *stepFixture) *api.FabricRolloutStatus {
			f.written("leaf-1b", "R1", true) // sent, never applied (unreachable)
			return &api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing, Stalled: []string{"leaf-1b"}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStepFixture(t, api.FabricRollout{BatchSize: 2, Stages: []api.FabricRolloutStage{canaryStage}})
			f.converged("leaf-1a", map[string]string{"canary": "true"})
			f.converged("leaf-1b", nil)
			f.mlag("leaf-1a", "leaf-1b")
			prev := tc.setup(f)

			f.pending("leaf-1a", "Fix")
			f.pending("leaf-1b", "Fix")
			st := f.stepUntilBatch(prev)
			if len(st.Batch) != 1 || !containsRelease(st.Batch, "leaf-1b", unitRevision("Fix")) {
				t.Fatalf("want the unsettled peer leaf-1b released alone first, got %v", releaseNames(st.Batch))
			}

			// The canary follows once its peer applied the fix.
			f.written("leaf-1b", "Fix", true)
			f.applied("leaf-1b")
			if st = f.step(st); !slices.Equal(releaseNames(st.Batch), []string{"leaf-1a"}) {
				t.Fatalf("want batch [leaf-1a] once leaf-1b applied its fix, got %v (%s/%s: %s)", releaseNames(st.Batch), st.Phase, st.Reason, st.Message)
			}
		})
	}
}

// Spines split across stages: a canary spine and a spine in the last stage
// that rolled back. The fix goes to the spine that rolled back first.
func TestRolloutReleasesTheUnsettledSpineOfALaterStageFirst(t *testing.T) {
	spine := map[string]string{"role": "spine"}
	f := newStepFixture(t, api.FabricRollout{
		Stages:        []api.FabricRolloutStage{canaryStage},
		SpineSelector: &metav1.LabelSelector{MatchLabels: spine},
	})
	f.converged("spine-1", map[string]string{"canary": "true", "role": "spine"})
	f.converged("spine-2", spine)
	f.written("spine-2", "R1", true)
	f.failed("spine-2")
	prev := &api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing,
		Failed: []api.FabricRolloutRelease{{Switch: "spine-2", Revision: unitRevision("R1")}}}
	f.pending("spine-1", "Fix")
	f.pending("spine-2", "Fix")
	st := f.stepUntilBatch(prev)
	if !slices.Equal(releaseNames(st.Batch), []string{"spine-2"}) {
		t.Fatalf("want the unsettled spine-2 released first, got %v", releaseNames(st.Batch))
	}
}

// Two spines, both unconverged: spine-1 rolled back R1 and a fix is pending
// for it; spine-2 was sent R1 and has not applied it, with nothing newer
// pending. Releasing spine-1 would change it while spine-2 may still be
// changing, so neither goes, and the message says what clears it.
func TestRolloutKeepsASpineWhileAnotherSpineIsUnsettledWithoutAFix(t *testing.T) {
	spine := map[string]string{"role": "spine"}
	f := newStepFixture(t, api.FabricRollout{SpineSelector: &metav1.LabelSelector{MatchLabels: spine}})
	f.converged("spine-1", spine)
	f.converged("spine-2", spine)
	f.written("spine-1", "R1", true)
	f.failed("spine-1")
	f.written("spine-2", "R1", true) // sent, not applied
	prev := &api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing, Stalled: []string{"spine-2"},
		Failed: []api.FabricRolloutRelease{{Switch: "spine-1", Revision: unitRevision("R1")}}}
	f.pending("spine-1", "Fix")
	st := f.step(prev)
	if containsRelease(st.Batch, "spine-1", unitRevision("Fix")) {
		t.Fatalf("released spine-1 while spine-2 is stalled: batch %v, %s/%s: %s", releaseNames(st.Batch), st.Phase, st.Reason, st.Message)
	}
	if st.Phase != api.FabricRolloutPaused || st.Reason != api.FabricRolloutReasonBlocked {
		t.Fatalf("want Paused/%s, got %s/%s: %s", api.FabricRolloutReasonBlocked, st.Phase, st.Reason, st.Message)
	}
	for _, want := range []string{"spine-1", "spine spine-2 is stalled", "no newer revision is pending for it", "applies its revision", "a newer revision is compiled"} {
		if !strings.Contains(st.Message, want) {
			t.Fatalf("the message must contain %q: %s", want, st.Message)
		}
	}

	// A fix compiled for spine-2 as well: both are unsettled and both have
	// a fix pending, so they are repaired one at a time. spine-2 was sent R1
	// and may still be applying it, so it goes first: releasing its fix
	// changes nothing else, while spine-1 would change next to it.
	f.pending("spine-2", "Fix")
	if st = f.step(st); !slices.Equal(releaseNames(st.Batch), []string{"spine-2"}) {
		t.Fatalf("want batch [spine-2], got %v (%s/%s: %s)", releaseNames(st.Batch), st.Phase, st.Reason, st.Message)
	}
}

// Both members of a group unsettled and both with a fix pending: the
// rollout releases them one at a time, in name order, however large the
// batch, and the second only after the first converged.
func TestRolloutRepairsUnsettledPeersOneAtATime(t *testing.T) {
	spine := map[string]string{"role": "spine"}
	for _, tc := range []struct {
		name  string
		setup func(f *stepFixture)
	}{
		{"MLAG pair", func(f *stepFixture) {
			f.converged("x-1", nil)
			f.converged("x-2", nil)
			f.mlag("x-1", "x-2")
		}},
		{"spines", func(f *stepFixture) {
			f.converged("x-1", spine)
			f.converged("x-2", spine)
		}},
	} {
		for _, kind := range []string{"failed", "stalled"} {
			t.Run(tc.name+"/"+kind, func(t *testing.T) {
				f := newStepFixture(t, api.FabricRollout{BatchSize: 4, SpineSelector: &metav1.LabelSelector{MatchLabels: spine}})
				tc.setup(f)
				prev := &api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing}
				for _, name := range []string{"x-2", "x-1"} {
					f.written(name, "R1", true)
					if kind == "failed" {
						f.failed(name)
						prev.Failed = append(prev.Failed, api.FabricRolloutRelease{Switch: name, Revision: unitRevision("R1")})
					} else {
						prev.Stalled = append(prev.Stalled, name)
					}
					f.pending(name, "Fix")
				}
				st := f.step(prev)
				if !slices.Equal(releaseNames(st.Batch), []string{"x-1"}) {
					t.Fatalf("want batch [x-1] alone, got %v (%s/%s: %s)", releaseNames(st.Batch), st.Phase, st.Reason, st.Message)
				}
				f.written("x-1", "Fix", true)
				if st = f.step(st); len(st.Batch) != 1 || st.Batch[0].Switch != "x-1" {
					t.Fatalf("want x-1 to stay the only switch released until it converged, got %v", releaseNames(st.Batch))
				}
				f.applied("x-1")
				if st = f.step(st); !slices.Equal(releaseNames(st.Batch), []string{"x-2"}) {
					t.Fatalf("want batch [x-2] once x-1 converged, got %v (%s/%s: %s)", releaseNames(st.Batch), st.Phase, st.Reason, st.Message)
				}
			})
		}
	}
}

// A later-stage MLAG peer that rolled back with no fix pending holds back
// the canary, with a message that says what the operator can do; once a fix
// is compiled for the peer, the peer goes first.
func TestRolloutBlocksOnAnUnsettledPeerWithoutAFix(t *testing.T) {
	f := newStepFixture(t, api.FabricRollout{Stages: []api.FabricRolloutStage{canaryStage}})
	f.converged("leaf-1a", map[string]string{"canary": "true"})
	f.converged("leaf-1b", nil)
	f.mlag("leaf-1a", "leaf-1b")
	f.written("leaf-1b", "R1", true)
	f.failed("leaf-1b")
	prev := &api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing,
		Failed: []api.FabricRolloutRelease{{Switch: "leaf-1b", Revision: unitRevision("R1")}}}
	f.pending("leaf-1a", "Fix")
	st := f.step(prev)
	if len(st.Batch) != 0 {
		t.Fatalf("released %v while the MLAG peer leaf-1b rolled back with no fix pending", releaseNames(st.Batch))
	}
	if st.Phase != api.FabricRolloutPaused || st.Reason != api.FabricRolloutReasonBlocked {
		t.Fatalf("want Paused/%s, got %s/%s: %s", api.FabricRolloutReasonBlocked, st.Phase, st.Reason, st.Message)
	}
	for _, want := range []string{"leaf-1a (MLAG peer leaf-1b rolled back its revision, and no newer revision is pending for it)", "a newer revision is compiled"} {
		if !strings.Contains(st.Message, want) {
			t.Fatalf("the message must contain %q: %s", want, st.Message)
		}
	}
	if strings.Contains(st.Message, "by itself") {
		t.Fatalf("the message must not promise that the block clears by itself: %s", st.Message)
	}

	f.pending("leaf-1b", "Fix")
	if st = f.step(st); !slices.Equal(releaseNames(st.Batch), []string{"leaf-1b"}) {
		t.Fatalf("want batch [leaf-1b] once a fix is compiled for it, got %v (%s/%s: %s)", releaseNames(st.Batch), st.Phase, st.Reason, st.Message)
	}
}

// A repair released ahead of its stage is only the switch that holds back
// the current stage: an unrelated switch of a later stage that rolled back
// waits for its stage.
func TestRolloutKeepsStageOrderForUnrelatedRepairs(t *testing.T) {
	f := newStepFixture(t, api.FabricRollout{BatchSize: 4, Stages: []api.FabricRolloutStage{canaryStage}})
	f.converged("a-canary", map[string]string{"canary": "true"})
	f.converged("z-leaf", nil)
	f.written("z-leaf", "R1", true)
	f.failed("z-leaf")
	prev := &api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing,
		Failed: []api.FabricRolloutRelease{{Switch: "z-leaf", Revision: unitRevision("R1")}}}
	f.pending("a-canary", "Fix")
	f.pending("z-leaf", "Fix")
	if st := f.step(prev); !slices.Equal(releaseNames(st.Batch), []string{"a-canary"}) {
		t.Fatalf("want batch [a-canary], got %v (%s/%s: %s)", releaseNames(st.Batch), st.Phase, st.Reason, st.Message)
	}
}

// status.rollout.failed is bounded like stalled: the failures that do not
// fit are counted, and a growing count pauses the rollout like a new
// failure; a resume continues past them.
func TestRolloutBoundsTheFailedList(t *testing.T) {
	// A listed failure is up to a 253-character switch name and a
	// 16-character revision: the list must stay far below the 1.5 MiB
	// object limit of etcd, next to stalled and batch.
	if size := maxFailedListed * (253 + 16 + 32); size > 256<<10 {
		t.Fatalf("status.rollout.failed may take %d bytes", size)
	}
	f := newStepFixture(t, api.FabricRollout{})
	prev := &api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing, BatchNumber: 1, ObservedResume: "r0"}
	for i := range maxFailedListed + 10 {
		name := fmt.Sprintf("s-%04d", i)
		f.converged(name, nil)
		f.written(name, "New", true)
		f.failed(name)
	}
	st := f.step(prev)
	if len(st.Failed) != maxFailedListed || st.FailedNotListed != 10 {
		t.Fatalf("want %d failures listed and 10 counted, got %d and %d", maxFailedListed, len(st.Failed), st.FailedNotListed)
	}
	if st.Phase != api.FabricRolloutPaused || st.Reason != api.FabricRolloutReasonFailed || !strings.Contains(st.Message, "and 10 more not listed") {
		t.Fatalf("want Paused/Failed counting the failures not listed, got %s/%s: %s", st.Phase, st.Reason, st.Message)
	}

	f.in.spec.Resume = "r1"
	if st = f.step(st); st.Phase == api.FabricRolloutPaused {
		t.Fatalf("a resume continues past failures that are only counted: %s/%s: %s", st.Phase, st.Reason, st.Message)
	}
	if st = f.step(st); st.Phase == api.FabricRolloutPaused {
		t.Fatalf("failures resumed past do not pause again: %s/%s: %s", st.Phase, st.Reason, st.Message)
	}

	// One more switch rolls back: the count grows, and the rollout pauses.
	f.converged("t-new", nil)
	f.written("t-new", "New", true)
	f.failed("t-new")
	if st = f.step(st); st.Reason != api.FabricRolloutReasonFailed || st.FailedNotListed != 11 {
		t.Fatalf("want Paused/Failed with 11 failures not listed after a new failure, got %s/%s (%d): %s", st.Phase, st.Reason, st.FailedNotListed, st.Message)
	}

	// A status written with more entries than the list holds is cut down.
	g := newStepFixture(t, api.FabricRollout{})
	over := &api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing}
	for i := range maxFailedListed + 3 {
		name := fmt.Sprintf("s-%04d", i)
		g.converged(name, nil)
		g.written(name, "New", true)
		g.failed(name)
		over.Failed = append(over.Failed, api.FabricRolloutRelease{Switch: name, Revision: unitRevision("New")})
	}
	if st = g.step(over); len(st.Failed) != maxFailedListed || st.FailedNotListed != 3 {
		t.Fatalf("want %d listed and 3 counted, got %d and %d", maxFailedListed, len(st.Failed), st.FailedNotListed)
	}
}

// A failure is forgotten when its switch leaves the fabric. A switch that
// rejoins still carrying the rolled-back revision is reported again, as any
// member with a new failure: the rollout pauses once more.
func TestRolloutReportsAFailedSwitchAgainWhenItRejoins(t *testing.T) {
	f := newStepFixture(t, api.FabricRollout{})
	f.converged("a", nil)
	f.written("a", "New", true)
	f.failed("a")
	prev := &api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing, ObservedResume: "r0",
		Failed: []api.FabricRolloutRelease{{Switch: "a", Revision: unitRevision("New")}}}
	st := f.step(prev)
	if st.Phase == api.FabricRolloutPaused {
		t.Fatalf("a failure already recorded does not pause: %s", st.Message)
	}
	sw, sc := f.in.members["a"], f.in.configs["a"]
	delete(f.in.members, "a")
	delete(f.in.configs, "a")
	if st = f.step(st); len(st.Failed) != 0 {
		t.Fatalf("want the failure of a departed switch forgotten, got %v", st.Failed)
	}
	f.in.members["a"], f.in.configs["a"] = sw, sc
	if st = f.step(st); st.Phase != api.FabricRolloutPaused || st.Reason != api.FabricRolloutReasonFailed {
		t.Fatalf("want Paused/Failed when a switch rejoins with a rolled-back revision, got %s/%s: %s", st.Phase, st.Reason, st.Message)
	}
}

// A repair released ahead of its stage passes the compile gate like its
// stage: canary leaf-1a and the later-stage leaf-1b are an MLAG pair,
// leaf-1b rolled back R1 and a revision is pending for both, but leaf-1b's
// inputs changed again (the operator reverted the bad change) and the
// compiler has not compiled it since. Its pending revision is stale, so the
// rollout waits for the compiler and names leaf-1b, and releases neither
// leaf-1b's stale revision nor anything of its group meanwhile.
func TestRolloutReleasesARepairAheadOfItsStageOnlyOnceCompiled(t *testing.T) {
	f := newStepFixture(t, api.FabricRollout{BatchSize: 2, Stages: []api.FabricRolloutStage{canaryStage}})
	f.converged("leaf-1a", map[string]string{"canary": "true"})
	f.converged("leaf-1b", nil)
	f.mlag("leaf-1a", "leaf-1b")
	f.written("leaf-1b", "R1", true)
	f.failed("leaf-1b")
	prev := &api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing,
		Failed: []api.FabricRolloutRelease{{Switch: "leaf-1b", Revision: unitRevision("R1")}}}
	f.pending("leaf-1a", "Fix")
	f.pending("leaf-1b", "R1plusX")
	f.changedInputs("leaf-1b") // its inputs changed again; not compiled yet
	st := f.step(prev)
	if len(st.Batch) != 0 {
		t.Fatalf("released %v while leaf-1b's held revision was compiled from outdated inputs (compile gate skipped): %s/%s: %s", releaseNames(st.Batch), st.Phase, st.Reason, st.Message)
	}
	if st.Phase != api.FabricRolloutProgressing || st.Reason != api.FabricRolloutReasonWaitingForCompile || !strings.Contains(st.Message, "leaf-1b") {
		t.Fatalf("want Progressing/%s naming leaf-1b, got %s/%s: %s", api.FabricRolloutReasonWaitingForCompile, st.Phase, st.Reason, st.Message)
	}

	// Compiled against the current inputs, the repair goes first.
	f.pending("leaf-1b", "Fix")
	if st = f.step(st); !slices.Equal(st.Batch, []api.FabricRolloutRelease{{Switch: "leaf-1b", Revision: unitRevision("Fix")}}) {
		t.Fatalf("want batch [leaf-1b] with its current revision once compiled, got %v (%s/%s: %s)", st.Batch, st.Phase, st.Reason, st.Message)
	}
}

// When a switch waits for an unsettled peer whose own release is blocked
// elsewhere, the message says so, instead of saying that the peer's newer
// revision is released first.
func TestRolloutBlockedMessageNamesAPeerWhoseReleaseIsBlockedToo(t *testing.T) {
	spine := map[string]string{"role": "spine"}
	f := newStepFixture(t, api.FabricRollout{BatchSize: 2, Stages: []api.FabricRolloutStage{canaryStage},
		SpineSelector: &metav1.LabelSelector{MatchLabels: spine}})
	f.converged("a", map[string]string{"canary": "true"})
	f.converged("b", spine)
	f.converged("c", spine)
	f.mlag("a", "b")
	f.written("b", "R1", true)
	f.failed("b")
	f.written("c", "R1", true) // sent, not applied, no fix pending
	prev := &api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing, Stalled: []string{"c"},
		Failed: []api.FabricRolloutRelease{{Switch: "b", Revision: unitRevision("R1")}}}
	f.pending("a", "Fix")
	f.pending("b", "Fix")
	st := f.step(prev)
	if len(st.Batch) != 0 || st.Reason != api.FabricRolloutReasonBlocked {
		t.Fatalf("want no batch and reason %s, got %v %s/%s: %s", api.FabricRolloutReasonBlocked, releaseNames(st.Batch), st.Phase, st.Reason, st.Message)
	}
	if strings.Contains(st.Message, "is released first") {
		t.Fatalf("the message says b's revision is released first, but b's release is blocked: %s", st.Message)
	}
	for _, want := range []string{"a (MLAG peer b rolled back its revision; its newer revision must be released first, and its release waits as well, see b)", "b (spine c is stalled, and no newer revision is pending for it)"} {
		if !strings.Contains(st.Message, want) {
			t.Fatalf("the message must contain %q: %s", want, st.Message)
		}
	}
}

// Three spines in three stages, two of which rolled back: the repairs go
// first, one spine at a time, then the canary spine, then the rest.
func TestRolloutRepairsSpinesAcrossThreeStagesOneAtATime(t *testing.T) {
	spine := map[string]string{"role": "spine"}
	f := newStepFixture(t, api.FabricRollout{BatchSize: 5,
		Stages:        []api.FabricRolloutStage{canaryStage, {Name: "mid", Selector: metav1.LabelSelector{MatchLabels: map[string]string{"mid": "true"}}}},
		SpineSelector: &metav1.LabelSelector{MatchLabels: spine}})
	f.converged("spine-1", map[string]string{"canary": "true", "role": "spine"})
	f.converged("spine-2", map[string]string{"mid": "true", "role": "spine"})
	f.converged("spine-3", spine)
	f.converged("leaf-1", map[string]string{"canary": "true"})
	f.converged("leaf-9", nil)
	prev := &api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing}
	for _, s := range []string{"spine-3", "spine-2"} {
		f.written(s, "R1", true)
		f.failed(s)
		prev.Failed = append(prev.Failed, api.FabricRolloutRelease{Switch: s, Revision: unitRevision("R1")})
	}
	for _, s := range []string{"spine-1", "spine-2", "spine-3", "leaf-1", "leaf-9"} {
		f.pending(s, "Fix")
	}
	var order [][]string
	st := prev
	for range 6 {
		st = f.step(st)
		if len(st.Batch) == 0 {
			order = append(order, []string{string(st.Phase)})
			continue
		}
		order = append(order, releaseNames(st.Batch))
		for _, r := range st.Batch {
			f.written(r.Switch, "Fix", true)
			f.applied(r.Switch)
		}
	}
	want := [][]string{{"spine-2", "leaf-1"}, {"spine-3"}, {"spine-1"}, {"leaf-9"}, {string(api.FabricRolloutComplete)}, {string(api.FabricRolloutComplete)}}
	if !slices.EqualFunc(order, want, slices.Equal) {
		t.Fatalf("want order %v, got %v", want, order)
	}
}

// A later-stage repair that the compiler refuses to compile (Compiled=False,
// so its inputs digest never matches) holds back only itself and the
// switches that wait for it (its MLAG peer leaf-1a): the unrelated canary
// leaf-2a is released, and the message names the held switches.
func TestRolloutReleasesTheRestWhenARepairCannotCompile(t *testing.T) {
	f := newStepFixture(t, api.FabricRollout{BatchSize: 2, Stages: []api.FabricRolloutStage{canaryStage}})
	f.converged("leaf-1a", map[string]string{"canary": "true"})
	f.converged("leaf-2a", map[string]string{"canary": "true"})
	f.converged("leaf-1b", nil)
	f.mlag("leaf-1a", "leaf-1b")
	f.written("leaf-1b", "R1", true)
	f.failed("leaf-1b")
	prev := &api.FabricRolloutStatus{Phase: api.FabricRolloutProgressing,
		Failed: []api.FabricRolloutRelease{{Switch: "leaf-1b", Revision: unitRevision("R1")}}}
	f.pending("leaf-1a", "Fix")
	f.pending("leaf-2a", "Fix")
	f.pending("leaf-1b", "Fix")
	f.changedInputs("leaf-1b")
	f.in.members["leaf-1b"].Status.Conditions = []metav1.Condition{{Type: ConditionCompiled, Status: metav1.ConditionFalse, Reason: compiledReasonTooLarge}}
	st := f.step(prev)
	if !inBatch(st, "leaf-2a") {
		t.Fatalf("canary leaf-2a (no relation to leaf-1b) is not released while later-stage leaf-1b cannot compile: %v %s/%s: %s", releaseNames(st.Batch), st.Phase, st.Reason, st.Message)
	}
	if inBatch(st, "leaf-1a") || inBatch(st, "leaf-1b") {
		t.Fatalf("released %v: leaf-1b's held revision is stale, and leaf-1a must wait for its peer's repair", releaseNames(st.Batch))
	}
	for _, want := range []string{"held back:", "leaf-1b (Compiled=False: " + compiledReasonTooLarge + ") (not compiled against its current inputs)", "leaf-1a (MLAG peer leaf-1b rolled back its revision"} {
		if !strings.Contains(st.Message, want) {
			t.Fatalf("the message must contain %q: %s", want, st.Message)
		}
	}
}
