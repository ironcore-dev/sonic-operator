// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// randomRollout plays random events against one random fabric and checks
// the rollout's safety properties after every step. The compiler and the
// switches are modelled by the step fixture: the compiler writes a held
// revision while the batch lists it, the manager's push delivery sends a
// written generation (sometimes later, so that a newer revision can
// supersede it unsent), and a switchlet applies whatever its SwitchConfig
// carries.
type randomRollout struct {
	*stepFixture
	rnd   *rand.Rand
	trace []string
	st    *api.FabricRolloutStatus
	names []string
	// gone holds the switches that left the fabric, to rejoin later.
	gone map[string][2]any
	// groups are the MLAG pairs and the spines, by their members.
	groups [][]string
	// reported records the pairs of group members that a message named
	// together, and unchecked the pairs whose member left the fabric while
	// the other changed (peers outside the fabric are not checked).
	reported, unchecked map[[2]string]bool
	// failedAt and named track the failures and whether a message named
	// them after they happened.
	failedAt map[api.FabricRolloutRelease]bool
	named    map[api.FabricRolloutRelease]bool
	// overReported records the batch numbers whose message said the batch
	// exceeds batchSize.
	overReported map[int64]bool
	vrf          int
	resume       int
}

func (r *randomRollout) fail(format string, args ...any) {
	r.t.Helper()
	tail := r.trace
	if len(tail) > 40 {
		tail = tail[len(tail)-40:]
	}
	var switches []string
	for _, n := range r.names {
		sw, sc := r.in.members[n], r.in.configs[n]
		if sw == nil {
			switches = append(switches, n+": gone")
			continue
		}
		switches = append(switches, fmt.Sprintf("%s: delivery %s revision %s pending %q compiled %t gen %d attempted %d applied %d failed %d sc revision %s",
			n, sw.Spec.ConfigDelivery, sw.Status.SwitchConfigRevision, pendingRevision(sw, stepFabric), r.in.compiled(n),
			sc.Generation, sc.Status.AttemptedGeneration, sc.Status.AppliedGeneration, sc.Status.FailedGeneration, switchConfigRevision(&sc.Spec)))
	}
	r.t.Fatalf("%s\nstatus: %s/%s batch %v stalled %v failed %v: %s\nswitches:\n  %s\nlast events:\n  %s", fmt.Sprintf(format, args...),
		r.st.Phase, r.st.Reason, r.st.Batch, r.st.Stalled, r.st.Failed, r.st.Message, strings.Join(switches, "\n  "), strings.Join(tail, "\n  "))
}

func (r *randomRollout) freshVRF() string {
	r.vrf++
	return fmt.Sprintf("V%d", r.vrf)
}

// changing reports whether the switch may be applying a generation right
// now: its written generation has not converged, and either the manager
// sent it or a switchlet watches its SwitchConfig.
func (r *randomRollout) changing(name string) bool {
	sw, sc := r.in.members[name], r.in.configs[name]
	return sw != nil && r.in.unconverged(name) && (sc.Status.AttemptedGeneration >= sc.Generation || sw.UsesSwitchlet())
}

// compile holds a new revision for the switch, as the compiler does for a
// change while the rollout is staged.
func (r *randomRollout) compile(name string) {
	r.pending(name, r.freshVRF())
}

// compilerActs writes each released revision the compiler holds, and sends
// it at once unless delay is set (push delivery only).
func (r *randomRollout) compilerActs(delay bool) {
	for _, rel := range r.st.Batch {
		sw := r.in.members[rel.Switch]
		if sw == nil || pendingRevision(sw, stepFabric) != rel.Revision {
			continue
		}
		vrf := r.vrfOf(rel.Revision)
		send := !sw.UsesSwitchlet() && !(delay && r.rnd.IntN(3) == 0)
		r.written(rel.Switch, vrf, send)
		r.trace = append(r.trace, fmt.Sprintf("compiler writes %s %s (sent %t)", rel.Switch, vrf, send))
	}
}

