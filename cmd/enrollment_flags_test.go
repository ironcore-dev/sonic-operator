// SPDX-License-Identifier: Apache-2.0

package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"flag"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/kubermatic-labs/sonic-operator/internal/enrollment"
)

func testCA(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "ca"}, NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func TestEnrollmentFlags(t *testing.T) {
	ca := testCA(t)
	parse := func(args ...string) *enrollmentFlags {
		t.Helper()
		f := &enrollmentFlags{readFile: func(string) ([]byte, error) { return ca, nil }}
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		f.bind(fs)
		if err := fs.Parse(args); err != nil {
			t.Fatal(err)
		}
		return f
	}

	f := parse("--enable-enrollment")
	if f.window != 30*time.Minute || f.namespace != "sonic-enrollment" || f.certLifetime != enrollment.CertificateLifetime {
		t.Fatalf("defaults: window %v namespace %q certificate lifetime %v", f.window, f.namespace, f.certLifetime)
	}
	if f := parse("--enrollment-certificate-lifetime=10m"); f.certLifetime != 10*time.Minute || enrollment.ValidateCertificateLifetime(f.certLifetime) != nil {
		t.Fatalf("--enrollment-certificate-lifetime=10m: %v", f.certLifetime)
	}
	if _, err := f.ztpOptions(nil, ca, ""); err == nil {
		t.Error("accepted a missing --enrollment-apiserver-url")
	}

	opts, err := parse("--enrollment-apiserver-url=https://api.example:6443").ztpOptions(nil, ca, "")
	if err != nil {
		t.Fatal(err)
	}
	if string(opts.APIServerCABundle) != string(ca) || opts.Switchlet != nil {
		t.Errorf("unexpected options %+v", opts)
	}

	opts, err = parse("--enrollment-apiserver-url=https://api.example:6443", "--enrollment-apiserver-ca-file=/ca.pem",
		"--switchlet-artifact-digest=sha256:"+strings.Repeat("a", 64)).ztpOptions(nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if opts.Switchlet == nil || opts.Switchlet.Digest == "" {
		t.Errorf("switchlet artifact missing: %+v", opts)
	}

	for _, args := range [][]string{
		{"--enrollment-apiserver-url=http://api.example:6443"},
		{"--enrollment-apiserver-url=https://api.example:6443", "--switchlet-artifact-digest=sha256:short"},
		{"--enrollment-apiserver-url=https://api.example:6443", "--switchlet-artifact-url=https://x/y"},
	} {
		if _, err := parse(args...).ztpOptions(nil, ca, ""); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
}

func TestCSRApproverFlags(t *testing.T) {
	parse := func(args ...string) *enrollmentFlags {
		t.Helper()
		f := &enrollmentFlags{}
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		f.bind(fs)
		if err := fs.Parse(args); err != nil {
			t.Fatal(err)
		}
		return f
	}
	if f := parse(); f.csrApprover || f.validateApprover(true, []string{"--allow-network-config"}) != nil {
		t.Fatalf("the approver must be off by default, and nothing is checked when it is off")
	}
	const requester = "--csr-approver-enrollment-requester=system:serviceaccount:ns:prov"
	// The approver never shares a process with enrollment, the provisioning
	// server or other controllers, and there is no override.
	for _, tc := range []struct {
		name          string
		args          []string
		httpServer    bool
		otherFeatures []string
		errSub        string
	}{
		{"with enrollment", []string{"--enable-csr-approver", "--enable-enrollment", requester}, false, nil, "--enable-enrollment"},
		{"with the provisioning server", []string{"--enable-csr-approver", requester}, true, nil, "--http-server-address"},
		{"with other controllers", []string{"--enable-csr-approver", requester}, false, []string{"--enable-switchconfig-compiler"}, "--enable-switchconfig-compiler"},
		{"without the provisioning server's user name", []string{"--enable-csr-approver"}, false, nil, "--csr-approver-enrollment-requester"},
	} {
		err := parse(tc.args...).validateApprover(tc.httpServer, tc.otherFeatures)
		if err == nil || !strings.Contains(err.Error(), tc.errSub) {
			t.Errorf("%s: got %v, want an error containing %q", tc.name, err, tc.errSub)
		}
	}
	f := parse("--enable-csr-approver", requester)
	if err := f.validateApprover(false, nil); err != nil {
		t.Fatal(err)
	}
	if f.enrollmentRequester != "system:serviceaccount:ns:prov" {
		t.Fatalf("requester %q", f.enrollmentRequester)
	}
}

func TestEnrollmentRateLimitFlags(t *testing.T) {
	parse := func(args ...string) *enrollmentFlags {
		t.Helper()
		f := &enrollmentFlags{}
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		f.bind(fs)
		if err := fs.Parse(args); err != nil {
			t.Fatal(err)
		}
		return f
	}
	want := enrollment.RateLimit{
		PerSource: enrollment.DefaultRatePerSource, PerSourceBurst: enrollment.DefaultRatePerSourceBurst,
		Global: enrollment.DefaultRateGlobal, GlobalBurst: enrollment.DefaultRateGlobalBurst,
	}
	if got, err := parse().rateLimit(); err != nil || got != want {
		t.Fatalf("defaults: %+v, %v; want %+v", got, err, want)
	}
	want = enrollment.RateLimit{PerSource: 5, PerSourceBurst: 40, Global: 200, GlobalBurst: 800}
	got, err := parse("--enrollment-rate-per-source=5", "--enrollment-rate-per-source-burst=40",
		"--enrollment-rate-global=200", "--enrollment-rate-global-burst=800").rateLimit()
	if err != nil || got != want {
		t.Fatalf("got %+v, %v; want %+v", got, err, want)
	}
	for _, arg := range []string{
		"--enrollment-rate-per-source=0", "--enrollment-rate-per-source-burst=0",
		"--enrollment-rate-global=-1", "--enrollment-rate-global-burst=0",
	} {
		if _, err := parse(arg).rateLimit(); err == nil {
			t.Errorf("accepted %s", arg)
		}
	}
}
