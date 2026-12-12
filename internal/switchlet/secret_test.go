// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"errors"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// Only a Secret or key that does not exist is SecretMissing. Any other
// error reading the Secret is retried without a status write, so that a
// transient error does not report a misleading reason.
func TestSecretMissingOnlyForAMissingSecretOrKey(t *testing.T) {
	gr := schema.GroupResource{Resource: "secrets"}
	for _, tc := range []struct {
		name    string
		secret  *corev1.Secret
		err     error
		missing bool
	}{
		{name: "no Secret", missing: true},
		{name: "no key", secret: &corev1.Secret{Data: map[string][]byte{"other": []byte("x")}}, missing: true},
		{name: "unavailable", err: apierrors.NewServiceUnavailable("etcd")},
		{name: "timeout", err: apierrors.NewTimeoutError("slow", 1)},
		{name: "forbidden", err: apierrors.NewForbidden(gr, "leaf1", errors.New("denied"))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ca := newTestCA(t)
			creds, err := OpenCredentials(credentialDir(t))
			if err != nil {
				t.Fatal(err)
			}
			key, _ := creds.Key()
			if err := creds.Install(ca.signRequest(t, mustCSR(t, key, testUser), time.Now().Add(-time.Minute), time.Now().Add(time.Hour)), testUser); err != nil {
				t.Fatal(err)
			}
			sc := &api.SwitchConfig{TypeMeta: metav1.TypeMeta{Kind: "SwitchConfig", APIVersion: api.GroupVersion.String()},
				ObjectMeta: metav1.ObjectMeta{Name: "leaf1", Namespace: api.SwitchConfigNamespace, UID: "uid-1", Generation: 1, ResourceVersion: "7"},
				Spec:       api.SwitchConfigSpec{SchemaVersion: 1, BGPPeers: []api.SwitchConfigBGPPeer{{VRF: "default", Address: "192.0.2.2", RemoteASN: 65002, PasswordSecretKey: "bgp-password"}}}}
			f := newFakeAPI(t, ca, sc)
			s, err := New(Config{Endpoint: f.endpoint(), Credentials: creds, Name: "leaf1", Username: testUser, Applier: nopApplier{}, Logf: t.Logf, RequestTimeout: 5 * time.Second})
			if err != nil {
				t.Fatal(err)
			}
			core := fake.NewClientset()
			if tc.secret != nil {
				tc.secret.Name, tc.secret.Namespace = "leaf1", api.SwitchConfigNamespace
				if err := core.Tracker().Add(tc.secret); err != nil {
					t.Fatal(err)
				}
			}
			if tc.err != nil {
				core.PrependReactor("get", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, tc.err })
			}
			s.clients.core = core
			if err := s.informer.GetStore().Add(sc); err != nil {
				t.Fatal(err)
			}
			if retry := s.Sync(t.Context()); retry != retryBackoff {
				t.Fatalf("Sync returned %s, want a retry with backoff", retry)
			}
			f.mu.Lock()
			writes := f.statusWrites
			f.mu.Unlock()
			if tc.missing && writes == 0 {
				t.Fatal("a missing Secret or key was not reported")
			}
			if !tc.missing && writes != 0 {
				t.Fatalf("%d status writes for a transient error", writes)
			}
		})
	}
}