func (r *randomRollout) vrfOf(revision string) string {
	for i := r.vrf; i > 0; i-- {
		if v := fmt.Sprintf("V%d", i); unitRevision(v) == revision {
			return v
		}
	}
	r.fail("unknown revision %s", revision)
	return ""
}

// deliver sends a written generation that the push delivery has not sent:
// it does so while no newer revision is held and the batch lists the
// revision, or the rollout lists the switch as stalled and is not aborted.
func (r *randomRollout) deliver(name string) bool {
	sw, sc := r.in.members[name], r.in.configs[name]
	if sw == nil || sw.UsesSwitchlet() || !r.in.unconverged(name) || sc.Status.AttemptedGeneration >= sc.Generation || pendingRevision(sw, stepFabric) != "" {
		return false
	}
	if !containsRelease(r.st.Batch, name, sw.Status.SwitchConfigRevision) && (r.st.Aborted || !slices.Contains(r.st.Stalled, name)) {
		return false
	}
	sc.Status.AttemptedGeneration = sc.Generation
	return true
}

func (r *randomRollout) pick(filter func(string) bool) string {
	var out []string
	for _, n := range r.names {
		if filter(n) {
			out = append(out, n)
		}
	}
	if len(out) == 0 {
		return ""
	}
	return out[r.rnd.IntN(len(out))]
}

func (r *randomRollout) member(n string) bool { return r.in.members[n] != nil }

// event plays one random event and reports what it did.
func (r *randomRollout) event() string {
	switch k := r.rnd.IntN(100); {
	case k < 25:
		if n := r.pick(r.member); n != "" {
			r.compile(n)
			return "compile " + n
		}
	case k < 45:
		if n := r.pick(r.changing); n != "" {
			r.applied(n)
			return "converge " + n
		}
	case k < 50:
		if n := r.pick(r.changing); n != "" {
			r.failed(n)
			key := api.FabricRolloutRelease{Switch: n, Revision: r.in.members[n].Status.SwitchConfigRevision}
			r.failedAt[key], r.named[key] = true, false
			return "rollback " + n
		}
	case k < 60:
		if n := r.pick(func(n string) bool { return r.deliver(n) }); n != "" {
			return "deliver " + n
		}
	case k < 65:
		if n := r.pick(r.member); n != "" {
			d := api.ConfigDeliverySwitchlet
			if r.in.members[n].UsesSwitchlet() {
				d = api.ConfigDeliveryPush
			}
			r.flipDelivery(n, d)
			return fmt.Sprintf("flip %s to %s", n, d)
		}
	case k < 69:
		if n := r.pick(r.member); n != "" {
			r.in.members[n].Spec.Management.Host = r.freshVRF()
			r.in.members[n].Generation++
			return "unrelated spec edit " + n
		}
	case k < 72:
		if n := r.pick(r.member); n != "" {
			r.leave(n)
			return "leave " + n
		}
	case k < 76:
		if n := r.pick(func(n string) bool { _, ok := r.gone[n]; return ok }); n != "" {
			r.rejoin(n)
			return "rejoin " + n
		}
	case k < 84:
		return r.resumeNow()
	case k < 86:
		r.in.spec.Abort = r.freshVRF()
		return "abort"
	case k < 89:
		r.in.spec.Paused = !r.in.spec.Paused
		return fmt.Sprintf("paused %t", r.in.spec.Paused)
	case k < 92:
		if n := r.pick(r.member); n != "" {
			r.changedInputs(n)
			return "inputs of " + n + " change"
		}
	case k < 95:
		r.in.now = r.in.now.Add(r.in.deadline() + time.Second)
		return "the progress deadline passes"
	}
	return "nothing"
}

// resumeNow sets spec.rollout.resume to a new value, after checking that
// every failure the rollout records was named in a message: the resume
// acknowledges them.
func (r *randomRollout) resumeNow() string {
	for _, f := range r.st.Failed {
		if r.failedAt[f] && !r.named[f] {
			r.fail("resuming acknowledges the failure of %s, which no message named", f.Switch)
		}
	}
	r.resume++
	r.in.spec.Resume = fmt.Sprint(r.resume)
	return "resume"
}

