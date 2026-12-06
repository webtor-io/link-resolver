package services

import (
	"fmt"
	"net"
	"time"

	grpc_middleware "github.com/grpc-ecosystem/go-grpc-middleware"
	grpc_logrus "github.com/grpc-ecosystem/go-grpc-middleware/logging/logrus"
	grpc_recovery "github.com/grpc-ecosystem/go-grpc-middleware/recovery"
	grpc_ctxtags "github.com/grpc-ecosystem/go-grpc-middleware/tags"
	"github.com/pkg/errors"
	log "github.com/sirupsen/logrus"
	"github.com/urfave/cli"
	lrp "github.com/webtor-io/link-resolver/proto"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/reflection"
)

const (
	grpcHostFlag = "host"
	grpcPortFlag = "port"
)

func RegisterGRPCFlags(f []cli.Flag) []cli.Flag {
	return append(f,
		cli.StringFlag{
			Name:   grpcHostFlag + ", H",
			Usage:  "listening host",
			Value:  "",
			EnvVar: "LISTEN_HOST",
		},
		cli.IntFlag{
			Name:   grpcPortFlag + ", P",
			Usage:  "listening port",
			Value:  50051,
			EnvVar: "LISTEN_PORT",
		},
	)
}

// GRPC serves LinkResolver.
type GRPC struct {
	addr string
	s    *grpc.Server
}

func NewGRPC(c *cli.Context, srv lrp.LinkResolverServer) *GRPC {
	return &GRPC{
		addr: fmt.Sprintf("%s:%d", c.String(grpcHostFlag), c.Int(grpcPortFlag)),
		s:    newGRPCServer(srv),
	}
}

func (s *GRPC) Serve() error {
	ln, err := net.Listen("tcp", s.addr)
	if err != nil {
		return errors.Wrap(err, "failed to listen for gRPC")
	}
	log.Infof("serving gRPC at %v", s.addr)
	return s.s.Serve(ln)
}

// Close waits for the calls in flight: a Resolve runs up to 40 s, and the
// pod's grace period outlasts it.
func (s *GRPC) Close() {
	s.s.GracefulStop()
}

// Copied from magnet2torrent bfc07d4 server/main.go:254-306, with
// RESOURCE_EXHAUSTED instead of FAILED_PRECONDITION at Info, a one-minute
// grace and the default message sizes.
//
// newGRPCServer builds the server with the full interceptor chain. Shared
// with the tests so that what they measure is what production runs.
func newGRPCServer(srv lrp.LinkResolverServer) *grpc.Server {
	grpcLog := log.WithFields(log.Fields{})
	// RESOURCE_EXHAUSTED (resolver_busy, platform_breaker) is the resolver
	// protecting itself and the platforms, not a fault: Info, not the default
	// Warn.
	levels := grpc_logrus.WithLevels(func(c codes.Code) log.Level {
		if c == codes.ResourceExhausted {
			return log.InfoLevel
		}
		return grpc_logrus.DefaultCodeToLevel(c)
	})
	// No payload interceptors: the request carries the post's address and
	// the reply the locator, and neither may reach a log line. The metrics
	// interceptor is outermost so that it observes the final status,
	// including a panic that grpc_recovery (innermost) turned into
	// codes.Internal.
	s := grpc.NewServer(
		grpc.StreamInterceptor(grpc_middleware.ChainStreamServer(
			grpcMetrics.StreamServerInterceptor(),
			grpc_ctxtags.StreamServerInterceptor(),
			grpc_logrus.StreamServerInterceptor(grpcLog, levels),
			grpc_recovery.StreamServerInterceptor(),
		)),
		grpc.UnaryInterceptor(grpc_middleware.ChainUnaryServer(
			grpcMetrics.UnaryServerInterceptor(),
			grpc_ctxtags.UnaryServerInterceptor(),
			grpc_logrus.UnaryServerInterceptor(grpcLog, levels),
			grpc_recovery.UnaryServerInterceptor(),
		)),
		// rest-api holds one connection to the ClusterIP, and kube-proxy
		// balances only at connect. At MaxConnectionAge (+-10% jitter) the
		// server sends GOAWAY: new calls go over a fresh connection, which
		// kube-proxy may place on another pod, while calls in flight run on.
		// The grace outlasts a Resolve.
		grpc.KeepaliveParams(keepalive.ServerParameters{
			MaxConnectionAge:      30 * time.Minute,
			MaxConnectionAgeGrace: time.Minute,
		}),
	)
	lrp.RegisterLinkResolverServer(s, srv)
	// Zero-valued series for every method, so a dashboard sees 0 instead of
	// "no data" until the first call. Before reflection is registered, so the
	// 17 codes x 2 reflection services are not pre-created as dead series.
	grpcMetrics.InitializeMetrics(s)
	reflection.Register(s)
	return s
}
