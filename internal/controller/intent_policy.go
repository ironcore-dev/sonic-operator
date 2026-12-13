// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

// The admission policy that reserves the intent compiler's device objects
// for the manager (config/intent-products/policy.yaml) and its binding carry
// this label, so that the manager finds them under any name prefix.
const (
	intentProductPolicyLabel     = "sonic.k8c.io/policy"
	intentProductPolicyLabelName = "intent-products"
	// intentProductPolicyManagerCondition is the match condition that exempts
	// the manager by its user name.
	intentProductPolicyManagerCondition = "not-the-intent-manager"
	// intentProductPolicyReleaseGroupVariable is the policy variable that
	// names the release group.
	intentProductPolicyReleaseGroupVariable = "releaseGroup"
	// DefaultIntentReleaseGroup is the group whose members the shipped policy
	// lets delete a released SwitchVLAN or a placeholder: deleting one states
	// that its VLAN and ports are removed from the switch, and frees its VLAN
	// ID and ports for other tenants. Change it in the policy's variable
	// releaseGroup and in the manager flag --intent-release-group together.
	DefaultIntentReleaseGroup = "sonic.k8c.io:intent-release"
	// intentPolicyRecheck is how often the manager checks the policy again.
	intentPolicyRecheck = time.Minute
	// intentPolicyCheckFailures is how many checks in a row must fail (the
	// policy could not be read) before a policy found in force is taken out
	// of force: one API error is no evidence that it is gone.
	intentPolicyCheckFailures = 3
)

// +kubebuilder:rbac:groups=admissionregistration.k8s.io,resources=validatingadmissionpolicies;validatingadmissionpolicybindings,verbs=list

// CheckIntentProductPolicy reports why the admission policy that reserves
// the intent compiler's device objects is not in force for the manager, or
// "" when it is: a ValidatingAdmissionPolicy labelled
// sonic.k8c.io/policy=intent-products with failurePolicy Fail, whose match
// condition not-the-intent-manager exempts exactly user (the manager's own
// user name), whose variable releaseGroup names group, and a binding of it
// with validation action Deny.
//
// That the policy exempts the garbage collector is not part of it: without
// the exemption tenants are still kept apart, but deleted intent objects
// leave their products (IntentProductPolicyWarnings reports it).
//
// What it cannot verify: that the rest of the policy text is the shipped one
// (a policy with these properties but edited validations passes), that the
// API server enforces ValidatingAdmissionPolicies at all (the API is served
// but the admission plugin could be disabled), and who is in the release
// group. Without the policy, whoever may write device objects may change
// which ports are in a tenant's Subnet; the manager still starts, logs a
// warning and every intent object reports ProductPolicy=False
// (IntentCompiler.ProductPolicy). IntentPolicyMonitor repeats the check every
// minute.
func CheckIntentProductPolicy(ctx context.Context, reader client.Reader, user, group string) (string, error) {
	sel := client.MatchingLabels{intentProductPolicyLabel: intentProductPolicyLabelName}
	policies := &admissionregistrationv1.ValidatingAdmissionPolicyList{}
	if err := reader.List(ctx, policies, sel); err != nil {
		return "", fmt.Errorf("list ValidatingAdmissionPolicies: %w", err)
	}
	bindings := &admissionregistrationv1.ValidatingAdmissionPolicyBindingList{}
	if err := reader.List(ctx, bindings, sel); err != nil {
		return "", fmt.Errorf("list ValidatingAdmissionPolicyBindings: %w", err)
	}
	if len(policies.Items) == 0 {
		return fmt.Sprintf("no ValidatingAdmissionPolicy labelled %s=%s is installed", intentProductPolicyLabel, intentProductPolicyLabelName), nil
	}
	var problems []string
	for i := range policies.Items {
		p := &policies.Items[i]
		switch problem := intentProductPolicyProblem(p, bindings.Items, user, group); problem {
		case "":
			return "", nil
		default:
			problems = append(problems, problem)
		}
	}
	slices.Sort(problems)
	return strings.Join(problems, "; "), nil
}

// intentProductPolicyProblem says why the policy p is not in force for the
// manager user and the release group, or "".
func intentProductPolicyProblem(p *admissionregistrationv1.ValidatingAdmissionPolicy, bindings []admissionregistrationv1.ValidatingAdmissionPolicyBinding, user, group string) string {
	if p.Spec.FailurePolicy == nil || *p.Spec.FailurePolicy != admissionregistrationv1.Fail {
		return fmt.Sprintf("ValidatingAdmissionPolicy %s does not fail closed (failurePolicy Fail)", p.Name)
	}
	exempts := false
	for _, mc := range p.Spec.MatchConditions {
		if mc.Name == intentProductPolicyManagerCondition {
			exempts = strings.Contains(mc.Expression, "'"+user+"'")
		}
	}
	if !exempts {
		return fmt.Sprintf("ValidatingAdmissionPolicy %s does not exempt the manager's user name %s in its match condition %s, so it would refuse the manager's own writes", p.Name, user, intentProductPolicyManagerCondition)
	}
	names := false
	for _, v := range p.Spec.Variables {
		if v.Name == intentProductPolicyReleaseGroupVariable {
			names = strings.TrimSpace(v.Expression) == "'"+group+"'"
		}
	}
	if !names {
		return fmt.Sprintf("ValidatingAdmissionPolicy %s does not name the release group %s (--intent-release-group) in its variable %s", p.Name, group, intentProductPolicyReleaseGroupVariable)
	}
	for i := range bindings {
		b := &bindings[i]
		if b.Spec.PolicyName == p.Name && slices.Contains(b.Spec.ValidationActions, admissionregistrationv1.Deny) && b.Spec.MatchResources == nil && b.Spec.ParamRef == nil {
			return ""
		}
	}
	return fmt.Sprintf("ValidatingAdmissionPolicy %s has no binding with validation action Deny for all objects", p.Name)
}

