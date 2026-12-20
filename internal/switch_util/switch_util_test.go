// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package switchutil

import (
	"testing"

	networkingv1alpha1 "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

func TestAgentAddress(t *testing.T) {
	for _, tc := range []struct {
		host, port, want string
		wantErr          bool
	}{
		{host: "", port: "", want: ""},
		{host: "192.0.2.1", port: "50051", want: "192.0.2.1:50051"},
		{host: "2001:db8::10", port: "50051", want: "[2001:db8::10]:50051"},
		{host: "leaf-01.example", port: "57400", want: "leaf-01.example:57400"},
		{host: "192.0.2.1", port: "", wantErr: true},
		{host: "", port: "50051", wantErr: true},
	} {
		s := &networkingv1alpha1.Switch{Spec: networkingv1alpha1.SwitchSpec{Management: networkingv1alpha1.Management{Host: tc.host, Port: tc.port}}}
		got, err := AgentAddress(s)
		if (err != nil) != tc.wantErr || got != tc.want {
			t.Errorf("AgentAddress(%q, %q) = %q, %v; want %q, error %v", tc.host, tc.port, got, err, tc.want, tc.wantErr)
		}
	}
}

func TestBorrowedClientCloseIsNoOp(t *testing.T) {
	if err := (borrowedClient{}).Close(); err != nil {
		t.Fatal(err)
	}
}
