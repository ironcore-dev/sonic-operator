// SPDX-License-Identifier: Apache-2.0

package enrollment

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/pem"
	"strings"
	"testing"
	"time"

	certificatesv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

func TestParseSwitchUsername(t *testing.T) {
	tag := api.SwitchIdentityTag("uid-leaf-1")
	for _, tc := range []struct {
		in   string
		want SwitchIdentity
		ok   bool
	}{
		{"switch:leaf-1:" + tag + ":3", SwitchIdentity{"leaf-1", tag, 3}, true},
		{"switch:leaf-1:3", SwitchIdentity{}, false},
		{"switch:leaf-1:" + tag + ":0", SwitchIdentity{}, false},
		{"switch:leaf-1:" + tag + ":-1", SwitchIdentity{}, false},
		{"switch:leaf-1:" + tag + ":03", SwitchIdentity{}, false},
		{"switch:leaf-1:" + strings.ToUpper(tag) + ":3", SwitchIdentity{}, false},
		{"switch:leaf-1:" + tag[:11] + ":3", SwitchIdentity{}, false},
		{"switch:leaf-1:" + tag, SwitchIdentity{}, false},
		{"switch::" + tag + ":1", SwitchIdentity{}, false},
		{"switch:leaf-1:" + tag + ":3:wirelet", SwitchIdentity{}, false},
		{"system:node:leaf-1", SwitchIdentity{}, false},
		{"leaf-1:3", SwitchIdentity{}, false},
	} {
		got, ok := ParseSwitchUsername(tc.in)
		if got != tc.want || ok != tc.ok {
			t.Errorf("ParseSwitchUsername(%q) = %+v, %v; want %+v, %v", tc.in, got, ok, tc.want, tc.ok)
		}
		if ok && got.Username() != tc.in {
			t.Errorf("Username() = %q, want %q", got.Username(), tc.in)
		}
	}
}

func TestSwitchIdentityOf(t *testing.T) {
	sw := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: "leaf-1", UID: "uid-new"}}
	old, _ := ParseSwitchUsername(api.SwitchIdentityUsername("leaf-1", "uid-deleted", 1))
	cur, _ := ParseSwitchUsername(api.SwitchIdentityUsername("leaf-1", "uid-new", 1))
	if old.Of(sw, 1) {
		t.Error("an identity of a deleted Switch object matches the re-created one")
	}
	if !cur.Of(sw, 1) || cur.Of(sw, 2) {
		t.Error("Of does not match exactly the object and generation")
	}
}

