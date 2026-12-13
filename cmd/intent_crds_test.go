// SPDX-License-Identifier: Apache-2.0

package main

import (
	"strings"
	"testing"
)

func TestCheckIntentCRDs(t *testing.T) {
	if err := checkIntentCRDs(true, false); err == nil || !strings.Contains(err.Error(), "Subnet") {
		t.Fatalf("the intent compiler without the Subnet CRD: err = %v, want a refusal that names the Subnet kind", err)
	}
	for _, tc := range []struct{ enabled, installed bool }{{true, true}, {false, false}, {false, true}} {
		if err := checkIntentCRDs(tc.enabled, tc.installed); err != nil {
			t.Fatalf("enabled=%v installed=%v: unexpected error %v", tc.enabled, tc.installed, err)
		}
	}
}
