// SPDX-License-Identifier: Apache-2.0

package main

import (
	"flag"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/kubermatic-labs/sonic-operator/internal/enrollment"
	"github.com/kubermatic-labs/sonic-operator/internal/ztp"
)

// enrollmentFlags configures switch enrollment (--enable-enrollment).
type enrollmentFlags struct {
	enabled          bool
	namespace        string
	window           time.Duration
	certLifetime     time.Duration
	apiServer        string
	apiServerCAFile  string
	serverURL        string
	switchletURL     string
	switchletDigest  string
	switchletKeyFile string
	readFile         func(string) ([]byte, error)

	csrApprover         bool
	enrollmentRequester string

	ratePerSource      float64
	ratePerSourceBurst int
	rateGlobal         float64
	rateGlobalBurst    int
}

func (f *enrollmentFlags) bind(fs *flag.FlagSet) {
	fs.BoolVar(&f.enabled, "enable-enrollment", false,
		"Enroll switches with single-use join tokens. A Switch with spec.provisioningGeneration > 0 gets a provisioning window; "+
			"generated ZTP scripts carry a join token, and the provisioning server redeems it at /enroll for a CertificateSigningRequest, "+
			"which it can create but never approve. Requires --ztp-mode=generated and the namespace from config/enrollment.")
	fs.StringVar(&f.namespace, "enrollment-namespace", enrollment.DefaultNamespace, "Namespace of the hashed join token Secrets.")
	fs.DurationVar(&f.window, "provisioning-window", enrollment.DefaultWindow, "How long a provisioning window stays open after spec.provisioningGeneration or spec.enrollment.reopenWindow changes.")
	fs.DurationVar(&f.certLifetime, "enrollment-certificate-lifetime", enrollment.CertificateLifetime,
		"Lifetime the provisioning server asks for in enrollment requests, from 10m to 720h. Renewals ask for the lifetime of the certificate they replace, "+
			"so this sets the lifetime of a switch's certificates from enrollment on. Shorten it only to exercise rotation, for example in a lab.")
	fs.StringVar(&f.apiServer, "enrollment-apiserver-url", "", "kube-apiserver https URL as switches reach it, written into the enrollment bootstrap. Required with --enable-enrollment.")
	fs.StringVar(&f.apiServerCAFile, "enrollment-apiserver-ca-file", "", "PEM CA bundle that verifies --enrollment-apiserver-url. Defaults to the CA of the manager's own kube-apiserver connection.")
	fs.StringVar(&f.serverURL, "enrollment-server-url", "", "Base URL of the provisioning server as switches reach it. Defaults to the scheme and host of each ZTP request.")
	fs.StringVar(&f.switchletURL, "switchlet-artifact-url", "", "Download URL of the switchlet artifact, written into the enrollment bootstrap.")
	fs.StringVar(&f.switchletDigest, "switchlet-artifact-digest", "", "Digest (sha256:<hex>) of the switchlet artifact, written into the enrollment bootstrap.")
	fs.StringVar(&f.switchletKeyFile, "switchlet-artifact-signing-key-file", "", "PEM public key that verifies the switchlet artifact signature, written into the enrollment bootstrap.")
	fs.Float64Var(&f.ratePerSource, "enrollment-rate-per-source", enrollment.DefaultRatePerSource,
		"Requests per second that /ztp and the enrollment endpoints accept from one source address, with --enable-enrollment. "+
			"Switches behind one source NAT share this limit; raise it (and the burst) for them.")
	fs.IntVar(&f.ratePerSourceBurst, "enrollment-rate-per-source-burst", enrollment.DefaultRatePerSourceBurst,
		"Requests one source address may send at once before --enrollment-rate-per-source applies.")
	fs.Float64Var(&f.rateGlobal, "enrollment-rate-global", enrollment.DefaultRateGlobal,
		"Requests per second that /ztp and the enrollment endpoints accept from all sources together, with --enable-enrollment.")
	fs.IntVar(&f.rateGlobalBurst, "enrollment-rate-global-burst", enrollment.DefaultRateGlobalBurst,
		"Requests all sources together may send at once before --enrollment-rate-global applies.")
	fs.BoolVar(&f.csrApprover, "enable-csr-approver", false,
		"Run this process as the CSR approver and nothing else: approve switch client certificates and write per-switch RBAC in the sonic-switches namespace. "+
			"Enrollment requests are approved only inside an open provisioning window (or by an operator with spec.enrollment.approval: Manual), renewals only for the "+
			"requester's own identity while its RoleBinding exists. Bumping spec.provisioningGeneration or deleting the Switch removes the RoleBinding. "+
			"The approver must run under its own identity, never in the process that runs enrollment or the provisioning server: it refuses to start with "+
			"--enable-enrollment, --http-server-address or any other controller flag, or if its identity can create CertificateSigningRequests. "+
			"Requires --csr-approver-enrollment-requester and the Deployment and RBAC from config/switch-access.")
	fs.StringVar(&f.enrollmentRequester, "csr-approver-enrollment-requester", "",
		"User name of the provisioning server (the manager running with --enable-enrollment), the only creator of enrollment requests the approver accepts, "+
			"e.g. system:serviceaccount:sonic-operator-system:sonic-operator-controller-manager. Required with --enable-csr-approver; it must not be the approver's own user name.")
}

