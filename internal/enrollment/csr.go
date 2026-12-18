// SPDX-License-Identifier: Apache-2.0

package enrollment

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"strconv"
	"time"

	certificatesv1 "k8s.io/api/certificates/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// Labels and annotations on enrollment CertificateSigningRequests. The
// approver reads them together with the Switch; they are informational and
// never sufficient on their own.
const (
	CSRLabelEnrollment                  = "sonic.k8c.io/enrollment"
	labelTrue                           = "true"
	CSRAnnotationSwitch                 = "sonic.k8c.io/switch"
	CSRAnnotationProvisioningGeneration = "sonic.k8c.io/provisioning-generation"
	CSRAnnotationApproval               = "sonic.k8c.io/enrollment-approval"
	CSRAnnotationWindowExpiresAt        = "sonic.k8c.io/provisioning-window-expires-at"

	maxCSRBytes = 16 << 10
)

// parseSwitchCSR parses a PEM PKCS#10 request and checks that it asks for
// exactly the switch identity wantCN (SwitchIdentityUsername), with a sound key and
// nothing else: no SANs, no further subject fields, no extensions.
func parseSwitchCSR(pemData string, wantCN string) ([]byte, error) {
	if len(pemData) > maxCSRBytes {
		return nil, fmt.Errorf("certificate request is larger than %d bytes", maxCSRBytes)
	}
	block, rest := pem.Decode([]byte(pemData))
	if block == nil || block.Type != "CERTIFICATE REQUEST" {
		return nil, fmt.Errorf("certificate request is not a PEM CERTIFICATE REQUEST block")
	}
	if len(bytes.TrimSpace(rest)) != 0 {
		return nil, fmt.Errorf("certificate request has trailing data")
	}
	req, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parsing certificate request: %w", err)
	}
	if err := req.CheckSignature(); err != nil {
		return nil, fmt.Errorf("certificate request signature: %w", err)
	}
	if req.Subject.CommonName != wantCN {
		return nil, fmt.Errorf("certificate request common name %q, want %q", req.Subject.CommonName, wantCN)
	}
	if len(req.Subject.Organization) != 1 || req.Subject.Organization[0] != api.SwitchIdentityGroup {
		return nil, fmt.Errorf("certificate request organization %q, want exactly [%q]", req.Subject.Organization, api.SwitchIdentityGroup)
	}
	// The parsed fields hide what the raw subject may carry: parsing never
	// fills ExtraNames, keeps only the last of several common names, and
	// flattens multi-valued RDNs. Check the raw subject attribute by
	// attribute instead.
	if err := checkRawSubject(req.RawSubject, wantCN); err != nil {
		return nil, err
	}
	if err := checkAttributes(req.RawTBSCertificateRequest); err != nil {
		return nil, err
	}
	if len(req.DNSNames)+len(req.EmailAddresses)+len(req.IPAddresses)+len(req.URIs) != 0 {
		return nil, fmt.Errorf("certificate request must not carry subject alternative names")
	}
	if len(req.Extensions) != 0 {
		return nil, fmt.Errorf("certificate request must not carry extensions")
	}
	switch k := req.PublicKey.(type) {
	case *ecdsa.PublicKey:
		if k.Curve != elliptic.P256() && k.Curve != elliptic.P384() {
			return nil, fmt.Errorf("certificate request uses an unsupported elliptic curve")
		}
	case ed25519.PublicKey:
	case *rsa.PublicKey:
		if k.N.BitLen() < 2048 {
			return nil, fmt.Errorf("certificate request RSA key is shorter than 2048 bits")
		}
	default:
		return nil, fmt.Errorf("certificate request uses an unsupported key type %T", req.PublicKey)
	}
	return block.Bytes, nil
}

// oidExtensionRequest is the PKCS#9 extensionRequest attribute, the only
// CSR attribute allowed (and it may carry no extensions, see above).
var oidExtensionRequest = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 9, 14}