// The user names the garbage collector runs as: its own ServiceAccount when
// kube-controller-manager runs with --use-service-account-credentials (the
// default of kubeadm and most distributions), and kube-controller-manager's
// own user otherwise. The policy exempts both in its match condition
// not-the-garbage-collector.
const (
	intentProductPolicyGCCondition = "not-the-garbage-collector"
	garbageCollectorServiceAccount = "system:serviceaccount:kube-system:generic-garbage-collector"
	kubeControllerManagerUser      = "system:kube-controller-manager"
)

// IntentProductPolicyWarnings returns what is wrong with the installed
// policies that does not take them out of force: a policy whose match
// condition not-the-garbage-collector does not exempt both user names the
// garbage collector may run as. The garbage collector would then be refused:
// the products of a deleted intent object would stay, and a foreground
// deletion would not complete. Tenant isolation does not depend on it.
func IntentProductPolicyWarnings(ctx context.Context, reader client.Reader) []string {
	policies := &admissionregistrationv1.ValidatingAdmissionPolicyList{}
	if err := reader.List(ctx, policies, client.MatchingLabels{intentProductPolicyLabel: intentProductPolicyLabelName}); err != nil {
		return nil
	}
	var out []string
	for i := range policies.Items {
		p := &policies.Items[i]
		expr := ""
		for _, mc := range p.Spec.MatchConditions {
			if mc.Name == intentProductPolicyGCCondition {
				expr = mc.Expression
			}
		}
		for _, user := range []string{garbageCollectorServiceAccount, kubeControllerManagerUser} {
			if !strings.Contains(expr, "'"+user+"'") {
				out = append(out, fmt.Sprintf("ValidatingAdmissionPolicy %s does not exempt the garbage collector's user name %s in its match condition %s: "+
					"if the garbage collector runs as that user, it is refused, the products of deleted intent objects stay and foreground deletions do not complete", p.Name, user, intentProductPolicyGCCondition))
			}
		}
	}
	return out
}

// ManagerUserName returns the user name the API server authenticates the
// manager's credentials as.
func ManagerUserName(ctx context.Context, c client.Client) (string, error) {
	review := &authenticationv1.SelfSubjectReview{}
	if err := c.Create(ctx, review); err != nil {
		return "", fmt.Errorf("review the manager's own user name: %w", err)
	}
	return review.Status.UserInfo.Username, nil
}

// ProductPolicyState is the result of the last check of the admission policy
// (CheckIntentProductPolicy), shared by the intent controllers. It is safe
// for concurrent use; a nil state reports no problem and is not in force.
type ProductPolicyState struct {
	mu      sync.RWMutex
	checked bool
	problem string
	// inForce are the channels Set sends on when the policy comes into
	// force (see WhenInForce).
	inForce []chan event.GenericEvent
}

// WhenInForce returns a channel that receives an event each time the state
// changes from not in force to in force; a pending event is not repeated.
// The orphan sweeper watches it: with the policy in force it acts on marked
// orphans it left alone before.
func (s *ProductPolicyState) WhenInForce() <-chan event.GenericEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	ch := make(chan event.GenericEvent, 1)
	s.inForce = append(s.inForce, ch)
	return ch
}

// NewProductPolicyState returns a state with the result of a check.
func NewProductPolicyState(problem string) *ProductPolicyState {
	return &ProductPolicyState{checked: true, problem: problem}
}

// Set records the result of a check and reports whether it changed.
func (s *ProductPolicyState) Set(problem string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	was := s.checked && s.problem == ""
	changed := !s.checked || s.problem != problem
	s.checked, s.problem = true, problem
	if !was && problem == "" {
		for _, ch := range s.inForce {
			select {
			case ch <- event.GenericEvent{}:
			default: // one is pending already
			}
		}
	}
	return changed
}

// Checked reports whether a check has been recorded.
func (s *ProductPolicyState) Checked() bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.checked
}

