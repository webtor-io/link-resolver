package services

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urfave/cli"
	lrp "github.com/webtor-io/link-resolver/proto"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// clock is a time a test sets.
type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func exampleResolve() *lrp.ResolveRequest {
	return &lrp.ResolveRequest{Url: "https://video.example.org/p/abc123"}
}

func chanResolve() *lrp.ResolveRequest { return &lrp.ResolveRequest{Url: "https://example.lan/c1/42"} }

func exampleLocate() *lrp.LocateRequest {
	return &lrp.LocateRequest{Plat: "example", Page: "https://video.example.org/p/abc123", Key: "abc123", Fmt: "http-720p"}
}

// fixedClock puts s and a fresh guard of default slots on a clock a test
// moves.
func fixedClock(s *Resolver) *clock {
	c := &clock{t: time.Unix(1e9, 0)}
	s.now, s.guard = c.now, newGuard(defaultSlots, c.now)
	return c
}

func wantBusy(t *testing.T, err error, reason, retry string) {
	t.Helper()
	st := status.Convert(err)
	for _, d := range st.Details() {
		if i, ok := d.(*errdetails.ErrorInfo); ok && st.Code() == codes.ResourceExhausted && !strings.Contains(st.Message(), "example") &&
			i.Domain == "link-resolver" && i.Reason == reason && len(i.Metadata) == 1 && i.Metadata["retry_after"] == retry {
			return
		}
	}
	t.Errorf("%v %v, want ResourceExhausted %s retry_after %s", err, st.Details(), reason, retry)
}

func count(t *testing.T, name string, labels ...string) float64 {
	t.Helper()
	v, _ := metricSum(t, name, labels...)
	return v
}

func TestSlotsBusy(t *testing.T) {
	started, unblock := make(chan struct{}, 8), make(chan struct{})
	f := &fakeRun{reply: func(context.Context, engineRequest) engineReply {
		started <- struct{}{}
		<-unblock
		return engineReply{Entries: []engineEntry{clipEntry()}}
	}}
	s, _ := testResolver(t, f, cdnFiles())
	s.guard = newGuard(4, time.Now)
	rejected := count(t, "resolver_rejected_total", "platform", "example", "reason", reasonBusy)

	replies := make(chan *lrp.LocateReply, 4)
	for range 4 {
		go func() {
			r, _ := s.Locate(context.Background(), exampleLocate())
			replies <- r
		}()
	}
	for range 4 {
		select {
		case <-started:
		case <-time.After(10 * time.Second):
			close(unblock)
			t.Fatal("4 engine runs did not start")
		}
	}
	_, err := s.Locate(context.Background(), exampleLocate())
	wantBusy(t, err, reasonBusy, "30")
	if n := len(f.requests()); n != 4 {
		t.Errorf("engine starts %d, want 4", n)
	}
	if d := count(t, "resolver_rejected_total", "platform", "example", "reason", reasonBusy) - rejected; d != 1 {
		t.Errorf("resolver_rejected_total{example,resolver_busy} +%v, want +1", d)
	}
	close(unblock)
	for range 4 {
		if r := <-replies; r.GetLocator() == nil {
			t.Errorf("reply %v, want a locator", r)
		}
	}
}

func TestPlatformRate(t *testing.T) {
	f := answer(engineReply{Entries: []engineEntry{clipEntry()}})
	s, _ := testResolver(t, f, cdnFiles())
	c := fixedClock(s)
	for i := range 30 {
		if r := locate(t, s, exampleLocate()); r.GetLocator() == nil {
			t.Fatalf("call %d: %v, want a locator", i, r)
		}
	}
	for range defaultSlots { // each refusal gives its slot back
		_, err := s.Locate(context.Background(), exampleLocate())
		wantBusy(t, err, reasonBusy, "2")
	}

	n := len(f.requests())
	if _, err := s.Resolve(context.Background(), chanResolve()); err != nil {
		t.Errorf("another platform at the same instant: %v", err)
	}
	if len(f.requests()) != n+1 {
		t.Error("another platform did not reach the engine")
	}
	c.t = c.t.Add(2 * time.Second)
	if r := locate(t, s, exampleLocate()); r.GetLocator() == nil {
		t.Errorf("2s later: %v, want a locator", r)
	}
}

// examplePage is the n-th page of rule example.
func examplePage(n int) string { return fmt.Sprintf("https://video.example.org/p/%d", n) }

