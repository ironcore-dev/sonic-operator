// SPDX-License-Identifier: Apache-2.0

package enrollment

import (
	"crypto/x509"
	"encoding/asn1"
	"encoding/pem"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	certificatesv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// The approver's checks are a security boundary. The
// kubernetes.io/kube-apiserver-client signer signs whatever is approved, and
// approval cannot be restricted by subject, so the approver allowlists the
// subject exactly: CN switch:<name>:<tag>:<generation> of an existing Switch
// object (tag from its UID) at that generation, O exactly [sonic-operator:switches], no SANs, no extensions,
// client authentication only, and a bounded lifetime
// (docs/design/spikes/k8s-mechanics.md, Q2 and Q3).

// Subject attribute types.
var (
	oidCommonName   = asn1.ObjectIdentifier{2, 5, 4, 3}
	oidOrganization = asn1.ObjectIdentifier{2, 5, 4, 10}
)

// MinCertificateLifetime is the shortest lifetime kube-apiserver accepts in
// spec.expirationSeconds.
const MinCertificateLifetime = 10 * time.Minute

// ValidateCertificateLifetime checks a lifetime for enrollment requests: the
// approver approves only lifetimes from MinCertificateLifetime to
// CertificateLifetime.
func ValidateCertificateLifetime(d time.Duration) error {
	if d < MinCertificateLifetime || d > CertificateLifetime {
		return fmt.Errorf("certificate lifetime %s is outside %s to %s", d, MinCertificateLifetime, CertificateLifetime)
	}
	return nil
}

// CSRKind says which of the approver's rules applies to a request.
type CSRKind int

const (
	// CSRNotOurs is a request the approver leaves alone.
	CSRNotOurs CSRKind = iota
	// CSREnrollment is a request the provisioning server created for a
	// redeemed join token.
	CSREnrollment
	// CSRRenewal is a request created by a switch with its current
	// certificate. Every request from the switch group is one, and it is
	// either approved as a renewal or denied.
	CSRRenewal
	// CSRForeignSwitchIdentity is a request from anyone else that asks for
	// a switch identity or a switch group. It is always denied: left
	// pending, one mistaken manual approval would grant a switch's access.
	CSRForeignSwitchIdentity
)

func (k CSRKind) String() string {
	switch k {
	case CSREnrollment:
		return "enrollment"
	case CSRRenewal:
		return "renewal"
	case CSRForeignSwitchIdentity:
		return "foreign"
	default:
		return "other"
	}
}

// ClassifyCSR decides which rule applies to a request. spec.username and
// spec.groups are set by kube-apiserver from the authenticated requester and
// cannot be forged by the client. enrollmentRequester is the user name of the
// provisioning server.
func ClassifyCSR(csr *certificatesv1.CertificateSigningRequest, enrollmentRequester string) CSRKind {
	fromSwitch := slices.Contains(csr.Spec.Groups, api.SwitchIdentityGroup)
	if IsRenewalCSRName(csr.Name) && (!fromSwitch || csr.Spec.SignerName != certificatesv1.KubeAPIServerClientSignerName) {
		// Renewal names are reserved for switch renewals with the
		// kube-apiserver-client signer. Any other request under one, from
		// anyone else or from a switch with another signer, would block a
		// switch's renewal. The approver cannot deny a request for another
		// signer, so these are deleted.
		return CSRForeignSwitchIdentity
	}
	if csr.Spec.SignerName != certificatesv1.KubeAPIServerClientSignerName {
		return CSRNotOurs
	}
	if fromSwitch {
		return CSRRenewal
	}
	if enrollmentRequester != "" && csr.Spec.Username == enrollmentRequester && csr.Labels[CSRLabelEnrollment] == labelTrue {
		return CSREnrollment
	}
	if AsksForSwitchIdentity(csr.Spec.Request) {
		return CSRForeignSwitchIdentity
	}
	return CSRNotOurs
}

// RequestedSwitchName returns the switch name of the first switch identity
// a PEM PKCS#10 request asks for (the <name> in CN switch:<name>:...), or ""
// if there is none.
func RequestedSwitchName(pemData []byte) string {
	block, _ := pem.Decode(pemData)
	if block == nil {
		return ""
	}
	req, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		return ""
	}
	for _, n := range req.Subject.Names {
		if v, ok := n.Value.(string); ok && n.Type.Equal(oidCommonName) {
			if rest, found := strings.CutPrefix(v, "switch:"); found {
				name, _, _ := strings.Cut(rest, ":")
				return name
			}
		}
	}
	return ""
}

