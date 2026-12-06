package services

import (
	"context"
	"net"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	lrp "github.com/webtor-io/link-resolver/proto"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

// handled reads grpc_server_handled_total of a LinkResolver method from the
// default registry: grpcprom keeps its vectors unexported.
func handled(t *testing.T, method, code string) (float64, bool) {
	t.Helper()
	mfs, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"grpc_service": "linkresolver.LinkResolver",
		"grpc_method":  method,
		"grpc_type":    "unary",
		"grpc_code":    code,
	}
	for _, mf := range mfs {
		if mf.GetName() != "grpc_server_handled_total" {
			continue
		}
	metrics:
		for _, m := range mf.GetMetric() {
			for _, l := range m.GetLabel() {
				if v, ok := want[l.GetName()]; ok && v != l.GetValue() {
					continue metrics
				}
			}
			return m.GetCounter().GetValue(), true
		}
	}
	return 0, false
}

// The full method names are what rest-api and link-seeder dial.
func TestGRPCMethods(t *testing.T) {
	ln := bufconn.Listen(1 << 20)
	s := newGRPCServer(&Resolver{})
	go func() { _ = s.Serve(ln) }()
	defer s.Stop()
	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return ln.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	invalid := map[string]float64{}
	for _, method := range []string{"Resolve", "Locate"} {
		if v, ok := handled(t, method, "OK"); !ok || v != 0 {
			t.Errorf("%s OK before any call: %v (present %v), want a 0 series", method, v, ok)
		}
		invalid[method], _ = handled(t, method, "InvalidArgument")
	}
	ctx := context.Background()
	err = conn.Invoke(ctx, "/linkresolver.LinkResolver/Resolve", &lrp.ResolveRequest{}, &lrp.ResolveReply{})
	if status.Code(err) != codes.InvalidArgument {
		t.Errorf("Resolve: %v, want InvalidArgument", err)
	}
	err = conn.Invoke(ctx, "/linkresolver.LinkResolver/Locate", &lrp.LocateRequest{}, &lrp.LocateReply{})
	if status.Code(err) != codes.InvalidArgument {
		t.Errorf("Locate: %v, want InvalidArgument", err)
	}
	for _, method := range []string{"Resolve", "Locate"} {
		if v, _ := handled(t, method, "InvalidArgument"); v-invalid[method] != 1 {
			t.Errorf("%s InvalidArgument: +%v, want +1", method, v-invalid[method])
		}
	}
}
