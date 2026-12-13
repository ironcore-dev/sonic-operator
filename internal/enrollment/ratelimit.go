// SPDX-License-Identifier: Apache-2.0

package enrollment

import (
	"math"
	"net/http"
	"net/netip"
	"strconv"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

// RateLimit bounds the requests that /ztp and the enrollment endpoints
// accept. They answer unauthenticated clients, and every request costs
// uncached reads of the Switch and its join token Secret. Zero values take
// the defaults. The per-source limit is per client address: switches behind
// one source NAT share it, so raise it for them.
type RateLimit struct {
	// PerSource and PerSourceBurst limit each client address, in requests
	// per second.
	PerSource      float64
	PerSourceBurst int
	// Global and GlobalBurst limit all clients together.
	Global      float64
	GlobalBurst int
}

// Defaults: a switch posts once and then polls for its certificate every few
// seconds; hundreds of switches enrolling at once stay well below the global
// limit.
const (
	DefaultRatePerSource      = 1
	DefaultRatePerSourceBurst = 10
	DefaultRateGlobal         = 50
	DefaultRateGlobalBurst    = 200

	// maxRateSources bounds the per-source table. A source is forgotten once
	// its bucket is full again; while the table is full of active sources,
	// new sources are refused. Sources enter the table, and stay active,
	// only with requests the global limit served, so with the defaults it
	// holds at most DefaultRateGlobalBurst + DefaultRateGlobal * 10 s = 700
	// active sources.
	maxRateSources = 10000
)

func (l RateLimit) withDefaults() RateLimit {
	if l.PerSource <= 0 {
		l.PerSource = DefaultRatePerSource
	}
	if l.PerSourceBurst <= 0 {
		l.PerSourceBurst = DefaultRatePerSourceBurst
	}
	if l.Global <= 0 {
		l.Global = DefaultRateGlobal
	}
	if l.GlobalBurst <= 0 {
		l.GlobalBurst = DefaultRateGlobalBurst
	}
	return l
}

type sourceLimiter struct {
	limiter *rate.Limiter
	seen    time.Time
}

type limiter struct {
	cfg     RateLimit
	now     func() time.Time
	mu      sync.Mutex
	global  *rate.Limiter
	sources map[netip.Addr]*sourceLimiter
}

func newLimiter(cfg RateLimit, now func() time.Time) *limiter {
	cfg = cfg.withDefaults()
	return &limiter{
		cfg: cfg, now: now,
		global:  rate.NewLimiter(rate.Limit(cfg.Global), cfg.GlobalBurst),
		sources: map[netip.Addr]*sourceLimiter{},
	}
}

// allow reports whether a request from addr may be served now, and if not,
// after how many seconds to retry. For a known
// source the per-source limit is checked first, so a single flooding source
// does not use up the global budget. A new source starts with a full bucket,
// so only the global limit decides its first request, and it is tracked only
// once the global limit let it through. New sources therefore enter the
// table no faster than the global rate. A source stays tracked by requests
// that are served, not by refused ones: a refused request takes no token
// from its source's bucket and does not count as activity, so a source
// whose last served request lies one refill period back is idle and can be
// forgotten (forgetIdle). Served requests are bounded by the global rate,
// so a client rotating through many addresses (an IPv6 /64, for example)
// can neither fill the table nor keep it full, and cannot lock out switches
// that have not been seen yet; it can only use up the global budget, which
// bounds every client together anyway.
func (l *limiter) allow(addr netip.Addr) (ok bool, retryAfter int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	perSource, global := retrySeconds(l.cfg.PerSource), retrySeconds(l.cfg.Global)
	if src, ok := l.sources[addr]; ok {
		r := src.limiter.ReserveN(now, 1)
		if !r.OK() || r.DelayFrom(now) > 0 {
			r.CancelAt(now)
			return false, perSource
		}
		if !l.global.AllowN(now, 1) {
			// Not served: the source keeps its token.
			r.CancelAt(now)
			return false, global
		}
		src.seen = now
		return true, 0
	}
	if len(l.sources) >= maxRateSources {
		l.forgetIdle(now)
	}
	if len(l.sources) >= maxRateSources {
		return false, perSource
	}
	if !l.global.AllowN(now, 1) {
		return false, global
	}
	src := &sourceLimiter{limiter: rate.NewLimiter(rate.Limit(l.cfg.PerSource), l.cfg.PerSourceBurst), seen: now}
	src.limiter.AllowN(now, 1)
	l.sources[addr] = src
	return true, 0
}

// retrySeconds is how long a refused client waits for one more request at
// the given rate, in whole seconds, at least one.
func retrySeconds(perSecond float64) int {
	return int(max(1, math.Ceil(1/perSecond)))
}

// forgetIdle drops sources whose bucket has refilled: seen is the time of
// the source's last served request, the last time it took a token. They are
// recreated full, so forgetting them changes nothing.
func (l *limiter) forgetIdle(now time.Time) {
	refill := time.Duration(float64(l.cfg.PerSourceBurst) / l.cfg.PerSource * float64(time.Second))
	for addr, src := range l.sources {
		if now.Sub(src.seen) > refill {
			delete(l.sources, addr)
		}
	}
}

// limit wraps an enrollment handler with the rate limit.
func (l *limiter) limit(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		addr := netip.Addr{}
		if ap, err := netip.ParseAddrPort(r.RemoteAddr); err == nil {
			addr = ap.Addr().Unmap()
		}
		if ok, retryAfter := l.allow(addr); !ok {
			enrollmentRejections.WithLabelValues(ReasonRateLimited).Inc()
			w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too many enrollment requests; retry later"})
			return
		}
		next(w, r)
	}
}
