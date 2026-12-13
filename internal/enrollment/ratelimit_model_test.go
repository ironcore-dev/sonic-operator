// SPDX-License-Identifier: Apache-2.0

package enrollment

import (
	"math/rand"
	"net/netip"
	"testing"
	"time"
)

// TestLimiterMatchesReferenceModel drives the limiter with a seeded random
// sequence of request times from one source and compares every decision with
// a reference model of two token buckets: a request is served only if both
// the source's and the global bucket hold a token, and only a served request
// consumes them. A new source starts with a full bucket. The seed is fixed,
// so the sequence, and the result, are the same in every run.
func TestLimiterMatchesReferenceModel(t *testing.T) {
	start := time.Unix(1_000_000, 0)
	now := start
	cfg := RateLimit{PerSource: 1, PerSourceBurst: 10, Global: 2, GlobalBurst: 5}
	l := newLimiter(cfg, func() time.Time { return now })
	a := netip.MustParseAddr("10.0.0.1")
	rng := rand.New(rand.NewSource(1)) //nolint:gosec // a fixed sequence, not a secret
	// The model: tokens of the source's bucket (-1: not seen yet) and of the
	// global bucket, each with the time of its last refill.
	srcTokens, srcLast := -1.0, start
	gTokens, gLast := float64(cfg.GlobalBurst), start
	for i := 0; i < 20000; i++ {
		now = now.Add(time.Duration(rng.Intn(400)) * time.Millisecond)
		gTokens = min(float64(cfg.GlobalBurst), gTokens+now.Sub(gLast).Seconds()*cfg.Global)
		gLast = now
		want := false
		if srcTokens < 0 {
			if gTokens >= 1 {
				want = true
				gTokens--
				srcTokens, srcLast = float64(cfg.PerSourceBurst)-1, now
			}
		} else {
			srcTokens = min(float64(cfg.PerSourceBurst), srcTokens+now.Sub(srcLast).Seconds()*cfg.PerSource)
			srcLast = now
			if srcTokens >= 1 && gTokens >= 1 {
				want = true
				srcTokens--
				gTokens--
			}
		}
		got, _ := l.allow(a)
		if got != want {
			t.Fatalf("step %d at %v: allow=%v, model=%v (src %.3f, global %.3f)", i, now.Sub(start), got, want, srcTokens, gTokens)
		}
	}
}
