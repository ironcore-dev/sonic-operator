// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"
	"testing"
	"time"

	agenterrors "github.com/kubermatic-labs/sonic-operator/internal/agent/errors"
)

// A network write that waits for configMutex longer than its context allows
// gives up and reports NOT_READY: nothing was written, and a transaction
// does not latch the generation for it (#135).
func TestNetworkWriteLockWaitIsNotReady(t *testing.T) {
	m := &SonicAgent{}
	m.configMutex.Lock()
	defer m.configMutex.Unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	done := make(chan uint32, 1)
	go func() {
		_, st := m.EnsureNetworkResource(ctx, evpnTestRequest("VXLANTunnel", evpnTestTunnel))
		if st == nil {
			done <- 0
			return
		}
		done <- st.Code
	}()
	select {
	case code := <-done:
		if code != agenterrors.NOT_READY {
			t.Fatalf("status code %d, want NOT_READY", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the write ignored its context while waiting for configMutex")
	}
}