// RequestedSwitchIdentities returns the switch identity
// switch:<name>:<tag>:<generation> that a PEM PKCS#10 request asks for in its
// common name, as a slice of at most one. Only Subject.CommonName counts:
// kube-apiserver takes the user name of a client certificate from that field
// alone, so a second CN in the request names no identity the certificate
// carries (kubermatic-labs/sonic-operator#196). A request that does not parse
// asks for none.
func RequestedSwitchIdentities(pemData []byte) []SwitchIdentity {
	block, _ := pem.Decode(pemData)
	if block == nil {
		return nil
	}
	req, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		return nil
	}
	if id, ok := ParseSwitchUsername(req.Subject.CommonName); ok {
		return []SwitchIdentity{id}
	}
	return nil
}

// switchGroupPrefix is the prefix of every group the operator issues
// certificates for (sonic-operator:switches, and the planned
// sonic-operator:switch-containers).
const switchGroupPrefix = "sonic-operator:"

// AsksForSwitchIdentity reports whether a PEM PKCS#10 request asks for a
// switch identity: any common name starting with switch: or any
// organization starting with sonic-operator:. It looks at every subject
// attribute, so a second CN or O cannot hide one. A request that does not
// parse asks for nothing the signer would issue.
func AsksForSwitchIdentity(pemData []byte) bool {
	block, _ := pem.Decode(pemData)
	if block == nil {
		return false
	}
	req, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		return false
	}
	for _, n := range req.Subject.Names {
		v, ok := n.Value.(string)
		if !ok {
			continue
		}
		switch {
		case n.Type.Equal(oidCommonName) && strings.HasPrefix(v, "switch:"):
			return true
		case n.Type.Equal(oidOrganization) && strings.HasPrefix(v, switchGroupPrefix):
			return true
		}
	}
	return false
}

// SwitchIdentity is a parsed switch user name
// switch:<name>:<tag>:<generation>.
type SwitchIdentity struct {
	Name       string
	Tag        string
	Generation int64
}

// Username returns the user name the identity was parsed from.
func (id SwitchIdentity) Username() string {
	return fmt.Sprintf("switch:%s:%s:%d", id.Name, id.Tag, id.Generation)
}

// Of reports whether the identity belongs to this Switch object at the
// given generation: same name, same object (UID tag) and same generation.
func (id SwitchIdentity) Of(sw *api.Switch, generation int64) bool {
	return sw != nil && sw.UID != "" && id.Name == sw.Name && id.Tag == api.SwitchIdentityTag(sw.UID) && id.Generation == generation
}

// ParseSwitchUsername splits a switch identity switch:<name>:<tag>:<generation>.
// Container identities (switch:<name>:<tag>:<generation>:<container>), the
// format without a tag used before, and anything else are not switch
// identities.
func ParseSwitchUsername(username string) (SwitchIdentity, bool) {
	rest, found := strings.CutPrefix(username, "switch:")
	if !found {
		return SwitchIdentity{}, false
	}
	parts := strings.Split(rest, ":")
	if len(parts) != 3 || parts[0] == "" || !isIdentityTag(parts[1]) {
		return SwitchIdentity{}, false
	}
	gen, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil || gen <= 0 || strconv.FormatInt(gen, 10) != parts[2] {
		return SwitchIdentity{}, false
	}
	return SwitchIdentity{Name: parts[0], Tag: parts[1], Generation: gen}, true
}

