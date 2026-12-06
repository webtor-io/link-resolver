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

func init() {
	prometheus.MustRegister(grpcMetrics)
}