// Problem is why the policy is not in force, or "".
func (s *ProductPolicyState) Problem() string {
	if s == nil {
		return ""
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.problem
}

// InForce reports whether the last check found the policy in force. Only
// then may the intent layer's marks on a device object (owner references to
// intent objects, intent labels, the finalizer sonic.k8c.io/intent-vlan) be
// taken as written by the manager.
func (s *ProductPolicyState) InForce() bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.checked && s.problem == ""
}

// IntentPolicyMonitor checks the admission policy every Interval and
// records the result in State, so that the ProductPolicy condition and the
// orphan sweeper follow a policy that is installed, changed or removed while
// the manager runs. OnChange is called when the result changes.
type IntentPolicyMonitor struct {
	Reader       client.Reader
	User         string
	ReleaseGroup string
	State        *ProductPolicyState
	Interval     time.Duration
	OnChange     func(context.Context)
	// failures counts the checks in a row that could not read the policy.
	failures int
}

// Check runs the check once and records the result. A check that cannot read
// the policy (an API error) keeps the last result, unless no check has
// succeeded yet or intentPolicyCheckFailures checks in a row failed: a single
// transient error neither takes the policy out of force nor re-runs every
// intent object.
func (m *IntentPolicyMonitor) Check(ctx context.Context) string {
	log := logf.FromContext(ctx).WithName("intent-policy")
	problem, err := CheckIntentProductPolicy(ctx, m.Reader, m.User, m.ReleaseGroup)
	if err != nil {
		m.failures++
		if m.State.Checked() && m.failures < intentPolicyCheckFailures {
			log.Info("the admission policy of the intent layer could not be checked; the last result is kept", "error", err.Error(), "failures", m.failures)
			return m.State.Problem()
		}
		problem = fmt.Sprintf("the admission policy of the intent layer could not be checked: %v", err)
	} else {
		m.failures = 0
	}
	if m.State.Set(problem) {
		if err == nil {
			for _, w := range IntentProductPolicyWarnings(ctx, m.Reader) {
				log.Info("WARNING: " + w)
			}
		}
		if problem != "" {
			log.Info("WARNING: the admission policy that reserves the intent layer's device objects (config/intent-products) is not in force; "+
				"whoever may write device objects may change which ports are in a tenant's Subnet", "problem", problem)
		} else {
			log.Info("the admission policy that reserves the intent layer's device objects is in force")
		}
		if m.OnChange != nil {
			m.OnChange(ctx)
		}
	}
	return problem
}

// Start checks the policy every Interval until ctx is done.
func (m *IntentPolicyMonitor) Start(ctx context.Context) error {
	interval := m.Interval
	if interval <= 0 {
		interval = intentPolicyRecheck
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			m.Check(ctx)
		}
	}
}

// NeedLeaderElection is false: every replica keeps its view of the policy.
func (m *IntentPolicyMonitor) NeedLeaderElection() bool { return false }

// ReservedNameObjects lists the device objects (as Kind/name) whose names
// are in the intent layer's reserved name space (intentProductNamePrefixes)
// but that carry none of its marks: objects a user created before the policy
// was installed. The policy makes them read-only to everybody but the
// manager; the manager lists them at startup so that they can be renamed.
func ReservedNameObjects(ctx context.Context, reader client.Reader) ([]string, error) {
	var out []string
	for _, kind := range []string{"VRF", compileKindVLAN, "VLANVNI", "L3Interface", "BGP", "BGPPeer"} {
		_, list := compileObjects(kind)
		if err := reader.List(ctx, list); err != nil {
			if meta.IsNoMatchError(err) {
				continue
			}
			return nil, err
		}
		if err := meta.EachListItem(list, func(item runtime.Object) error {
			obj := item.(client.Object)
			a := obj.GetAnnotations()
			reserved := slices.ContainsFunc(intentProductNamePrefixes, func(p string) bool { return strings.HasPrefix(obj.GetName(), p) })
			if reserved && !hasIntentMarks(obj) && a[IntentReleasedAnnotation] == "" && a[IntentReleasedByAnnotation] == "" {
				out = append(out, productDeviceKind(kind)+"/"+obj.GetName())
			}
			return nil
		}); err != nil {
			return nil, err
		}
	}
	slices.Sort(out)
	return out, nil
}

// hasIntentMarks reports whether obj carries one of the marks of a live
// product: an owner reference to an intent object, an intent label or the
// finalizer sonic.k8c.io/intent-vlan. With the policy in force only the
// manager can set them; without it, anybody who may write device objects.
func hasIntentMarks(obj client.Object) bool {
	for _, ref := range obj.GetOwnerReferences() {
		if strings.HasPrefix(ref.APIVersion, api.GroupVersion.Group+"/") && slices.Contains([]string{intentKindVPC, intentKindSubnet, intentKindVPCPeering, intentKindExternal}, ref.Kind) {
			return true
		}
	}
	l := obj.GetLabels()
	if _, ok := l[api.IntentKindLabel]; ok {
		return true
	}
	if _, ok := l[api.IntentNameLabel]; ok {
		return true
	}
	return slices.Contains(obj.GetFinalizers(), intentVLANFinalizer)
}