func (r *randomRollout) leave(n string) {
	for _, g := range r.groups {
		if !slices.Contains(g, n) {
			continue
		}
		for _, m := range g {
			if m != n {
				r.unchecked[pairKey(n, m)] = true
			}
		}
	}
	r.gone[n] = [2]any{r.in.members[n], r.in.configs[n]}
	delete(r.in.members, n)
	delete(r.in.configs, n)
}

func (r *randomRollout) rejoin(n string) {
	o := r.gone[n]
	delete(r.gone, n)
	r.in.members[n], r.in.configs[n] = o[0].(*api.Switch), o[1].(*api.SwitchConfig)
}

func pairKey(a, b string) [2]string {
	if a > b {
		a, b = b, a
	}
	return [2]string{a, b}
}

// step runs one rollout step and checks the properties.
func (r *randomRollout) step() {
	r.t.Helper()
	r.in.now = r.in.now.Add(time.Second)
	r.st = r.stepFixture.step(r.st)
	msg := r.st.Message
	// Who the message names.
	for f := range r.failedAt {
		if !r.named[f] && strings.Contains(msg, f.Switch) && (strings.Contains(msg, "rolled back") || strings.Contains(msg, "failed:")) {
			r.named[f] = true
		}
	}
	for _, g := range r.groups {
		for _, a := range g {
			for _, b := range g {
				if a != b && (strings.Contains(msg, fmt.Sprintf("MLAG peer %s of %s", a, b)) || strings.Contains(msg, fmt.Sprintf("spine %s of %s", a, b))) {
					r.reported[pairKey(a, b)] = true
				}
			}
		}
	}
	if strings.Contains(msg, "more than batchSize") {
		r.overReported[r.st.BatchNumber] = true
	}

	// At most batchSize switches in flight, except joined ones the rollout
	// reported.
	if len(r.st.Batch) > r.in.batchSize() && !r.overReported[r.st.BatchNumber] {
		r.fail("%d switches in the batch, more than batchSize %d, and no message said so", len(r.st.Batch), r.in.batchSize())
	}
	// Never two members of an MLAG pair, nor two spines, changing at once
	// unless a message named them.
	for _, g := range r.groups {
		for i, a := range g {
			for _, b := range g[i+1:] {
				k := pairKey(a, b)
				both := r.changing(a) && r.changing(b)
				if r.member(a) && r.member(b) && !r.changing(a) && !r.changing(b) {
					delete(r.unchecked, k)
					delete(r.reported, k)
				}
				if both && !r.reported[k] && !r.unchecked[k] {
					r.fail("%s and %s, members of one group, are both changing and no message named them together", a, b)
				}
			}
		}
	}
}

// drain stops the random events, repairs what failed, lets every switch
// converge and resumes every pause. The rollout must then complete within a
// bounded number of steps: no step loops without progress.
func (r *randomRollout) drain() {
	r.trace = append(r.trace, "--- drain")
	for n := range r.gone {
		r.rejoin(n)
	}
	limit := 8*len(r.names) + 40
	for i := 0; i < limit; i++ {
		for _, n := range r.names {
			sw, sc := r.in.members[n], r.in.configs[n]
			if !r.in.compiled(n) || (pendingRevision(sw, stepFabric) == "" && switchConfigFailed(sc)) {
				r.compile(n)
			}
		}
		r.compilerActs(false)
		for _, n := range r.names {
			r.deliver(n)
			if r.changing(n) {
				r.applied(n)
			}
		}
		if r.st.Aborted || stickyPause(r.st) || r.st.Reason == api.FabricRolloutReasonBlocked {
			r.resumeNow()
		}
		r.in.spec.Paused = false
		// A release that may still apply (a switchlet's, for example) is
		// waited for up to the progress deadline: time passes as well.
		r.in.now = r.in.now.Add(time.Minute)
		r.step()
		if r.st.Phase == api.FabricRolloutComplete {
			return
		}
	}
	r.fail("the rollout did not complete within %d steps once every switch converges and every pause is resumed", limit)
}