func isIdentityTag(s string) bool {
	if len(s) != api.SwitchIdentityTagLength {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// IsApproved, IsDenied and IsFailed report the request's final conditions.
func IsApproved(csr *certificatesv1.CertificateSigningRequest) bool {
	return hasCondition(csr, certificatesv1.CertificateApproved)
}

// IsDenied reports whether the request was denied.
func IsDenied(csr *certificatesv1.CertificateSigningRequest) bool {
	return hasCondition(csr, certificatesv1.CertificateDenied)
}

// IsFailed reports whether the signer failed the request.
func IsFailed(csr *certificatesv1.CertificateSigningRequest) bool {
	return hasCondition(csr, certificatesv1.CertificateFailed)
}

// IsIssued reports whether a certificate was issued for the request: the
// signer wrote it to status.certificate. An approved request has none until
// the signer ran, and never gets one if the signer failed it or it was
// deleted first.
func IsIssued(csr *certificatesv1.CertificateSigningRequest) bool {
	return len(csr.Status.Certificate) > 0
}

func hasCondition(csr *certificatesv1.CertificateSigningRequest, t certificatesv1.RequestConditionType) bool {
	for _, c := range csr.Status.Conditions {
		if c.Type == t && c.Status != corev1.ConditionFalse {
			return true
		}
	}
	return false
}

// checkSpec checks the parts of a request that do not depend on the switch:
// signer, usages and lifetime.
func checkSpec(csr *certificatesv1.CertificateSigningRequest) error {
	if csr.Spec.SignerName != certificatesv1.KubeAPIServerClientSignerName {
		return fmt.Errorf("signer %q, want %q", csr.Spec.SignerName, certificatesv1.KubeAPIServerClientSignerName)
	}
	if !slices.Contains(csr.Spec.Usages, certificatesv1.UsageClientAuth) {
		return fmt.Errorf("usages %v do not include %q", csr.Spec.Usages, certificatesv1.UsageClientAuth)
	}
	for _, u := range csr.Spec.Usages {
		switch u {
		case certificatesv1.UsageClientAuth, certificatesv1.UsageDigitalSignature, certificatesv1.UsageKeyEncipherment:
		default:
			return fmt.Errorf("usage %q is not allowed; a switch certificate is for client authentication only", u)
		}
	}
	// Without expirationSeconds the signer's default lifetime applies,
	// one year on kubeadm clusters.
	if csr.Spec.ExpirationSeconds == nil {
		return fmt.Errorf("spec.expirationSeconds is not set; at most %s is allowed", CertificateLifetime)
	}
	life := time.Duration(*csr.Spec.ExpirationSeconds) * time.Second
	if life < MinCertificateLifetime || life > CertificateLifetime {
		return fmt.Errorf("spec.expirationSeconds %d is outside %s to %s", *csr.Spec.ExpirationSeconds, MinCertificateLifetime, CertificateLifetime)
	}
	return nil
}

// RenewalCSRPrefix starts the fixed name of every switch's renewal request.
const RenewalCSRPrefix = "sonic-switch-renewal-"

// RenewalCSRName is the fixed name under which a switch creates its renewal
// request. It is the only CertificateSigningRequest the switch can read
// back and delete (per-switch ClusterRole, resourceNames), so it can collect
// the issued certificate and renew again under the same name.
func RenewalCSRName(switchName string) string {
	return RenewalCSRPrefix + switchName
}

// IsRenewalCSRName reports whether a request name is reserved for renewals.
func IsRenewalCSRName(name string) bool {
	return strings.HasPrefix(name, RenewalCSRPrefix)
}

// CheckRenewal checks a renewal request against the requester's identity:
// the requester must be a switch identity, the request must ask for exactly
// that identity, under the switch's renewal name. Whether the identity still has access (Switch at
// that generation, RoleBinding present) is checked by the caller. It returns
// the requester's identity.
func CheckRenewal(csr *certificatesv1.CertificateSigningRequest) (SwitchIdentity, error) {
	id, ok := ParseSwitchUsername(csr.Spec.Username)
	if !ok {
		return SwitchIdentity{}, fmt.Errorf("requester %q in group %s is not a switch identity switch:<name>:<tag>:<generation>", csr.Spec.Username, api.SwitchIdentityGroup)
	}
	if csr.Name != RenewalCSRName(id.Name) {
		return id, fmt.Errorf("renewal request %s is not named %s, the only request switch %q can read back", csr.Name, RenewalCSRName(id.Name), id.Name)
	}
	if err := checkSpec(csr); err != nil {
		return id, err
	}
	// parseSwitchCSR requires CN == the requester's user name and O exactly
	// [sonic-operator:switches]: a switch can only renew its own identity.
	if _, err := parseSwitchCSR(string(csr.Spec.Request), csr.Spec.Username); err != nil {
		return id, fmt.Errorf("requester %s: %w", csr.Spec.Username, err)
	}
	return id, nil
}

// EnrollmentDecision is the outcome of CheckEnrollment for a valid request.
type EnrollmentDecision int

const (
	// EnrollmentApprove approves now.
	EnrollmentApprove EnrollmentDecision = iota
	// EnrollmentWaitForOperator leaves the request for an operator
	// (spec.enrollment.approval: Manual).
	EnrollmentWaitForOperator
)

// CheckEnrollment checks an enrollment request against the Switch and the
// join token Secret that the provisioning server consumed for it. The CSR's
// annotations only locate the Switch; everything else is checked against
// objects only the manager writes. tokenSecret may be nil when it does not
// exist.
func CheckEnrollment(csr *certificatesv1.CertificateSigningRequest, sw *api.Switch, tokenSecret *corev1.Secret) (EnrollmentDecision, error) {
	if sw.Name != csr.Annotations[CSRAnnotationSwitch] {
		return 0, fmt.Errorf("request names switch %q, not %q", csr.Annotations[CSRAnnotationSwitch], sw.Name)
	}
	if !sw.DeletionTimestamp.IsZero() {
		return 0, fmt.Errorf("switch %q is being deleted", sw.Name)
	}
	gen := sw.Spec.ProvisioningGeneration
	if gen <= 0 {
		return 0, fmt.Errorf("switch %q does not enroll (spec.provisioningGeneration is 0)", sw.Name)
	}
	if !WindowCurrent(sw) {
		return 0, fmt.Errorf("switch %q has no provisioning window for generation %d", sw.Name, gen)
	}
	if err := checkSpec(csr); err != nil {
		return 0, err
	}
	der, err := parseSwitchCSR(string(csr.Spec.Request), api.SwitchIdentityUsername(sw.Name, sw.UID, gen))
	if err != nil {
		return 0, err
	}
	if tokenSecret == nil || !IsTokenSecret(tokenSecret, sw) {
		return 0, fmt.Errorf("switch %q has no join token of the current provisioning window", sw.Name)
	}
	record, err := decodeTokenSecret(tokenSecret)
	if err != nil {
		return 0, err
	}
	if record.Window != WindowKey(sw) || record.ProvisioningGeneration != gen {
		return 0, fmt.Errorf("the join token of switch %q belongs to an earlier provisioning window", sw.Name)
	}
	if !record.redeemed() || record.CSRName != csr.Name || record.CSRHash != csrHash(der) {
		return 0, fmt.Errorf("request %s is not the one the join token of switch %q was redeemed for", csr.Name, sw.Name)
	}
	if Approval(sw) == api.EnrollmentApprovalManual {
		return EnrollmentWaitForOperator, nil
	}
	// The request must have been created while the window was open. The
	// creation timestamp is set by kube-apiserver.
	if !csr.CreationTimestamp.Before(sw.Status.Enrollment.WindowExpiresAt) {
		return 0, fmt.Errorf("request was created after the provisioning window of switch %q closed", sw.Name)
	}
	return EnrollmentApprove, nil
}