// rateLimit returns the rate limit of /ztp and the enrollment endpoints.
// Zero or negative values are refused rather than taken as the defaults.
func (f *enrollmentFlags) rateLimit() (enrollment.RateLimit, error) {
	if f.ratePerSource <= 0 || f.ratePerSourceBurst <= 0 || f.rateGlobal <= 0 || f.rateGlobalBurst <= 0 {
		return enrollment.RateLimit{}, fmt.Errorf("--enrollment-rate-per-source, --enrollment-rate-per-source-burst, --enrollment-rate-global and --enrollment-rate-global-burst must be positive")
	}
	return enrollment.RateLimit{
		PerSource: f.ratePerSource, PerSourceBurst: f.ratePerSourceBurst,
		Global: f.rateGlobal, GlobalBurst: f.rateGlobalBurst,
	}, nil
}

// validateApprover checks the CSR approver flags. The approver can get
// client certificates signed; the provisioning server creates certificate
// requests for unauthenticated callers. They must never share a process or
// an identity, so the approver refuses to start next to anything else.
// There is deliberately no flag to override this.
func (f *enrollmentFlags) validateApprover(httpServerRequested bool, otherFeatures []string) error {
	if !f.csrApprover {
		return nil
	}
	if f.enabled {
		return fmt.Errorf("--enable-csr-approver cannot be combined with --enable-enrollment: the approver must run in a process of its own, under an identity that cannot create CertificateSigningRequests (config/switch-access)")
	}
	if httpServerRequested {
		return fmt.Errorf("--enable-csr-approver cannot be combined with --http-server-address: the approver must never run next to the provisioning server")
	}
	if len(otherFeatures) > 0 {
		slices.Sort(otherFeatures)
		return fmt.Errorf("--enable-csr-approver runs only the approver and cannot be combined with %s", strings.Join(otherFeatures, ", "))
	}
	if f.enrollmentRequester == "" {
		return fmt.Errorf("--enable-csr-approver requires --csr-approver-enrollment-requester, the provisioning server's user name")
	}
	return nil
}

// ztpOptions validates the flags and returns the generated-ZTP enrollment options.
func (f *enrollmentFlags) ztpOptions(issuer ztp.TokenIssuer, restCAData []byte, restCAFile string) (*ztp.EnrollmentOptions, error) {
	read := f.readFile
	if read == nil {
		read = os.ReadFile
	}
	if f.apiServer == "" {
		return nil, fmt.Errorf("--enable-enrollment requires --enrollment-apiserver-url")
	}
	ca := restCAData
	var err error
	switch {
	case f.apiServerCAFile != "":
		ca, err = read(f.apiServerCAFile)
	case len(ca) == 0 && restCAFile != "":
		ca, err = read(restCAFile)
	}
	if err != nil {
		return nil, fmt.Errorf("reading API server CA bundle: %w", err)
	}
	if err := enrollment.ValidateAPIServer(f.apiServer, ca); err != nil {
		return nil, err
	}
	opts := &ztp.EnrollmentOptions{Issuer: issuer, APIServer: f.apiServer, APIServerCABundle: ca, ServerURL: f.serverURL}
	if f.switchletDigest != "" || f.switchletURL != "" || f.switchletKeyFile != "" {
		artifact := &enrollment.SwitchletArtifact{URL: f.switchletURL, Digest: f.switchletDigest}
		if f.switchletKeyFile != "" {
			key, err := read(f.switchletKeyFile)
			if err != nil {
				return nil, fmt.Errorf("reading switchlet signing key: %w", err)
			}
			artifact.SigningKey = string(key)
		}
		if err := artifact.Validate(); err != nil {
			return nil, err
		}
		opts.Switchlet = artifact
	}
	return opts, nil
}
