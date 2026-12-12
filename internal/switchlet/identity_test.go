// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

const newIdentity = "switch:leaf1:0123456789ab:2"

// identityFixture is a switchlet with a certificate for testUser that is
// valid for an hour, so that neither renewal nor expiry is due, and a
// bootstrap whose identity the test sets.
type identityFixture struct {
	s          *Switchlet
	creds      *Credentials
	bootstrap  atomic.Value // [2]string{switch, username}
	reenrolled atomic.Int32
}

func newIdentityFixture(t *testing.T, interval time.Duration) *identityFixture {
	t.Helper()
	ca := newTestCA(t)
	creds, err := OpenCredentials(credentialDir(t))
	if err != nil {
		t.Fatal(err)
	}
	key, _ := creds.Key()
	now := time.Now()
	if err := creds.Install(ca.signRequest(t, mustCSR(t, key, testUser), now.Add(-time.Minute), now.Add(time.Hour)), testUser); err != nil {
		t.Fatal(err)
	}
	f := &identityFixture{creds: creds}
	f.bootstrap.Store([2]string{"leaf1", testUser})
	f.s, err = New(Config{
		Endpoint: Endpoint{Server: "https://127.0.0.1:1"}, Credentials: creds, Name: "leaf1", Username: testUser, Applier: nopApplier{}, Logf: t.Logf,
		Renewal: &RenewalConfig{
			Retry: 10 * time.Millisecond, IdentityInterval: interval,
			Identity: func() (string, string, error) {
				b := f.bootstrap.Load().([2]string)
				return b[0], b[1], nil
			},
			// Like enrollSwitch: enroll as the bootstrap's identity with the
			// existing key.
			Reenroll: func(context.Context) error {
				f.reenrolled.Add(1)
				b := f.bootstrap.Load().([2]string)
				csr, err := creds.EnrollmentRequest(b[1])
				if err != nil {
					return err
				}
				return creds.Install(ca.signRequest(t, csr, time.Now().Add(-time.Minute), time.Now().Add(time.Hour)), b[1])
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *identityFixture) run(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); f.s.rotate(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
}

// ZTP after a bumped spec.provisioningGeneration writes a bootstrap with a
// new identity while the old certificate is still valid. The cluster
// revoked the old identity, so the switchlet re-enrolls as the new one
// without a restart, once.
func TestRotationReenrollsWhenTheBootstrapNamesANewIdentity(t *testing.T) {
	f := newIdentityFixture(t, 20*time.Millisecond)
	f.run(t)
	time.Sleep(100 * time.Millisecond)
	if n := f.reenrolled.Load(); n != 0 {
		t.Fatalf("re-enrolled %d times with an unchanged bootstrap", n)
	}
	f.bootstrap.Store([2]string{"leaf1", newIdentity})
	waitFor(t, "re-enrollment as the new identity", func() bool { return f.s.Username() == newIdentity })
	time.Sleep(100 * time.Millisecond)
	if n := f.reenrolled.Load(); n != 1 {
		t.Fatalf("re-enrolled %d times, want 1", n)
	}
}

// A bootstrap for another switch is not this switchlet's identity: it
// does not re-enroll as that switch.
func TestRotationIgnoresABootstrapOfAnotherSwitch(t *testing.T) {
	f := newIdentityFixture(t, 20*time.Millisecond)
	f.bootstrap.Store([2]string{"leaf2", "switch:leaf2:0123456789ab:1"})
	f.run(t)
	time.Sleep(200 * time.Millisecond)
	if n := f.reenrolled.Load(); n != 0 || f.s.Username() != testUser {
		t.Fatalf("re-enrolled %d times as %s for another switch's bootstrap", n, f.s.Username())
	}
}

// A request refused with 403 or 401 makes the switchlet read the bootstrap
// at once, not only on the next interval.
func TestRefusedRequestChecksTheBootstrapIdentity(t *testing.T) {
	f := newIdentityFixture(t, time.Hour)
	f.run(t)
	// Let rotation pass its first check, of the unchanged bootstrap.
	time.Sleep(100 * time.Millisecond)
	f.bootstrap.Store([2]string{"leaf1", newIdentity})
	time.Sleep(100 * time.Millisecond)
	if n := f.reenrolled.Load(); n != 0 {
		t.Fatalf("re-enrolled %d times before the interval or a refusal", n)
	}
	f.s.refused(errors.New("connection reset"))
	time.Sleep(100 * time.Millisecond)
	if n := f.reenrolled.Load(); n != 0 {
		t.Fatalf("re-enrolled %d times after an error that is no refusal", n)
	}
	f.s.refused(apierrors.NewForbidden(schema.GroupResource{Resource: "leases"}, "leaf1", errors.New("denied")))
	waitFor(t, "re-enrollment after a refusal", func() bool { return f.s.Username() == newIdentity })
}
