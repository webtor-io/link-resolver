package services

import (
	grpcprom "github.com/grpc-ecosystem/go-grpc-middleware/providers/prometheus"
	"github.com/prometheus/client_golang/prometheus"
)

// grpcMetrics feeds the standard grpc_server_* series. A Resolve runs up to
// 40 s (the engine's 30 s and 10 s of edges) and its caller waits 60 s; the
// default buckets top out at 10 s and would put every slow extraction in +Inf.
var grpcMetrics = grpcprom.NewServerMetrics(
	grpcprom.WithServerHandlingTimeHistogram(
		grpcprom.WithHistogramBuckets([]float64{0.25, 0.5, 1, 2.5, 5, 10, 20, 30, 45, 60}),
	),
)

const (
	platformNone = "none" // the label of a call that matched no rule
	rpcResolve   = "resolve"
	rpcLocate    = "locate"
)

var (
	extractTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "resolver_extract_total",
		Help: "Resolve and Locate calls answered, by platform rule (none: no rule), rpc and outcome: ok, candidates or the refusal class",
	}, []string{"platform", "rpc", "outcome"})
	extractSeconds = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "resolver_extract_seconds",
		Help:    "Duration of an answered Resolve or Locate call",
		Buckets: []float64{.25, .5, 1, 2.5, 5, 10, 20, 30, 45},
	}, []string{"platform", "rpc"})
	breakerTrips = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "resolver_breaker_trips_total",
		Help: "Times a platform's breaker opened on this pod: the engine got rate_limited, or refused for 3 distinct pages within a minute",
	}, []string{"platform"})
	rejectedTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "resolver_rejected_total",
		Help: "Calls turned away before the engine: resolver_busy (no slot or over the platform's rate) or platform_breaker",
	}, []string{"platform", "reason"})
)

// initPlatformSeries makes the series of platform name 0 rather than absent.
func initPlatformSeries(name string) {
	for _, rpc := range []string{rpcResolve, rpcLocate} {
		for _, o := range append([]string{outcomeOK, outcomeCandidates}, classes...) {
			extractTotal.WithLabelValues(name, rpc, o)
		}
		extractSeconds.WithLabelValues(name, rpc)
	}
	breakerTrips.WithLabelValues(name)
	rejectedTotal.WithLabelValues(name, reasonBusy)
	rejectedTotal.WithLabelValues(name, reasonBreaker)
}

func init() {
	prometheus.MustRegister(grpcMetrics, extractTotal, extractSeconds, breakerTrips, rejectedTotal)
	extractTotal.WithLabelValues(platformNone, rpcResolve, classUnsupported)
	extractTotal.WithLabelValues(platformNone, rpcResolve, classSigned)
	extractTotal.WithLabelValues(platformNone, rpcLocate, classOff)
}
