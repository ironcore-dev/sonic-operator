// SPDX-License-Identifier: Apache-2.0

package txn

import (
	"context"
	"testing"
	"time"
)

func TestBackoffAddsToTheWaitMeter(t *testing.T) {
	if err := Backoff(t.Context(), time.Millisecond); err != nil {
		t.Fatal(err)
	}
	ctx, m := WithWaitMeter(t.Context())
	for range 3 {
		if err := Backoff(ctx, 10*time.Millisecond); err != nil {
			t.Fatal(err)
		}
	}
	if m.Waited() < 30*time.Millisecond {
		t.Fatalf("waited %s, want at least 30ms", m.Waited())
	}
	ended, cancel := context.WithCancel(ctx)
	cancel()
	before := m.Waited()
	if err := Backoff(ended, time.Hour); err == nil {
		t.Fatal("Backoff ignored the end of its context")
	}
	if m.Waited() < before {
		t.Fatal("the meter went back")
	}
}