func TestBreaker(t *testing.T) { // ruling S5: rate_limited trips at once, refused on refusedPages pages
	for _, tc := range []struct {
		class  string
		status int
		pages  int
	}{{classRateLimited, 429, 1}, {classRefused, 403, refusedPages}} {
		t.Run(tc.class, func(t *testing.T) {
			f := answer(engineReply{Class: tc.class, Status: tc.status, Exc: "HTTPError"})
			s, _ := testResolver(t, f, cdnFiles())
			c := fixedClock(s)
			trips := count(t, "resolver_breaker_trips_total", "platform", "example")
			rejected := count(t, "resolver_rejected_total", "platform", "example", "reason", reasonBreaker)
			// tripIt has the engine answer tc.pages distinct pages 29 s apart;
			// the last one is the want-th trip.
			tripIt := func(want float64) {
				t.Helper()
				for i := range tc.pages {
					if i > 0 {
						c.t = c.t.Add(29 * time.Second)
					}
					if d := count(t, "resolver_breaker_trips_total", "platform", "example") - trips; d != want-1 {
						t.Errorf("trips +%v before page %d, want +%v", d, i, want-1)
					}
					wantRefusal(t, resolve(t, s, &lrp.ResolveRequest{Url: examplePage(i)}), tc.class, int32(tc.status))
				}
				if d := count(t, "resolver_breaker_trips_total", "platform", "example") - trips; d != want {
					t.Errorf("trips +%v, want +%v", d, want)
				}
			}

			tripIt(1)
			at := c.t
			for _, step := range []struct {
				after time.Duration
				retry string
			}{{0, "900"}, {14*time.Minute + 59*time.Second, "1"}} {
				c.t = at.Add(step.after)
				_, err := s.Resolve(context.Background(), exampleResolve())
				wantBusy(t, err, reasonBreaker, step.retry)
				_, err = s.Locate(context.Background(), exampleLocate())
				wantBusy(t, err, reasonBreaker, step.retry)
			}
			if n := len(f.requests()); n != tc.pages {
				t.Errorf("engine runs %d while open, want %d", n, tc.pages)
			}
			if d := count(t, "resolver_rejected_total", "platform", "example", "reason", reasonBreaker) - rejected; d != 4 {
				t.Errorf("resolver_rejected_total{example,platform_breaker} +%v, want +4", d)
			}
			if _, err := s.Resolve(context.Background(), chanResolve()); err != nil || len(f.requests()) != tc.pages+1 {
				t.Errorf("another platform while open: %v, engine runs %d", err, len(f.requests()))
			}

			c.t = at.Add(breakerWindow)
			tripIt(2)
			if n := len(f.requests()); n != 2*tc.pages+1 {
				t.Errorf("engine runs %d after the window, want %d", n, 2*tc.pages+1)
			}
		})
	}
}

// TestRefusedPages: the engine's 403 trips a platform only for refusedPages
// distinct pages within refusedWindow, Resolve and Locate alike (ruling S5).
func TestRefusedPages(t *testing.T) {
	res := func(u string) func(*Resolver) error {
		return func(s *Resolver) error {
			_, err := s.Resolve(context.Background(), &lrp.ResolveRequest{Url: u})
			return err
		}
	}
	loc := func(page string) func(*Resolver) error {
		return func(s *Resolver) error {
			r := exampleLocate()
			r.Page = page
			_, err := s.Locate(context.Background(), r)
			return err
		}
	}
	p := examplePage
	for _, tc := range []struct {
		name  string
		calls []func(*Resolver) error
		every time.Duration
		trips float64
	}{
		{"the same page 3 times", []func(*Resolver) error{res(p(1)), res(p(1)), res(p(1))}, time.Second, 0},
		{"one page by Resolve and Locate", []func(*Resolver) error{res(p(1)), loc(p(1)), res(p(2))}, time.Second, 0},
		// ruling R21: a page is the rule and the path, not scheme, host or query
		{"one page on 3 hosts", []func(*Resolver) error{res(p(1)), res("https://www.example.org/p/1"), res("https://example.org/p/1")}, time.Second, 0},
		{"one page with 3 queries", []func(*Resolver) error{res(p(1)), res(p(1) + "?s=20"), loc(p(1) + "?a=1")}, time.Second, 0},
		{"one page over http and https", []func(*Resolver) error{res(p(1)), res("http://video.example.org/p/1"), res(p(2))}, time.Second, 0},
		{"3 pages within 60 s", []func(*Resolver) error{res(p(1)), res(p(2)), res(p(3))}, 29500 * time.Millisecond, 1},
		{"3 pages, the third by Locate", []func(*Resolver) error{res(p(1)), res(p(2)), loc(p(3))}, time.Second, 1},
		{"3 pages over 60 s", []func(*Resolver) error{res(p(1)), res(p(2)), res(p(3))}, 30 * time.Second, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := answer(engineReply{Class: classRefused, Status: 403, Exc: "HTTPError"})
			s, _ := testResolver(t, f, cdnFiles())
			c := fixedClock(s)
			trips := count(t, "resolver_breaker_trips_total", "platform", "example")
			for i, call := range tc.calls {
				if i > 0 {
					c.t = c.t.Add(tc.every)
				}
				if err := call(s); err != nil {
					t.Fatalf("call %d: %v", i, err)
				}
			}
			if d := count(t, "resolver_breaker_trips_total", "platform", "example") - trips; d != tc.trips {
				t.Errorf("trips +%v, want +%v", d, tc.trips)
			}
			_, err := s.Resolve(context.Background(), exampleResolve())
			if open := status.Code(err) == codes.ResourceExhausted; open != (tc.trips > 0) {
				t.Errorf("next call: %v, want open %v", err, tc.trips > 0)
			}
		})
	}
}

