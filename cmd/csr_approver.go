// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"fmt"

	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	certificatesv1 "k8s.io/api/certificates/v1"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/kubermatic-labs/sonic-operator/internal/controller"
)

// runCSRApprover runs the CSR approver and the per-switch RBAC controller,
// and nothing else, until the process is signalled. It refuses to start if
// its identity is the provisioning server's or can create
// CertificateSigningRequests: whoever can both create and approve can get
// any identity but system:masters signed.
func runCSRApprover(cfg *rest.Config, metrics metricsserver.Options, probeAddr string, leaderElection bool, f *enrollmentFlags) error {
	ctx := ctrl.SetupSignalHandler()
	self, err := selfUsername(ctx, cfg)
	if err != nil {
		return fmt.Errorf("determining the approver's user name: %w", err)
	}
	if self == f.enrollmentRequester {
		return fmt.Errorf("the approver runs as %s, the provisioning server's user name (--csr-approver-enrollment-requester); it needs an identity of its own", self)
	}
	allowed, err := allowedTo(ctx, cfg, authorizationv1.ResourceAttributes{
		Group: certificatesv1.GroupName, Resource: "certificatesigningrequests", Verb: "create",
	})
	if err != nil {
		return err
	}
	if allowed {
		return fmt.Errorf("the approver's identity %s can create CertificateSigningRequests; it must only approve them (config/switch-access)", self)
	}
	setupLog.Info("CSR approver accepts enrollment requests from the provisioning server", "approver", self, "provisioningServer", f.enrollmentRequester)

	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metrics,
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         leaderElection,
		LeaderElectionID:       "csr-approver.sonic.k8c.io",
	})
	if err != nil {
		return err
	}
	access := &controller.SwitchAccessReconciler{
		Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), Recorder: mgr.GetEventRecorder("sonic-switch-access"),
	}
	if err := access.SetupWithManager(mgr); err != nil {
		return err
	}
	if err := (&controller.CSRApproverReconciler{
		Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(),
		EnrollmentRequester: f.enrollmentRequester, EnrollmentNamespace: f.namespace,
		Access: access, Recorder: mgr.GetEventRecorder("sonic-csr-approver"),
	}).SetupWithManager(mgr); err != nil {
		return err
	}
	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		return err
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		return err
	}
	setupLog.Info("starting CSR approver")
	return mgr.Start(ctx)
}

// checkCannotApprove refuses an identity that can approve client
// certificates. The provisioning server creates CertificateSigningRequests
// for unauthenticated callers, so its identity must not be able to approve
// them; the approver runs elsewhere (config/switch-access).
func checkCannotApprove(ctx context.Context, cfg *rest.Config) error {
	for _, attrs := range []authorizationv1.ResourceAttributes{
		{Group: certificatesv1.GroupName, Resource: "certificatesigningrequests", Subresource: "approval", Verb: "update"},
		{Group: certificatesv1.GroupName, Resource: "signers", Name: certificatesv1.KubeAPIServerClientSignerName, Verb: "approve"},
	} {
		allowed, err := allowedTo(ctx, cfg, attrs)
		if err != nil {
			return err
		}
		if allowed {
			return fmt.Errorf("this identity may %s %s/%s %s; the process that creates CertificateSigningRequests must not be able to approve them. "+
				"Run the manager under its own ServiceAccount and the approver from config/switch-access", attrs.Verb, attrs.Resource, attrs.Subresource, attrs.Name)
		}
	}
	return nil
}

// allowedTo asks kube-apiserver whether this process's identity may do something.
func allowedTo(ctx context.Context, cfg *rest.Config, attrs authorizationv1.ResourceAttributes) (bool, error) {
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return false, err
	}
	review := &authorizationv1.SelfSubjectAccessReview{Spec: authorizationv1.SelfSubjectAccessReviewSpec{ResourceAttributes: &attrs}}
	if err := c.Create(ctx, review); err != nil {
		return false, fmt.Errorf("checking own permissions: %w", err)
	}
	return review.Status.Allowed, nil
}

// selfUsername returns the user name this process authenticates as.
func selfUsername(ctx context.Context, cfg *rest.Config) (string, error) {
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return "", err
	}
	review := &authenticationv1.SelfSubjectReview{}
	if err := c.Create(ctx, review); err != nil {
		return "", err
	}
	if review.Status.UserInfo.Username == "" {
		return "", fmt.Errorf("kube-apiserver returned no user name")
	}
	return review.Status.UserInfo.Username, nil
}
