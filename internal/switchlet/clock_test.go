// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A switch whose clock is behind the signer's backdated notBefore holds a
// certificate that is not valid yet by its own clock. That is clock skew,
// not expiry: rotation keeps the certificate, reports the skew and does
// not re-enroll.
func TestRotationKeepsACertificateNotYetValid(t *testing.T) {
	ca := newTestCA(t)
	creds, err := OpenCredentials(credentialDir(t))
	if err != nil {
		t.Fatal(err)
	}
	key, _ := creds.Key()
	now := time.Now()
	if err := creds.Install(ca.signRequest(t, mustCSR(t, key, testUser), now.Add(10*time.Minute), now.Add(time.Hour)), testUser); err != nil {
		t.Fatal(err)
	}
	_, issued := creds.Current()
	var reenrolled atomic.Int32
	s, err := New(Config{
		Endpoint: Endpoint{Server: "https://127.0.0.1:1"}, Credentials: creds, Name: "leaf1", Username: testUser, Applier: nopApplier{}, Logf: t.Logf,
		Renewal: &RenewalConfig{Retry: 10 * time.Millisecond, Reenroll: func(context.Context) error {
			reenrolled.Add(1)
			return nil
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	s.rotate(ctx)
	if n := reenrolled.Load(); n != 0 {
		t.Fatalf("re-enrolled %d times with a certificate that is not valid yet", n)
	}
	if _, leaf := creds.Current(); leaf.SerialNumber.Cmp(issued.SerialNumber) != 0 {
		t.Fatal("the certificate was replaced")
	}
	if p := s.RenewalProblem(); p == nil || !strings.Contains(p.Error(), "clock") {
		t.Fatalf("renewal problem: %v", p)
	}
}

func TestCertificateValidity(t *testing.T) {
	ca := newTestCA(t)
	creds, err := OpenCredentials(credentialDir(t))
	if err != nil {
		t.Fatal(err)
	}
	key, _ := creds.Key()
	now := time.Now()
	if err := creds.Install(ca.signRequest(t, mustCSR(t, key, testUser), now, now.Add(time.Hour)), testUser); err != nil {
		t.Fatal(err)
	}
	_, leaf := creds.Current()
	for _, tc := range []struct {
		at                     time.Time
		valid, notYet, expired bool
	}{
		{at: now.Add(-time.Minute), notYet: true},
		{at: now.Add(time.Minute), valid: true},
		{at: now.Add(2 * time.Hour), expired: true},
	} {
		if Valid(leaf, tc.at) != tc.valid || NotYetValid(leaf, tc.at) != tc.notYet || Expired(leaf, tc.at) != tc.expired {
			t.Errorf("at %s: valid %v notYet %v expired %v", tc.at, Valid(leaf, tc.at), NotYetValid(leaf, tc.at), Expired(leaf, tc.at))
		}
	}
	if !Expired(nil, now) || NotYetValid(nil, now) {
		t.Error("no certificate")
	}
}
