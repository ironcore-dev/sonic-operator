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
// carries. A send is not atomic: once the agent answered its probe, the
// delivery records attemptedGeneration before the call that changes the
// switch, and that call reaches the agent, or its response is lost, later.
// A delivery that cannot reach the agent records nothing, which the model
// plays as no delivery at all. The
// agent of a switch may run as switchlet while spec.configDelivery says
// Push: it refuses every push (SwitchletRefusesPush) and applies whatever
// its SwitchConfig carries all the same.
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
	// together, and unchecked the pairs of a switch changing unseen (see
	// excuse).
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
	// agentSwitchlet is set while the switch's agent runs as switchlet,
	// whatever spec.configDelivery says.
	agentSwitchlet map[string]bool
	// sending holds the generation a push send is outstanding for: recorded
	// as attempted, not yet known to have reached the agent. lost holds the
	// generation whose send did not reach it.
	sending, lost map[string]int64
	// applying holds a generation the agent received and may still apply
	// although nothing delivers it any more (a switchlet that was replaced
	// by a push agent while it applied it).
	applying map[string]int64
	// hidden holds the generation an unseen switchlet (see unseen) was
	// applying when it was replaced by a push agent.
	hidden map[string]int64
}

func (r *randomRollout) fail(format string, args ...any) {
	r.t.Helper()
	tail := r.trace
	if len(tail) > 40 {
		// The first entry names the seed and the fabric.
		tail = append([]string{tail[0], "..."}, tail[len(tail)-40:]...)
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
// now: its written generation has not converged, and either a send of it
// reached the agent or is outstanding, or a switchlet watches its
// SwitchConfig.
func (r *randomRollout) changing(name string) bool {
	sw, sc := r.in.members[name], r.in.configs[name]
	if sw == nil || !r.in.unconverged(name) {
		return false
	}
	g := sc.Generation
	return r.agentSwitchlet[name] || r.applying[name] == g || r.sending[name] == g ||
		(sc.Status.AttemptedGeneration >= g && r.lost[name] != g)
}

// unseen reports whether the switch is changing in a way the rollout cannot
// see: its agent runs as switchlet while the spec says Push, and nothing on
// its SwitchConfig says so (no refusal recorded, or the switchlet's own
// report replaced it). The docs state this limit.
func (r *randomRollout) unseen(name string) bool {
	sw := r.in.members[name]
	if sw == nil || !r.changing(name) {
		return false
	}
	return r.hidden[name] == r.in.configs[name].Generation || (r.agentSwitchlet[name] && !sw.UsesSwitchlet() && !refusesPush(r.in.configs[name]))
}

// compile holds a new revision for the switch, as the compiler does for a
// change while the rollout is staged.
func (r *randomRollout) compile(name string) {
	r.pending(name, r.freshVRF())
}

// compilerActs writes each released revision the compiler holds, and sends
// it at once unless delay is set (push delivery only). With delay, a send
// may stay outstanding.
func (r *randomRollout) compilerActs(delay bool) {
	for _, rel := range r.st.Batch {
		sw := r.in.members[rel.Switch]
		if sw == nil || pendingRevision(sw, stepFabric) != rel.Revision ||
			!rolloutReleases(r.st, rel.Switch, rel.Revision, switchConfigRevision(&r.in.configs[rel.Switch].Spec) != rel.Revision, r.in.configs[rel.Switch]) {
			continue
		}
		vrf := r.vrfOf(rel.Revision)
		changing := r.changing(rel.Switch)
		send := !sw.UsesSwitchlet() && !(delay && r.rnd.IntN(3) == 0)
		if switchConfigRevision(&r.in.configs[rel.Switch].Spec) == rel.Revision {
			// A held generation that was written and never sent: the
			// compiler writes no new generation, it only clears the held
			// revision (and the delivery sends the current one).
			sw.Status.PendingSwitchConfig = nil
		} else {
			r.written(rel.Switch, vrf, false)
		}
		if send {
			r.send(rel.Switch, !(delay && r.rnd.IntN(2) == 0), changing)
		}
		r.trace = append(r.trace, fmt.Sprintf("compiler writes %s %s (sent %t)", rel.Switch, vrf, send))
	}
	// A written generation the push delivery never sent is staged like a
	// change (see rolloutDecision): unless the batch lists it, or the
	// rollout lists the switch as stalled and is not aborted, the compiler
	// holds it. A held one the rollout now lets go is no longer held, and
	// the delivery sends it (sometimes later).
	for _, n := range r.names {
		sw, sc := r.in.members[n], r.in.configs[n]
		if sw == nil || sw.UsesSwitchlet() || sc.Generation <= 1 || !r.in.unconverged(n) || switchConfigSent(sc) {
			continue
		}
		written := sw.Status.SwitchConfigRevision
		if pendingRevision(sw, stepFabric) != written || !rolloutReleases(r.st, n, written, false, sc) {
			continue
		}
		changing := r.changing(n)
		sw.Status.PendingSwitchConfig = nil
		send := !(delay && r.rnd.IntN(3) == 0)
		if send {
			r.send(n, !(delay && r.rnd.IntN(2) == 0), changing)
		}
		r.trace = append(r.trace, fmt.Sprintf("compiler lets go of the unsent generation of %s (sent %t)", n, send))
	}
	for _, n := range r.names {
		sw, sc := r.in.members[n], r.in.configs[n]
		if sw == nil || sw.UsesSwitchlet() || sc.Generation <= 1 || pendingRevision(sw, stepFabric) != "" || !r.in.unconverged(n) ||
			switchConfigSent(sc) || rolloutReleases(r.st, n, sw.Status.SwitchConfigRevision, false, sc) {
			continue
		}
		sw.Status.PendingSwitchConfig = &api.PendingSwitchConfig{Revision: sw.Status.SwitchConfigRevision, Fabric: stepFabric, Since: metav1.Time{Time: r.in.now}}
		r.trace = append(r.trace, "compiler holds the unsent generation of "+n)
	}
}

// send plays the push delivery of the switch's written generation: it
// records attemptedGeneration, then sends. An agent running as switchlet
// refuses at once. Otherwise the send reaches the agent now if done is set,
// or stays outstanding until outcome. changing says whether the switch was
// changing before the compiler wrote what is sent (see checkSend).
func (r *randomRollout) send(name string, done, changing bool) {
	sc := r.in.configs[name]
	delete(r.lost, name)
	if r.agentSwitchlet[name] {
		r.refused(name)
		return
	}
	if !changing && sc.Status.AttemptedGeneration < sc.Generation {
		r.checkSend(name)
	}
	sc.Status.AttemptedGeneration = max(sc.Status.AttemptedGeneration, sc.Generation)
	r.sending[name] = sc.Generation
	if done {
		r.outcome(name, true)
	}
}

// checkSend fails when the manager's push delivery is about to make a push
// agent apply the switch's generation while another member of one of its
// groups (MLAG pair, spines) is changing. Unlike a switchlet applying on its
// own, which the rollout can only report, the manager's own send is always
// its decision: a report does not excuse it. Only a member changing unseen
// (see unseen and excuse), which the rollout cannot know about, does. A
// switch that was changing already before the send is not checked: gate
// releases the newer revision of such a member first, as the send changes
// nothing that was not changing before. Nor is a send of a generation the
// delivery attempted already (a retry of a send that was lost): the manager
// decided that send earlier.
func (r *randomRollout) checkSend(name string) {
	r.t.Helper()
	for _, g := range r.groups {
		if !slices.Contains(g, name) {
			continue
		}
		for _, m := range g {
			if m == name || !r.member(m) || !r.changing(m) || r.unseen(m) || r.unchecked[pairKey(name, m)] {
				continue
			}
			r.fail("the manager pushes %s's generation %d while %s, a member of its group, is changing", name, r.in.configs[name].Generation, m)
		}
	}
}

// outcome ends an outstanding send: it reached the agent, or not (the
// delivery reports the round as failed and keeps attemptedGeneration).
func (r *randomRollout) outcome(name string, reached bool) {
	g := r.sending[name]
	delete(r.sending, name)
	if !reached {
		r.lost[name] = g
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

// canDeliver reports whether the push delivery would send the switch's
// written generation now, while no newer revision is held: one it never
// sent while the batch lists the revision, or the rollout lists the switch
// as stalled and is not aborted; one whose send was lost at any time, as
// the compiler does not hold a generation it may have sent (see
// unsentPushGeneration). It changes nothing.
func (r *randomRollout) canDeliver(name string) bool {
	sw, sc := r.in.members[name], r.in.configs[name]
	if sw == nil || sw.UsesSwitchlet() || !r.in.unconverged(name) || pendingRevision(sw, stepFabric) != "" || r.sending[name] == sc.Generation {
		return false
	}
	if sc.Status.AttemptedGeneration >= sc.Generation {
		return r.lost[name] == sc.Generation
	}
	return rolloutReleases(r.st, name, sw.Status.SwitchConfigRevision, false, sc)
}

// deliver sends the switch's written generation if canDeliver allows it.
func (r *randomRollout) deliver(name string, done bool) {
	if r.canDeliver(name) {
		r.send(name, done, r.changing(name))
	}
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
		if n := r.pick(r.canDeliver); n != "" {
			done := r.rnd.IntN(2) == 0
			r.deliver(n, done)
			return fmt.Sprintf("deliver %s (reached %t)", n, done)
		}
	case k < 65:
		if n := r.pick(r.member); n != "" {
			d := api.ConfigDeliverySwitchlet
			if r.in.members[n].UsesSwitchlet() {
				d = api.ConfigDeliveryPush
			}
			r.flipDelivery(n, d)
			r.setAgent(n, d == api.ConfigDeliverySwitchlet)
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
	case k < 97:
		if n := r.pick(func(n string) bool { _, ok := r.sending[n]; return ok && r.member(n) }); n != "" {
			reached := r.rnd.IntN(2) == 0
			r.outcome(n, reached)
			return fmt.Sprintf("the send to %s ends (reached %t)", n, reached)
		}
	case k < 99:
		// The agent of a push switch is restarted as switchlet, or back. The
		// manager learns it at its next push (SwitchletRefusesPush).
		if n := r.pick(func(n string) bool { return r.member(n) && !r.in.members[n].UsesSwitchlet() }); n != "" {
			r.setAgent(n, !r.agentSwitchlet[n])
			return fmt.Sprintf("the agent of %s runs as switchlet: %t", n, r.agentSwitchlet[n])
		}
	default:
		// A stale refusal: the agent of a push switch runs as switchlet for
		// a while, refuses the delivery of the written generation
		// (SwitchletRefusesPush; the generation counts as attempted), and
		// runs as push agent again. Rare by the events above alone.
		if n := r.pick(func(n string) bool { return r.canDeliver(n) && !r.agentSwitchlet[n] }); n != "" {
			r.setAgent(n, true)
			r.deliver(n, true)
			r.setAgent(n, false)
			// The switchlet was replaced before it applied anything, and a
			// newer change follows.
			delete(r.applying, n)
			delete(r.hidden, n)
			r.compile(n)
			return fmt.Sprintf("the agent of %s refuses a push as switchlet and runs as push agent again; compile %s", n, n)
		}
	}
	return "nothing"
}

// setAgent sets whether the switch's agent runs as switchlet. A switchlet
// replaced by a push agent while it applied a generation may still apply
// it.
func (r *randomRollout) setAgent(name string, switchlet bool) {
	if r.agentSwitchlet[name] && !switchlet && r.changing(name) {
		r.applying[name] = r.in.configs[name].Generation
		if r.unseen(name) {
			r.hidden[name] = r.in.configs[name].Generation
		}
	}
	r.agentSwitchlet[name] = switchlet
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

// leave takes the switch out of the fabric. Its pairs are not checked while
// it is gone (it is no member), and are checked again from the step it
// rejoins: a rejoining switch that changes next to a changing group member
// must be reported then.
func (r *randomRollout) leave(n string) {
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

// excuse marks the pairs of n's groups as unchecked until neither member
// changes.
func (r *randomRollout) excuse(n string) {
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
}

// staleRefusalRoutes counts the steps that reached the routes of a stale
// switchlet refusal: a push switch whose SwitchConfig records
// SwitchletRefusesPush and whose written generation was never sent (any),
// listed as stalled, or joined to the batch; and the steps that withdrew an
// unsent release.
var staleRefusalRoutes struct{ any, stalled, joined, withdrawn int }

// step runs one rollout step and checks the properties.
func (r *randomRollout) step() {
	r.t.Helper()
	r.in.now = r.in.now.Add(time.Second)
	r.st = r.stepFixture.step(r.st)
	if strings.Contains(r.st.Message, "is withdrawn before the manager sent it") {
		staleRefusalRoutes.withdrawn++
	}
	for _, n := range r.names {
		if sw, sc := r.in.members[n], r.in.configs[n]; sw != nil && !sw.UsesSwitchlet() && refusesPush(sc) && r.in.idleUnsent(n) {
			if slices.ContainsFunc(r.st.Batch, func(rel api.FabricRolloutRelease) bool { return rel.Switch == n && rel.Joined }) {
				staleRefusalRoutes.joined++
			}
			if slices.Contains(r.st.Stalled, n) {
				staleRefusalRoutes.stalled++
			}
			staleRefusalRoutes.any++
		}
	}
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

	// A switch whose agent runs as switchlet unseen changes outside the
	// rollout's view: its pairs are not checked until it converged.
	var inFlight []string
	unseen := false
	for _, n := range r.names {
		if r.unseen(n) {
			r.excuse(n)
			unseen = true
		}
		// Stalled switches are not waited for: the rollout reported them,
		// and a resume continued without them.
		if r.changing(n) && !slices.Contains(r.st.Stalled, n) {
			inFlight = append(inFlight, n)
		}
	}
	// At most batchSize switches in flight, except joined ones the rollout
	// reported. The batch may list more than batchSize only with that
	// report as well.
	if !r.overReported[r.st.BatchNumber] && !unseen {
		if len(inFlight) > r.in.batchSize() {
			r.fail("%d switches in flight (%v), more than batchSize %d, and no message said so", len(inFlight), inFlight, r.in.batchSize())
		}
		if len(r.st.Batch) > r.in.batchSize() {
			r.fail("%d switches in the batch, more than batchSize %d, and no message said so", len(r.st.Batch), r.in.batchSize())
		}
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
	for _, n := range r.names {
		r.setAgent(n, r.in.members[n].UsesSwitchlet())
		if _, ok := r.sending[n]; ok {
			r.outcome(n, true)
		}
	}
	// The rollout sees the rejoined switches before the compiler acts on its
	// status again.
	r.step()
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
			r.deliver(n, true)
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
		named: map[api.FabricRolloutRelease]bool{}, overReported: map[int64]bool{},
		agentSwitchlet: map[string]bool{}, sending: map[string]int64{}, lost: map[string]int64{}, applying: map[string]int64{}, hidden: map[string]int64{}}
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
			r.agentSwitchlet[name] = true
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
// push and switchlet switches) and random events: compiles, deliveries
// whose outcome may come later or be lost, convergence, rollbacks, delivery
// changes either way, agents that run as switchlet while the spec says
// Push, unrelated spec edits, switches leaving and rejoining, input
// changes, passing deadlines, pauses, resumes and aborts. After every step:
// the status is valid against the Fabric CRD (see stepFixture.step), no
// more than batchSize switches are in flight (changing and not listed as
// stalled) unless a message said so, no two members of an MLAG pair nor two
// spines change at once unless a message named them, the manager itself
// never pushes a switch while another member of its MLAG pair or another
// spine is changing (see checkSend; no message excuses that), and every
// failure a resume acknowledges was named in a message. Finally the rollout must
// complete once the events stop.
func TestRolloutRandomSteps(t *testing.T) {
	enableSwitchletDelivery(t, true)
	staleRefusalRoutes = struct{ any, stalled, joined, withdrawn int }{}
	// ROLLOUT_RANDOM_SEEDS runs more seeds locally; ROLLOUT_RANDOM_FIRST_SEED
	// starts at another seed (ROLLOUT_RANDOM_FIRST_SEED=26701
	// ROLLOUT_RANDOM_SEEDS=1 runs seed 26701 only).
	first, seeds, events := uint64(1), uint64(300), 120
	if v, err := strconv.ParseUint(os.Getenv("ROLLOUT_RANDOM_SEEDS"), 10, 64); err == nil && v > 0 {
		seeds = v
	}
	if v, err := strconv.ParseUint(os.Getenv("ROLLOUT_RANDOM_FIRST_SEED"), 10, 64); err == nil && v > 0 {
		first = v
	}
	for seed := first; seed < first+seeds; seed++ {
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
	rt := staleRefusalRoutes
	t.Logf("steps with a stale switchlet refusal and a written generation never sent: %d, listed as stalled %d, joined %d; steps that withdrew an unsent release: %d",
		rt.any, rt.stalled, rt.joined, rt.withdrawn)
	// The joined route and the withdrawal next to a rejoined switch are
	// rare here; fabric_rollout_stale_refusal_test.go covers them.
	if first == 1 && seeds >= 300 && (rt.any == 0 || rt.stalled == 0) {
		t.Errorf("the model no longer reaches a stale switchlet refusal (%d steps, %d listed as stalled)", rt.any, rt.stalled)
	}
}
