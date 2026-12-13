// SPDX-License-Identifier: Apache-2.0

package main

import (
	"strings"
	"testing"
)

func TestCheckIntentCRDs(t *testing.T) {
	// Each of the four intent kinds is watched by the intent compiler: a
	// missing one refuses the start and is named.
	for _, missing := range [][]string{{"Subnet"}, {"VPC"}, {"VPCPeering"}, {"External"}, {"VPC", "External"}} {
		err := checkIntentCRDs(true, missing)
		if err == nil {
			t.Fatalf("the intent compiler without %v: no error", missing)
		}
		for _, kind := range missing {
			if !strings.Contains(err.Error(), kind) {
				t.Fatalf("the intent compiler without %v: err = %v, want a refusal that names %s", missing, err, kind)
			}
		}
	}
	for _, tc := range []struct {
		enabled bool
		missing []string
	}{{true, nil}, {false, []string{"Subnet"}}, {false, nil}} {
		if err := checkIntentCRDs(tc.enabled, tc.missing); err != nil {
			t.Fatalf("enabled=%v missing=%v: unexpected error %v", tc.enabled, tc.missing, err)
		}
	}
}