func TestClassifyCSR(t *testing.T) {
	const prov = "system:serviceaccount:sonic-operator-system:sonic-operator-controller-manager"
	mk := func(signer, user string, groups []string, enrollmentLabel bool) *certificatesv1.CertificateSigningRequest {
		csr := &certificatesv1.CertificateSigningRequest{Spec: certificatesv1.CertificateSigningRequestSpec{SignerName: signer, Username: user, Groups: groups}}
		if enrollmentLabel {
			csr.Labels = map[string]string{CSRLabelEnrollment: "true"}
		}
		return csr
	}
	client := certificatesv1.KubeAPIServerClientSignerName
	for _, tc := range []struct {
		name string
		csr  *certificatesv1.CertificateSigningRequest
		want CSRKind
	}{
		{"enrollment", mk(client, prov, nil, true), CSREnrollment},
		{"provisioning server without label", mk(client, prov, nil, false), CSRNotOurs},
		{"label from someone else", mk(client, "alice", []string{"system:authenticated"}, true), CSRNotOurs},
		{"switch renewal", mk(client, "switch:a:1", []string{api.SwitchIdentityGroup, "system:authenticated"}, false), CSRRenewal},
		{"switch claiming enrollment label", mk(client, "switch:a:1", []string{api.SwitchIdentityGroup}, true), CSRRenewal},
		{"other signer", mk("kubernetes.io/kubelet-serving", "switch:a:1", []string{api.SwitchIdentityGroup}, false), CSRNotOurs},
		{"kubelet", mk("kubernetes.io/kube-apiserver-client-kubelet", "system:node:n", []string{"system:nodes"}, false), CSRNotOurs},
	} {
		if got := ClassifyCSR(tc.csr, prov); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
	if got := ClassifyCSR(mk(client, "", nil, true), ""); got != CSRNotOurs {
		t.Errorf("an empty requester must never match enrollment, got %v", got)
	}

	// Anyone else who asks for a switch identity, or for the switch group,
	// is denied: one mistaken manual approval would grant a switch's access.
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	withRequest := func(csr *certificatesv1.CertificateSigningRequest, subject pkix.Name) *certificatesv1.CertificateSigningRequest {
		csr.Spec.Request = []byte(csrPEM(t, key, &x509.CertificateRequest{Subject: subject}))
		return csr
	}
	a1 := api.SwitchIdentityUsername("a", "uid-a", 1)
	alice := []string{"system:authenticated"}
	for _, tc := range []struct {
		name string
		csr  *certificatesv1.CertificateSigningRequest
		want CSRKind
	}{
		{"switch CN from a user", withRequest(mk(client, "alice", alice, false), pkix.Name{CommonName: a1}), CSRForeignSwitchIdentity},
		{"switch group from a user", withRequest(mk(client, "alice", alice, false), pkix.Name{CommonName: "alice", Organization: []string{api.SwitchIdentityGroup}}), CSRForeignSwitchIdentity},
		{"switch identity with the label from a user", withRequest(mk(client, "alice", alice, true), pkix.Name{CommonName: a1, Organization: []string{api.SwitchIdentityGroup}}), CSRForeignSwitchIdentity},
		{"container identity from a user", withRequest(mk(client, "alice", alice, false), pkix.Name{CommonName: a1 + ":wirelet", Organization: []string{"sonic-operator:switch-containers"}}), CSRForeignSwitchIdentity},
		{"switch identity from the provisioning server without the label", withRequest(mk(client, prov, nil, false), pkix.Name{CommonName: a1, Organization: []string{api.SwitchIdentityGroup}}), CSRForeignSwitchIdentity},
		{"enrollment", withRequest(mk(client, prov, nil, true), pkix.Name{CommonName: a1, Organization: []string{api.SwitchIdentityGroup}}), CSREnrollment},
		{"renewal", withRequest(mk(client, a1, []string{api.SwitchIdentityGroup}, false), pkix.Name{CommonName: a1, Organization: []string{api.SwitchIdentityGroup}}), CSRRenewal},
		{"unrelated user request", withRequest(mk(client, "alice", alice, false), pkix.Name{CommonName: "alice", Organization: []string{"devs"}}), CSRNotOurs},
		{"switch identity for another signer", withRequest(mk("example.com/other", "alice", alice, false), pkix.Name{CommonName: a1}), CSRNotOurs},
		{"renewal name from a user", func() *certificatesv1.CertificateSigningRequest {
			c := withRequest(mk("example.com/other", "alice", alice, false), pkix.Name{CommonName: "alice"})
			c.Name = RenewalCSRName("a")
			return c
		}(), CSRForeignSwitchIdentity},
		// A switch squatting another switch's renewal name, or its own, with
		// a signer the approver cannot deny: deleted like any other squat.
		{"renewal name of another switch for another signer", func() *certificatesv1.CertificateSigningRequest {
			c := withRequest(mk("example.com/other", a1, []string{api.SwitchIdentityGroup}, false), pkix.Name{CommonName: a1})
			c.Name = RenewalCSRName("b")
			return c
		}(), CSRForeignSwitchIdentity},
		{"own renewal name for the kubelet-serving signer", func() *certificatesv1.CertificateSigningRequest {
			c := withRequest(mk("kubernetes.io/kubelet-serving", a1, []string{api.SwitchIdentityGroup}, false), pkix.Name{CommonName: a1})
			c.Name = RenewalCSRName("a")
			return c
		}(), CSRForeignSwitchIdentity},
		{"renewal name of another switch from a switch", func() *certificatesv1.CertificateSigningRequest {
			c := withRequest(mk(client, a1, []string{api.SwitchIdentityGroup}, false), pkix.Name{CommonName: a1, Organization: []string{api.SwitchIdentityGroup}})
			c.Name = RenewalCSRName("b")
			return c
		}(), CSRRenewal},
	} {
		if got := ClassifyCSR(tc.csr, prov); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func renewalCSR(t *testing.T, requester, cn string, orgs ...string) *certificatesv1.CertificateSigningRequest {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	return &certificatesv1.CertificateSigningRequest{
		ObjectMeta: metav1.ObjectMeta{Name: RenewalCSRName("a")},
		Spec: certificatesv1.CertificateSigningRequestSpec{
			Request:           []byte(csrPEM(t, key, &x509.CertificateRequest{Subject: pkix.Name{CommonName: cn, Organization: orgs}})),
			SignerName:        certificatesv1.KubeAPIServerClientSignerName,
			ExpirationSeconds: ptr.To(int32(CertificateLifetime.Seconds())),
			Usages:            []certificatesv1.KeyUsage{certificatesv1.UsageClientAuth, certificatesv1.UsageDigitalSignature},
			Username:          requester,
			Groups:            []string{api.SwitchIdentityGroup, "system:authenticated"},
		},
	}
}

func TestCheckRenewal(t *testing.T) {
	g := api.SwitchIdentityGroup
	a1 := api.SwitchIdentityUsername("a", "uid-a", 1)
	for _, tc := range []struct {
		name   string
		csr    func() *certificatesv1.CertificateSigningRequest
		errSub string
	}{
		{"own identity", func() *certificatesv1.CertificateSigningRequest { return renewalCSR(t, a1, a1, g) }, ""},
		{"another switch's identity", func() *certificatesv1.CertificateSigningRequest {
			return renewalCSR(t, a1, api.SwitchIdentityUsername("b", "uid-a", 1), g)
		}, "common name"},
		{"another generation", func() *certificatesv1.CertificateSigningRequest {
			return renewalCSR(t, a1, api.SwitchIdentityUsername("a", "uid-a", 2), g)
		}, "common name"},
		{"identity of an earlier Switch object", func() *certificatesv1.CertificateSigningRequest {
			return renewalCSR(t, a1, api.SwitchIdentityUsername("a", "uid-of-the-deleted-a", 1), g)
		}, "common name"},
		{"identity without object tag", func() *certificatesv1.CertificateSigningRequest {
			return renewalCSR(t, "switch:a:1", "switch:a:1", g)
		}, "not a switch identity"},
		{"extra group", func() *certificatesv1.CertificateSigningRequest {
			return renewalCSR(t, a1, a1, "sonic-operator:admins", g)
		}, "organization"},
		{"system:masters", func() *certificatesv1.CertificateSigningRequest {
			return renewalCSR(t, a1, a1, "system:masters")
		}, "organization"},
		{"container identity as requester", func() *certificatesv1.CertificateSigningRequest {
			return renewalCSR(t, a1+":wirelet", a1+":wirelet", g)
		}, "not a switch identity"},
		{"not under the switch's renewal name", func() *certificatesv1.CertificateSigningRequest {
			c := renewalCSR(t, a1, a1, g)
			c.Name = "renew-a"
			return c
		}, "not named"},
		{"under another switch's renewal name", func() *certificatesv1.CertificateSigningRequest {
			c := renewalCSR(t, a1, a1, g)
			c.Name = RenewalCSRName("b")
			return c
		}, "not named"},
		{"no lifetime", func() *certificatesv1.CertificateSigningRequest {
			c := renewalCSR(t, a1, a1, g)
			c.Spec.ExpirationSeconds = nil
			return c
		}, "expirationSeconds"},
		{"lifetime too long", func() *certificatesv1.CertificateSigningRequest {
			c := renewalCSR(t, a1, a1, g)
			c.Spec.ExpirationSeconds = ptr.To(int32((365 * 24 * time.Hour).Seconds()))
			return c
		}, "expirationSeconds"},
		{"server auth", func() *certificatesv1.CertificateSigningRequest {
			c := renewalCSR(t, a1, a1, g)
			c.Spec.Usages = append(c.Spec.Usages, certificatesv1.UsageServerAuth)
			return c
		}, "not allowed"},
		{"no client auth", func() *certificatesv1.CertificateSigningRequest {
			c := renewalCSR(t, a1, a1, g)
			c.Spec.Usages = []certificatesv1.KeyUsage{certificatesv1.UsageDigitalSignature}
			return c
		}, "client auth"},
	} {
		id, err := CheckRenewal(tc.csr())
		switch {
		case tc.errSub == "" && err != nil:
			t.Errorf("%s: unexpected error %v", tc.name, err)
		case tc.errSub == "" && id.Username() != a1:
			t.Errorf("%s: got %+v", tc.name, id)
		case tc.errSub != "" && (err == nil || !strings.Contains(err.Error(), tc.errSub)):
			t.Errorf("%s: got %v, want an error containing %q", tc.name, err, tc.errSub)
		}
	}
}

func TestCheckEnrollment(t *testing.T) {
	opened := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	newSwitch := func() *api.Switch {
		sw := &api.Switch{
			ObjectMeta: metav1.ObjectMeta{Name: "a", UID: "uid-a"},
			Spec:       api.SwitchSpec{ProvisioningGeneration: 2, SerialNumber: "SN", MacAddress: "aa:bb:cc:00:00:01"},
		}
		w := NewWindowRecord(sw, opened, DefaultWindow)
		w.Annotate(sw)
		sw.Status.Enrollment = w.Status()
		return sw
	}
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	reqPEM := csrPEM(t, key, &x509.CertificateRequest{Subject: pkix.Name{CommonName: api.SwitchIdentityUsername("a", "uid-a", 2), Organization: []string{api.SwitchIdentityGroup}}})
	der, err := parseSwitchCSR(reqPEM, api.SwitchIdentityUsername("a", "uid-a", 2))
	if err != nil {
		t.Fatal(err)
	}
	type fixture struct {
		sw     *api.Switch
		csr    *certificatesv1.CertificateSigningRequest
		secret *corev1.Secret
	}
	setup := func() fixture {
		sw := newSwitch()
		name := csrName("a", 2, WindowKey(sw), csrHash(der))
		csr := newCSR(sw, name, der, *sw.Status.Enrollment.WindowExpiresAt, CertificateLifetime)
		csr.CreationTimestamp = metav1.Time{Time: opened.Add(time.Minute)}
		secret := newTokenSecret(DefaultNamespace, sw)
		encodeTokenSecret(secret, &tokenRecord{
			TokenHash: hashToken("t"), SerialNumber: "SN", MACAddress: "aa:bb:cc:00:00:01", ProvisioningGeneration: 2,
			Window: WindowKey(sw), ExpiresAt: opened.Add(DefaultWindow), IssuedAt: opened,
			RedeemedAt: opened.Add(time.Minute), CSRHash: csrHash(der), CSRName: name,
		})
		return fixture{sw, csr, secret}
	}

	f := setup()
	if d, err := CheckEnrollment(f.csr, f.sw, f.secret); err != nil || d != EnrollmentApprove {
		t.Fatalf("valid request: %v %v", d, err)
	}
	f = setup()
	f.sw.Spec.Enrollment = &api.SwitchEnrollment{Approval: api.EnrollmentApprovalManual}
	if d, err := CheckEnrollment(f.csr, f.sw, f.secret); err != nil || d != EnrollmentWaitForOperator {
		t.Fatalf("manual: %v %v", d, err)
	}

	for _, tc := range []struct {
		name   string
		mutate func(*fixture)
		errSub string
	}{
		{"generation bumped since", func(f *fixture) { f.sw.Spec.ProvisioningGeneration = 3 }, "no provisioning window"},
		{"window reopened since", func(f *fixture) {
			w := NewWindowRecord(f.sw, opened.Add(time.Hour), DefaultWindow)
			w.Annotate(f.sw)
			f.sw.Status.Enrollment = w.Status()
		}, "earlier provisioning window"},
		{"window only in status", func(f *fixture) { delete(f.sw.Annotations, WindowAnnotation) }, "no provisioning window"},
		{"window extended through status", func(f *fixture) {
			f.sw.Status.Enrollment.WindowExpiresAt = &metav1.Time{Time: opened.Add(time.Hour)}
		}, "no provisioning window"},
		{"created after the window", func(f *fixture) {
			f.csr.CreationTimestamp = metav1.Time{Time: opened.Add(DefaultWindow + time.Second)}
		}, "after the provisioning window"},
		{"no token", func(f *fixture) { f.secret = nil }, "no join token"},
		{"token of another switch", func(f *fixture) { f.secret.OwnerReferences[0].UID = "other" }, "no join token"},
		{"different request under the redeemed name", func(f *fixture) {
			other, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			f.csr.Spec.Request = []byte(csrPEM(t, other, &x509.CertificateRequest{Subject: pkix.Name{CommonName: api.SwitchIdentityUsername("a", "uid-a", 2), Organization: []string{api.SwitchIdentityGroup}}}))
		}, "not the one"},
		{"different name", func(f *fixture) { f.csr.Name = "something-else" }, "not the one"},
		{"annotation names another switch", func(f *fixture) { f.csr.Annotations[CSRAnnotationSwitch] = "b" }, "names switch"},
		{"lifetime too long", func(f *fixture) { f.csr.Spec.ExpirationSeconds = ptr.To(int32(400 * 24 * 3600)) }, "expirationSeconds"},
		{"Switch object re-created since", func(f *fixture) { f.sw.UID = "uid-a-recreated"; f.secret.OwnerReferences[0].UID = "uid-a-recreated" }, "common name"},
		{"switch being deleted", func(f *fixture) { f.sw.DeletionTimestamp = &metav1.Time{Time: opened} }, "being deleted"},
	} {
		f := setup()
		tc.mutate(&f)
		_, err := CheckEnrollment(f.csr, f.sw, f.secret)
		if err == nil || !strings.Contains(err.Error(), tc.errSub) {
			t.Errorf("%s: got %v, want an error containing %q", tc.name, err, tc.errSub)
		}
	}
}

// The enrollment request of a Switch named renewal-<x> must not fall into
// the names reserved for renewals: the approver would take the provisioning
// server's request for a squat, deny it and delete it, and the switch could
// never enroll.
func TestEnrollmentOfASwitchNamedRenewalIsAnEnrollment(t *testing.T) {
	const prov = "system:serviceaccount:sonic-operator-system:sonic-operator-controller-manager"
	name := csrName("renewal-leaf1", 1, "w", "h")
	csr := &certificatesv1.CertificateSigningRequest{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{CSRLabelEnrollment: "true"}},
		Spec:       certificatesv1.CertificateSigningRequestSpec{SignerName: certificatesv1.KubeAPIServerClientSignerName, Username: prov},
	}
	if got := ClassifyCSR(csr, prov); got != CSREnrollment {
		t.Fatalf("enrollment request %s of Switch renewal-leaf1 classified %v, want enrollment", name, got)
	}
}

// Enrollment and renewal request names come from disjoint name spaces for
// every valid Switch name, also names built to look like the other kind's.
func TestEnrollmentAndRenewalNamesNeverOverlap(t *testing.T) {
	longest := strings.Repeat("a", 42) // metadata.name plus generation digits fit 43 characters
	switches := []string{
		"leaf1", "renewal", "renewal-leaf1", "renewal-x-g1-0123456789ab", "x", "x-g1-0123456789ab",
		"enrollment-x", "sonic-switch-renewal-x", "sonic-enrollment-x", longest, "renewal-" + longest[8:],
	}
	renewals := map[string]string{}
	for _, sw := range switches {
		renewals[RenewalCSRName(sw)] = sw
	}
	for _, sw := range switches {
		for _, gen := range []int64{1, 9, 10, 1 << 40} {
			name := csrName(sw, gen, "window", "hash")
			if IsRenewalCSRName(name) {
				t.Errorf("enrollment request %s of Switch %q is a reserved renewal name", name, sw)
			}
			if other, ok := renewals[name]; ok {
				t.Errorf("enrollment request %s of Switch %q is the renewal name of Switch %q", name, sw, other)
			}
			if !strings.HasPrefix(name, EnrollmentCSRPrefix) || len(name) > 253 {
				t.Errorf("enrollment request name %q", name)
			}
		}
		if r := RenewalCSRName(sw); strings.HasPrefix(r, EnrollmentCSRPrefix) || len(r) > 253 {
			t.Errorf("renewal request name %q", r)
		}
	}
	if strings.HasPrefix(EnrollmentCSRPrefix, RenewalCSRPrefix) || strings.HasPrefix(RenewalCSRPrefix, EnrollmentCSRPrefix) {
		t.Fatalf("prefixes %q and %q overlap", EnrollmentCSRPrefix, RenewalCSRPrefix)
	}
}

// kubermatic-labs/sonic-operator#196, item 2: kube-apiserver takes the user
// name from Subject.CommonName alone, so a request with several CNs asks for
// the identity in that field and for no other.
func TestRequestedSwitchIdentitiesOnlyTheCommonName(t *testing.T) {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	a1 := api.SwitchIdentityUsername("a", "uid-a", 1)
	a2 := api.SwitchIdentityUsername("a", "uid-a", 2)
	// pkix.Name writes a single CN; the raw subject carries two.
	raw, err := asn1.Marshal(pkix.RDNSequence{
		{{Type: oidCommonName, Value: a1}},
		{{Type: oidCommonName, Value: a2}},
	})
	if err != nil {
		t.Fatal(err)
	}
	req := csrPEM(t, key, &x509.CertificateRequest{RawSubject: raw})
	block, _ := pem.Decode([]byte(req))
	parsed, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	want, ok := ParseSwitchUsername(parsed.Subject.CommonName)
	if !ok {
		t.Fatalf("the parsed common name %q is no switch identity", parsed.Subject.CommonName)
	}
	got := RequestedSwitchIdentities([]byte(req))
	if len(got) != 1 || got[0] != want {
		t.Errorf("RequestedSwitchIdentities = %+v, want only %+v (the common name kube-apiserver uses)", got, want)
	}

	single := csrPEM(t, key, &x509.CertificateRequest{Subject: pkix.Name{CommonName: a1}})
	if got := RequestedSwitchIdentities([]byte(single)); len(got) != 1 || got[0].Username() != a1 {
		t.Errorf("RequestedSwitchIdentities = %+v, want %s", got, a1)
	}
	other := csrPEM(t, key, &x509.CertificateRequest{Subject: pkix.Name{CommonName: "alice"}})
	if got := RequestedSwitchIdentities([]byte(other)); len(got) != 0 {
		t.Errorf("RequestedSwitchIdentities = %+v, want none", got)
	}
}
