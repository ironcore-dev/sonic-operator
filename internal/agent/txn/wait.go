// SPDX-License-Identifier: Apache-2.0

package txn

import (
	"context"
	"sync"
	"time"
)

// WaitMeter adds up the time a transaction's apply spent waiting for locks
// that other writers held (#180). That time is the switch being busy, not
// the generation's own work, whichever entry waited and whether its write
// succeeded in the end.
type WaitMeter struct {
	mu     sync.Mutex
	waited time.Duration
}

type waitMeterKey struct{}

// WithWaitMeter returns a context whose lock waits (Backoff) are added to
// the returned meter.
func WithWaitMeter(ctx context.Context) (context.Context, *WaitMeter) {
	m := &WaitMeter{}
	return context.WithValue(ctx, waitMeterKey{}, m), m
}

// Waited returns the time added so far.
func (m *WaitMeter) Waited() time.Duration {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.waited
}

func (m *WaitMeter) add(d time.Duration) {
	m.mu.Lock()
	m.waited += d
	m.mu.Unlock()
}

// Backoff waits d before a lock is tried again, or until ctx ends, and
// returns ctx's error then. The time waited is added to the WaitMeter of
// ctx, if it has one.
func Backoff(ctx context.Context, d time.Duration) error {
	start := time.Now()
	if m, _ := ctx.Value(waitMeterKey{}).(*WaitMeter); m != nil {
		defer func() { m.add(time.Since(start)) }()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
