// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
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
)

// +kubebuilder:rbac:groups=admissionregistration.k8s.io,resources=validatingadmissionpolicies;validatingadmissionpolicybindings,verbs=list

// CheckIntentProductPolicy reports why the admission policy that reserves
// the intent compiler's device objects is not in force for the manager, or
// "" when it is: a ValidatingAdmissionPolicy labelled
// sonic.k8c.io/policy=intent-products with failurePolicy Fail, whose match
// condition not-the-intent-manager exempts exactly user (the manager's own
// user name), and a binding of it with validation action Deny. It cannot tell
// whether the policy text was changed otherwise; it catches a policy that is
// not installed, not bound, or names another user than the manager. Without
// the policy, whoever may write device objects may change which ports are in
// a tenant's Subnet; the manager still starts, logs a warning and every intent
// object reports ProductPolicy=False (IntentCompiler.ProductPolicyProblem).
func CheckIntentProductPolicy(ctx context.Context, reader client.Reader, user string) (string, error) {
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
		switch problem := intentProductPolicyProblem(p, bindings.Items, user); problem {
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
// manager user, or "".
func intentProductPolicyProblem(p *admissionregistrationv1.ValidatingAdmissionPolicy, bindings []admissionregistrationv1.ValidatingAdmissionPolicyBinding, user string) string {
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
	for i := range bindings {
		b := &bindings[i]
		if b.Spec.PolicyName == p.Name && slices.Contains(b.Spec.ValidationActions, admissionregistrationv1.Deny) && b.Spec.MatchResources == nil && b.Spec.ParamRef == nil {
			return ""
		}
	}
	return fmt.Sprintf("ValidatingAdmissionPolicy %s has no binding with validation action Deny for all objects", p.Name)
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