// TestEdgeRefusalDoesNotTrip: a CDN's 403 or 429 on the edge read answers
// its class but trips nothing, however many pages (ruling S5).
func TestEdgeRefusalDoesNotTrip(t *testing.T) {
	for _, st := range []int{http.StatusForbidden, http.StatusTooManyRequests} {
		t.Run(strconv.Itoa(st), func(t *testing.T) {
			cdn := http.NewServeMux()
			cdn.HandleFunc("/edge", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(st) })
			f := answer(with(func(e *engineEntry) { e.URL = "https://cdn.example.net/edge" }))
			s, _ := testResolver(t, f, cdn)
			fixedClock(s)
			trips := count(t, "resolver_breaker_trips_total", "platform", "example")
			class := map[int]string{http.StatusForbidden: classRefused, http.StatusTooManyRequests: classRateLimited}[st]
			for i := range refusedPages {
				wantRefusal(t, resolve(t, s, &lrp.ResolveRequest{Url: examplePage(i)}), class, int32(st))
			}
			if d := count(t, "resolver_breaker_trips_total", "platform", "example") - trips; d != 0 {
				t.Errorf("trips +%v, want 0", d)
			}
			resolve(t, s, exampleResolve())
			if n := len(f.requests()); n != refusedPages+1 {
				t.Errorf("engine runs %d, want %d", n, refusedPages+1)
			}
		})
	}
}

// TestLocalDoesNotTrip: our filter's refusal is local, not the engine's 403,
// so even refusedPages pages of it trip nothing.
func TestLocalDoesNotTrip(t *testing.T) {
	var got int
	f := metadataEngine(&got)
	s, _ := testResolver(t, f, cdnFiles())
	trips := count(t, "resolver_breaker_trips_total", "platform", "example")
	for i := range refusedPages + 1 {
		wantRefusal(t, resolve(t, s, &lrp.ResolveRequest{Url: fmt.Sprintf("https://example.org/p/%d", i)}), classLocal, 0)
	}
	if n := len(f.requests()); n != refusedPages+1 {
		t.Errorf("engine runs %d, want %d", n, refusedPages+1)
	}
	if d := count(t, "resolver_breaker_trips_total", "platform", "example") - trips; d != 0 {
		t.Errorf("trips +%v, want 0", d)
	}
}

func TestCancelFreesSlot(t *testing.T) { // Review Focus 5
	ctx, cancel := context.WithCancel(context.Background())
	var calls int
	f := &fakeRun{reply: func(ctx context.Context, _ engineRequest) engineReply {
		if calls++; calls == 1 {
			cancel()
			<-ctx.Done()
			return engineReply{Class: classBroken, Exc: "canceled"}
		}
		return engineReply{Entries: []engineEntry{clipEntry()}}
	}}
	s, _ := testResolver(t, f, cdnFiles())
	s.guard = newGuard(1, time.Now)
	total, _ := metricSum(t, "resolver_extract_total", "platform", "example")
	secs, _ := metricSum(t, "resolver_extract_seconds", "platform", "example")

	if _, err := s.Resolve(ctx, exampleResolve()); status.Code(err) != codes.Canceled {
		t.Fatalf("%v, want Canceled", err)
	}
	if v, _ := metricSum(t, "resolver_extract_total", "platform", "example"); v != total {
		t.Errorf("resolver_extract_total{example} %v after a cancel, want %v", v, total)
	}
	if v, _ := metricSum(t, "resolver_extract_seconds", "platform", "example"); v != secs {
		t.Errorf("resolver_extract_seconds{example} %v after a cancel, want %v", v, secs)
	}
	if c := resolve(t, s, exampleResolve()).GetClip(); c == nil || len(f.requests()) != 2 {
		t.Errorf("after a cancel: clip %v, engine runs %d", c, len(f.requests()))
	}
}

func TestSlotsFlag(t *testing.T) {
	for _, c := range []struct {
		env  string
		want int
		err  string
	}{{"0", 0, "RESOLVER_SLOTS must be at least 1"}, {"-1", 0, "RESOLVER_SLOTS must be at least 1"}, {"2", 2, ""}, {"", defaultSlots, ""}} {
		t.Setenv("RESOLVER_SLOTS", c.env)
		if c.env == "" {
			os.Unsetenv("RESOLVER_SLOTS")
		}
		app := cli.NewApp()
		app.Flags = RegisterResolverFlags(nil)
		var s *Resolver
		app.Action = func(ctx *cli.Context) (err error) {
			s, err = NewResolver(ctx)
			return err
		}
		err := app.Run([]string{"link-resolver"})
		switch {
		case c.err != "" && (err == nil || err.Error() != c.err):
			t.Errorf("RESOLVER_SLOTS=%q: %v, want %q", c.env, err, c.err)
		case c.err == "" && (err != nil || cap(s.guard.slots) != c.want):
			t.Errorf("RESOLVER_SLOTS=%q: %v, want %d slots", c.env, err, c.want)
		}
	}
}