func newRandomRollout(t *testing.T, seed uint64) *randomRollout {
	rnd := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	spec := api.FabricRollout{BatchSize: int32(1 + rnd.IntN(3)), Stages: []api.FabricRolloutStage{canaryStage},
		SpineSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"role": "spine"}}}
	r := &randomRollout{stepFixture: newStepFixture(t, spec), rnd: rnd, st: &api.FabricRolloutStatus{}, gone: map[string][2]any{},
		reported: map[[2]string]bool{}, unchecked: map[[2]string]bool{}, failedAt: map[api.FabricRolloutRelease]bool{},
		named: map[api.FabricRolloutRelease]bool{}, overReported: map[int64]bool{}}
	n := 3 + rnd.IntN(6)
	var spines []string
	for i := range n {
		name := fmt.Sprintf("sw-%d", i)
		labels := map[string]string{}
		if rnd.IntN(3) == 0 {
			labels["canary"] = "true"
		}
		if rnd.IntN(4) == 0 {
			labels["role"] = "spine"
			spines = append(spines, name)
		}
		r.converged(name, labels)
		if rnd.IntN(4) == 0 {
			r.in.members[name].Spec.ConfigDelivery = api.ConfigDeliverySwitchlet
		}
		r.names = append(r.names, name)
	}
	// Disjoint MLAG pairs among the leaves.
	var leaves []string
	for _, name := range r.names {
		if !slices.Contains(spines, name) {
			leaves = append(leaves, name)
		}
	}
	rnd.Shuffle(len(leaves), func(i, j int) { leaves[i], leaves[j] = leaves[j], leaves[i] })
	for i := 0; i+1 < len(leaves); i += 2 {
		if rnd.IntN(3) > 0 {
			r.mlag(leaves[i], leaves[i+1])
			pair := []string{leaves[i], leaves[i+1]}
			sort.Strings(pair)
			r.groups = append(r.groups, pair)
		}
	}
	if len(spines) > 1 {
		r.groups = append(r.groups, spines)
	}
	return r
}

// Random fabrics (MLAG pairs, spines, a canary stage, batch sizes 1 to 3,
// push and switchlet switches) and random events: compiles, deliveries,
// convergence, rollbacks, delivery changes either way, unrelated spec
// edits, switches leaving and rejoining, input changes, passing deadlines,
// pauses, resumes and aborts. After every step: the status is valid
// against the Fabric CRD (see stepFixture.step), no more than batchSize
// switches are in the batch unless a message said so, no two members of an
// MLAG pair nor two spines change at once unless a message named them, and
// every failure a resume acknowledges was named in a message. Finally the
// rollout must complete once the events stop.
func TestRolloutRandomSteps(t *testing.T) {
	enableSwitchletDelivery(t, true)
	// ROLLOUT_RANDOM_SEEDS runs more seeds locally.
	seeds, events := uint64(300), 120
	if v, err := strconv.ParseUint(os.Getenv("ROLLOUT_RANDOM_SEEDS"), 10, 64); err == nil && v > 0 {
		seeds = v
	}
	for seed := uint64(1); seed <= seeds; seed++ {
		r := newRandomRollout(t, seed)
		r.trace = append(r.trace, fmt.Sprintf("seed %d, batchSize %d, groups %v", seed, r.in.batchSize(), r.groups))
		for range events {
			ev := r.event()
			r.step()
			r.compilerActs(true)
			r.trace = append(r.trace, fmt.Sprintf("%s -> %s/%s batch %v stalled %v", ev, r.st.Phase, r.st.Reason, releaseNames(r.st.Batch), r.st.Stalled))
		}
		r.drain()
	}
}
