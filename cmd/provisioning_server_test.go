// SPDX-License-Identifier: Apache-2.0

package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/kubermatic-labs/sonic-operator/internal/enrollment"
	"github.com/kubermatic-labs/sonic-operator/internal/ztp"
)

// With enrollment the provisioning server issues credentials to
// unauthenticated clients; a client that sends its headers or body slowly
// must not hold a connection forever. Without enrollment
// (--enable-enrollment off) the server keeps its earlier settings.
func TestProvisioningServerTimeouts(t *testing.T) {
	dir := t.TempDir()
	onieConfig := filepath.Join(dir, "onie.json")
	if err := os.WriteFile(onieConfig, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}

	srv, err := setupProvisioningServer(":0", dir, onieConfig, "generated", "", nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if srv.ReadHeaderTimeout != 0 || srv.ReadTimeout != 0 || srv.IdleTimeout != 0 || srv.WriteTimeout != 0 {
		t.Fatalf("without enrollment: ReadHeaderTimeout=%v ReadTimeout=%v IdleTimeout=%v WriteTimeout=%v; want the earlier defaults (none)",
			srv.ReadHeaderTimeout, srv.ReadTimeout, srv.IdleTimeout, srv.WriteTimeout)
	}

	c := fake.NewClientBuilder().Build()
	srv, err = setupProvisioningServer(":0", dir, onieConfig, "generated", "", nil, nil,
		enrollment.NewServer(c, c, enrollment.Options{Requester: "system:serviceaccount:test:provisioning"}))
	if err != nil {
		t.Fatal(err)
	}
	if srv.ReadHeaderTimeout <= 0 || srv.ReadTimeout <= 0 || srv.IdleTimeout <= 0 {
		t.Fatalf("with enrollment: ReadHeaderTimeout=%v ReadTimeout=%v IdleTimeout=%v; want all set", srv.ReadHeaderTimeout, srv.ReadTimeout, srv.IdleTimeout)
	}
	if srv.WriteTimeout != 0 {
		t.Fatalf("WriteTimeout=%v would cut off ONIE image downloads", srv.WriteTimeout)
	}
}

// With enrollment, /ztp issues join tokens to unauthenticated clients and
// costs uncached reads like /enroll: it is rate limited with the same
// limits, and a refusal says when to retry. Without enrollment it is not.
func TestZTPIsRateLimitedWithEnrollment(t *testing.T) {
	dir := t.TempDir()
	onieConfig := filepath.Join(dir, "onie.json")
	if err := os.WriteFile(onieConfig, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().Build()
	get := func(h http.Handler, remote string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/ztp", nil)
		req.RemoteAddr = remote + ":40000"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	srv, err := setupProvisioningServer(":0", dir, onieConfig, "generated", "", c, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 50 {
		if rec := get(srv.Handler, "192.0.2.1"); rec.Code == http.StatusTooManyRequests {
			t.Fatalf("request %d: /ztp is rate limited without enrollment", i)
		}
	}

	es := enrollment.NewServer(c, c, enrollment.Options{Requester: "system:serviceaccount:test:provisioning",
		RateLimit: enrollment.RateLimit{PerSource: 0.25, PerSourceBurst: 2, Global: 100, GlobalBurst: 100}})
	srv, err = setupProvisioningServer(":0", dir, onieConfig, "generated", "", c,
		&ztp.EnrollmentOptions{Issuer: es, APIServer: "https://api.example:6443"}, es)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		if rec := get(srv.Handler, "192.0.2.1"); rec.Code == http.StatusTooManyRequests {
			t.Fatalf("request %d refused within the burst", i)
		}
	}
	rec := get(srv.Handler, "192.0.2.1")
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("/ztp beyond the per-source burst: %d, want 429", rec.Code)
	}
	if after, err := strconv.Atoi(rec.Header().Get("Retry-After")); err != nil || after != 4 {
		t.Fatalf("Retry-After %q, want 4 (one request per 4 s)", rec.Header().Get("Retry-After"))
	}
	if rec := get(srv.Handler, "192.0.2.2"); rec.Code == http.StatusTooManyRequests {
		t.Fatal("another source was refused")
	}
}

// The removed ZTP modes are refused with the way out, not silently replaced.
func TestProvisioningServerRefusesRemovedZTPModes(t *testing.T) {
	dir := t.TempDir()
	onieConfig := filepath.Join(dir, "onie.json")
	if err := os.WriteFile(onieConfig, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"templates", "configmap"} {
		_, err := setupProvisioningServer(":0", dir, onieConfig, mode, "", nil, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "--ztp-mode=generated") {
			t.Errorf("mode %q: error %v, want a refusal that names --ztp-mode=generated", mode, err)
		}
	}
}
