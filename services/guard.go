package services

import (
	"math"
	"strconv"
	"sync"
	"time"

	"golang.org/x/time/rate"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	defaultSlots  = 4
	platformEvery = 2 * time.Second // 30 a minute
	platformBurst = 30
	breakerWindow = 15 * time.Minute
	busyRetry     = 30
	reasonBusy    = "resolver_busy"
	reasonBreaker = "platform_breaker"
)

// guard keeps the engine runs of this pod within its slots, each platform
// within its rate, and a platform that refused us closed for breakerWindow
// (contract §1.3, §1.4).
type guard struct {
	now   func() time.Time
	slots chan struct{}

	mu     sync.Mutex
	limits map[string]*rate.Limiter
	open   map[string]time.Time // until when a platform's breaker is open
}

func newGuard(slots int, now func() time.Time) *guard {
	return &guard{now: now, slots: make(chan struct{}, slots),
		limits: map[string]*rate.Limiter{}, open: map[string]time.Time{}}
}

// admit takes a slot and a token of plat without waiting; release gives the
// slot back. reason "" is admitted; otherwise retry is the seconds to wait.
func (g *guard) admit(plat string) (release func(), reason string, retry int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	if until := g.open[plat]; now.Before(until) {
		return nil, reasonBreaker, min(max(seconds(until.Sub(now)), 1), int(breakerWindow/time.Second))
	}
	select {
	case g.slots <- struct{}{}:
	default:
		return nil, reasonBusy, busyRetry
	}
	release = func() { <-g.slots }
	lim := g.limits[plat]
	if lim == nil {
		lim = rate.NewLimiter(rate.Every(platformEvery), platformBurst)
		g.limits[plat] = lim
	}
	r := lim.ReserveN(now, 1)
	if d := r.DelayFrom(now); d > 0 {
		// The same now as ReserveN: CancelAt gives the token back only if
		// the reservation is not due before it.
		r.CancelAt(now)
		release()
		return nil, reasonBusy, seconds(d)
	}
	return release, "", 0
}

// trip opens plat for breakerWindow from now; true if it was closed.
func (g *guard) trip(plat string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	closed := !now.Before(g.open[plat])
	g.open[plat] = now.Add(breakerWindow)
	return closed
}

func seconds(d time.Duration) int { return int(math.Ceil(d.Seconds())) }

// busyError is the RESOURCE_EXHAUSTED rest-api and link-seeder read the
// reason and retry_after of.
func busyError(reason string, retry int) error {
	st := status.New(codes.ResourceExhausted, reason)
	ds, err := st.WithDetails(&errdetails.ErrorInfo{Domain: "link-resolver", Reason: reason,
		Metadata: map[string]string{"retry_after": strconv.Itoa(retry)}})
	if err != nil {
		return st.Err()
	}
	return ds.Err()
}
