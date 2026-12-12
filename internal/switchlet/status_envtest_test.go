// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"context"
	"crypto/x509"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// envtestAssets returns the envtest binaries, or "" when there are none.
func envtestAssets() string {
	if dir := os.Getenv("KUBEBUILDER_ASSETS"); dir != "" {
		return dir
	}
	entries, err := os.ReadDir(filepath.Join("..", "..", "bin", "k8s"))
	if err != nil {
		return ""
	}
	for _, e := range entries {
		if e.IsDir() {
			return filepath.Join("..", "..", "bin", "k8s", e.Name())
		}
	}
	return ""
}

// statusEnv starts kube-apiserver with the CRDs and returns an admin client
// and the switchlet's clients for an admin identity.
func statusEnv(t *testing.T) (client.Client, *kubeClients) {
	t.Helper()
	assets := envtestAssets()
	if assets == "" {
		t.Skip("envtest binaries not found; run make setup-envtest or make test")
	}
	env := &envtest.Environment{CRDDirectoryPaths: []string{filepath.Join("..", "..", "config", "crd", "bases")}, ErrorIfCRDPathMissing: true, BinaryAssetsDirectory: assets}
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = env.Stop() })
	s := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(s)
	_ = api.AddToScheme(s)
	admin, err := client.New(cfg, client.Options{Scheme: s})
	if err != nil {
		t.Fatal(err)
	}
	if err := admin.Create(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: api.SwitchConfigNamespace}}); err != nil {
		t.Fatal(err)
	}
	user, err := env.AddUser(envtest.User{Name: "status-writer", Groups: []string{"system:masters"}}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	uc := user.Config()
	dir := filepath.Join(t.TempDir(), "credentials")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "client.pem"), append(append([]byte{}, uc.KeyData...), uc.CertData...), 0o600); err != nil {
		t.Fatal(err)
	}
	creds, err := OpenCredentials(dir)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(uc.CAData)
	k, err := newKubeClients(Endpoint{Server: uc.Host, CA: pool}, creds, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(k.close)
	return admin, k
}

func createSwitchConfig(t *testing.T, admin client.Client) *api.SwitchConfig {
	t.Helper()
	sc := &api.SwitchConfig{ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: "leaf"}, Spec: api.SwitchConfigSpec{SchemaVersion: 1}}
	if err := admin.Create(t.Context(), sc); err != nil {
		t.Fatal(err)
	}
	return sc
}

func getSwitchConfig(t *testing.T, admin client.Client) *api.SwitchConfig {
	t.Helper()
	sc := &api.SwitchConfig{}
	if err := admin.Get(t.Context(), client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: "leaf"}, sc); err != nil {
		t.Fatal(err)
	}
	return sc
}

// The status of a SwitchConfig that was deleted and created again under the
// same name is never written with the old object's status: kube-apiserver
// drops metadata.uid from a merge patch of a CRD status, so the UID alone is
// no precondition.
func TestStatusWriteRefusesAReplacedSwitchConfig(t *testing.T) {
	admin, k := statusEnv(t)
	ctx := t.Context()
	a := createSwitchConfig(t, admin)
	if err := patchStatus(ctx, k, 10*time.Second, a.Namespace, a.Name, a.UID, map[string]any{"attemptedGeneration": 1}); err != nil {
		t.Fatalf("status write of the current object: %v", err)
	}
	if got := getSwitchConfig(t, admin); got.Status.AttemptedGeneration != 1 {
		t.Fatalf("status not written: %+v", got.Status)
	}

	if err := admin.Delete(ctx, a); err != nil {
		t.Fatal(err)
	}
	if err := patchStatus(ctx, k, 10*time.Second, a.Namespace, a.Name, a.UID, map[string]any{"attemptedGeneration": 7}); !errors.Is(err, ErrReplaced) {
		t.Fatalf("status write of a deleted object: %v", err)
	}
	b := createSwitchConfig(t, admin)
	if b.UID == a.UID {
		t.Fatal("same UID after re-creation")
	}
	err := patchStatus(ctx, k, 10*time.Second, a.Namespace, a.Name, a.UID, map[string]any{
		"attemptedGeneration": 7, "appliedGeneration": 7,
		"conditions": []metav1.Condition{{Type: api.SwitchConfigConditionConfigured, Status: metav1.ConditionTrue, Reason: ReasonApplied, Message: "m", LastTransitionTime: metav1.Now(), ObservedGeneration: 7}},
	})
	if !errors.Is(err, ErrReplaced) {
		t.Fatalf("status write of the replaced object: %v", err)
	}
	if got := getSwitchConfig(t, admin); got.Status.AttemptedGeneration != 0 || got.Status.AppliedGeneration != 0 || len(got.Status.Conditions) != 0 {
		t.Fatalf("the old object's status was written onto its replacement: %+v", got.Status)
	}
}

// The resourceVersion in the patch is the server-side precondition between
// the read and the write: a write prepared for an object that changed (or
// was replaced) in between is refused with a Conflict and changes nothing.
func TestStatusWriteResourceVersionIsAServerSidePrecondition(t *testing.T) {
	admin, k := statusEnv(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	a := createSwitchConfig(t, admin)
	stale := a.ResourceVersion
	if err := admin.Delete(ctx, a); err != nil {
		t.Fatal(err)
	}
	b := createSwitchConfig(t, admin)
	// Even with the replacement's UID in the patch, a stale resourceVersion
	// is refused.
	err := patchStatusVersion(ctx, k, b.Namespace, b.Name, b.UID, stale, map[string]any{"attemptedGeneration": 7})
	if !apierrors.IsConflict(err) {
		t.Fatalf("patch with a stale resourceVersion: %v", err)
	}
	if got := getSwitchConfig(t, admin); got.Status.AttemptedGeneration != 0 {
		t.Fatalf("written despite the precondition: %+v", got.Status)
	}
	if err := patchStatusVersion(ctx, k, b.Namespace, b.Name, b.UID, b.ResourceVersion, map[string]any{"attemptedGeneration": 2}); err != nil {
		t.Fatalf("patch with the current resourceVersion: %v", err)
	}
	if got := getSwitchConfig(t, admin); got.Status.AttemptedGeneration != 2 {
		t.Fatalf("not written: %+v", got.Status)
	}
	// A change by another writer in between is retried by patchStatus.
	cur := getSwitchConfig(t, admin)
	cur.Annotations = map[string]string{"x": "y"}
	if err := admin.Update(ctx, cur); err != nil {
		t.Fatal(err)
	}
	if err := patchStatus(ctx, k, 10*time.Second, b.Namespace, b.Name, b.UID, map[string]any{"attemptedGeneration": 3}); err != nil {
		t.Fatal(err)
	}
	if got := getSwitchConfig(t, admin); got.Status.AttemptedGeneration != 3 {
		t.Fatalf("not written: %+v", got.Status)
	}
}