// checkRawSubject requires the subject to be exactly two single-valued RDNs,
// one CN equal to wantCN and one O equal to the switch group, in either
// order, and nothing else.
func checkRawSubject(raw []byte, wantCN string) error {
	var rdns pkix.RDNSequence
	rest, err := asn1.Unmarshal(raw, &rdns)
	if err != nil || len(rest) != 0 {
		return fmt.Errorf("certificate request subject does not parse")
	}
	if len(rdns) != 2 {
		return fmt.Errorf("certificate request subject has %d RDNs, want exactly CN and O", len(rdns))
	}
	var cn, o int
	for _, rdn := range rdns {
		if len(rdn) != 1 {
			return fmt.Errorf("certificate request subject has a multi-valued RDN")
		}
		v, ok := rdn[0].Value.(string)
		switch {
		case !ok:
			return fmt.Errorf("certificate request subject attribute %v is not a string", rdn[0].Type)
		case rdn[0].Type.Equal(oidCommonName) && v == wantCN:
			cn++
		case rdn[0].Type.Equal(oidOrganization) && v == api.SwitchIdentityGroup:
			o++
		default:
			return fmt.Errorf("certificate request subject has an attribute other than CN %q and O %q", wantCN, api.SwitchIdentityGroup)
		}
	}
	if cn != 1 || o != 1 {
		return fmt.Errorf("certificate request subject must have exactly one CN and one O")
	}
	return nil
}

// checkAttributes rejects every CSR attribute except extensionRequest.
// x509.CertificateRequest.Attributes silently skips attributes whose value
// is not a set of AttributeTypeAndValue (challengePassword, for example),
// so the attributes are read from the raw request.
func checkAttributes(rawTBS []byte) error {
	var tbs struct {
		Version       int
		Subject       asn1.RawValue
		PublicKey     asn1.RawValue
		RawAttributes []asn1.RawValue `asn1:"tag:0"`
	}
	if rest, err := asn1.Unmarshal(rawTBS, &tbs); err != nil || len(rest) != 0 {
		return fmt.Errorf("certificate request does not parse")
	}
	for _, raw := range tbs.RawAttributes {
		var attr struct {
			Type   asn1.ObjectIdentifier
			Values asn1.RawValue `asn1:"set"`
		}
		if rest, err := asn1.Unmarshal(raw.FullBytes, &attr); err != nil || len(rest) != 0 {
			return fmt.Errorf("certificate request has an attribute that does not parse")
		}
		if !attr.Type.Equal(oidExtensionRequest) {
			return fmt.Errorf("certificate request must not carry attribute %v", attr.Type)
		}
	}
	return nil
}

func csrHash(der []byte) string {
	sum := sha256.Sum256(der)
	return hex.EncodeToString(sum[:])
}

// EnrollmentCSRPrefix starts the name of every enrollment request. It is
// disjoint from RenewalCSRPrefix: neither is a prefix of the other, so no
// enrollment request of any Switch, whatever its name, is ever taken for a
// renewal. An earlier version named enrollment requests
// sonic-switch-<name>-..., which for a Switch named renewal-<x> fell into
// the renewal names, and the approver denied and deleted them.
const EnrollmentCSRPrefix = "sonic-enrollment-"

// csrName is deterministic per switch, window and request, so that a retried
// redemption of the same request finds the same object, while re-enrollment
// with the same key in a later window gets a new one.
func csrName(switchName string, generation int64, window, hash string) string {
	name := switchName
	// Keep within the 253 characters of a DNS subdomain.
	if len(name) > 200 {
		name = name[:200]
	}
	sum := sha256.Sum256([]byte(window + "\x00" + hash))
	return fmt.Sprintf("%s%s-g%d-%s", EnrollmentCSRPrefix, name, generation, hex.EncodeToString(sum[:])[:12])
}

// newCSR builds the CertificateSigningRequest for a redeemed join token,
// asking for a certificate of the given lifetime.
func newCSR(sw *api.Switch, name string, der []byte, windowExpires metav1.Time, lifetime time.Duration) *certificatesv1.CertificateSigningRequest {
	return &certificatesv1.CertificateSigningRequest{
		ObjectMeta: metav1.ObjectMeta{
			Name:   name,
			Labels: map[string]string{CSRLabelEnrollment: labelTrue},
			Annotations: map[string]string{
				CSRAnnotationSwitch:                 sw.Name,
				CSRAnnotationProvisioningGeneration: strconv.FormatInt(sw.Spec.ProvisioningGeneration, 10),
				CSRAnnotationApproval:               string(Approval(sw)),
				CSRAnnotationWindowExpiresAt:        windowExpires.UTC().Format("2006-01-02T15:04:05Z"),
			},
		},
		Spec: certificatesv1.CertificateSigningRequestSpec{
			Request:           pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}),
			SignerName:        certificatesv1.KubeAPIServerClientSignerName,
			ExpirationSeconds: ptr.To(int32(lifetime.Seconds())),
			Usages:            []certificatesv1.KeyUsage{certificatesv1.UsageClientAuth},
		},
	}
}
