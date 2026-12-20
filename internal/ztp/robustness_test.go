// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package ztp

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	networkingv1alpha1 "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

func TestMatchingSwitchIgnoresOtherSwitchWithInvalidSourceAddress(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := networkingv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&networkingv1alpha1.Switch{
			ObjectMeta: metav1.ObjectMeta{Name: "broken"},
			Spec:       networkingv1alpha1.SwitchSpec{ZTP: &networkingv1alpha1.ZTP{SourceAddress: "10.0.0.5/24"}},
		},
		&networkingv1alpha1.Switch{
			ObjectMeta: metav1.ObjectMeta{Name: "leaf-01"},
			Spec:       networkingv1alpha1.SwitchSpec{ZTP: &networkingv1alpha1.ZTP{SourceAddress: "192.0.2.10"}},
		},
	).Build()

	req := httptest.NewRequest(http.MethodGet, "http://provisioning.example/ztp", nil)
	req.RemoteAddr = matchingSwitchRemoteAddr
	matched, err := matchingSwitch(req, c)
	if err != nil {
		t.Fatalf("invalid address on another switch blocked lookup: %v", err)
	}
	if matched.Name != "leaf-01" {
		t.Fatalf("matched %q, want leaf-01", matched.Name)
	}
}

func TestTemplateHandlerRejectsUnknownSwitchType(t *testing.T) {
	mux := http.NewServeMux()
	Register(mux, Config{SwitchParams: map[netip.Addr]SwitchParameters{
		netip.MustParseAddr("192.0.2.10"): {Type: "Leaf"},
	}})
	req := httptest.NewRequest(http.MethodGet, "http://provisioning.example/ztp", nil)
	req.RemoteAddr = matchingSwitchRemoteAddr
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, req)
	if response.Code != http.StatusInternalServerError || response.Body.Len() == 0 {
		t.Fatalf("got %d %q, want a 500 with an error body", response.Code, response.Body.String())
	}
}
