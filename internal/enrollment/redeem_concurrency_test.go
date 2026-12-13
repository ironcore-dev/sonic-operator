// SPDX-License-Identifier: Apache-2.0

package enrollment

import (
	"context"
	"net/http"
	"sync"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Concurrent wrong-binding and correct redemptions. Invariants:
// at most one redemption succeeds; a redeemed token was redeemed with fewer
// than maxBindingMismatches counted; if no correct caller redeemed, the
// limit was reached.
func TestConcurrentRedemptionInvariants(t *testing.T) {
	for iter := 0; iter < 150; iter++ {
		f := newFixture(t)
		token := f.issue(t)
		wrong := iter % (maxBindingMismatches + 3)
		reqs := make([]*EnrollRequest, 0, wrong+2)
		for i := 0; i < wrong; i++ {
			r := f.request(t, token)
			r.SerialNumber = "SN-guess"
			reqs = append(reqs, r)
		}
		reqs = append(reqs, f.request(t, token), f.request(t, token))
		codes := make([]int, len(reqs))
		errs := make([]error, len(reqs))
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i, r := range reqs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, codes[i], errs[i] = f.server.Redeem(context.Background(), r)
			}()
		}
		close(start)
		wg.Wait()
		successes := 0
		for i := wrong; i < len(reqs); i++ {
			if errs[i] == nil && codes[i] == http.StatusCreated {
				successes++
			} else if s := status(errs[i]); s != http.StatusConflict {
				t.Fatalf("iter %d: correct caller got %d %v", iter, s, errs[i])
			}
		}
		for i := 0; i < wrong; i++ {
			if s := status(errs[i]); s != http.StatusForbidden && s != http.StatusConflict {
				t.Fatalf("iter %d: wrong caller got %d %v", iter, s, errs[i])
			}
		}
		secret := &corev1.Secret{}
		if err := f.raw.Get(context.Background(), client.ObjectKey{Namespace: DefaultNamespace, Name: "leaf-1"}, secret); err != nil {
			t.Fatal(err)
		}
		rec, err := decodeTokenSecret(secret)
		if err != nil {
			t.Fatal(err)
		}
		if successes > 1 {
			t.Fatalf("iter %d: token redeemed %d times", iter, successes)
		}
		if rec.redeemed() && rec.BindingMismatches >= maxBindingMismatches {
			t.Fatalf("iter %d: redeemed with %d mismatches counted", iter, rec.BindingMismatches)
		}
		if successes == 0 && rec.BindingMismatches < maxBindingMismatches {
			t.Fatalf("iter %d: no correct caller redeemed, only %d mismatches (wrong=%d) errs=%v", iter, rec.BindingMismatches, wrong, errs[wrong:])
		}
	}
}
