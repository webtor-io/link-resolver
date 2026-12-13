package services

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	lrp "github.com/webtor-io/link-resolver/proto"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// metricSum sums the series of name on the default registry whose labels
// include labels (pairs of name and value): counter values, histogram sample
// counts. n is how many series matched. Gathering, unlike
// testutil.ToFloat64, creates no series.
func metricSum(t *testing.T, name string, labels ...string) (sum float64, n int) {
	t.Helper()
	mfs, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, mf := range mfs {
		if mf.GetName() != name {
			continue
		}
	metrics:
		for _, m := range mf.GetMetric() {
			for i := 0; i+1 < len(labels); i += 2 {
				found := false
				for _, l := range m.GetLabel() {
					found = found || l.GetName() == labels[i] && l.GetValue() == labels[i+1]
				}
				if !found {
					continue metrics
				}
			}
			n++
			if h := m.GetHistogram(); h != nil {
				sum += float64(h.GetSampleCount())
			} else {
				sum += m.GetCounter().GetValue()
			}
		}
	}
	return sum, n
}

func TestCallMetricsAndLog(t *testing.T) {
	hook := logtest.NewGlobal()
	defer log.StandardLogger().ReplaceHooks(log.LevelHooks{})
	ctx := context.Background()
	resolveURL := func(u string) func(*Resolver) error {
		return func(s *Resolver) error {
			_, err := s.Resolve(ctx, &lrp.ResolveRequest{Url: u})
			return err
		}
	}
	locateOf := func(plat string) func(*Resolver) error {
		return func(s *Resolver) error {
			r := exampleLocate()
			r.Plat = plat
			_, err := s.Locate(ctx, r)
			return err
		}
	}
	clip := engineReply{Entries: []engineEntry{clipEntry()}}
	set := engineReply{Set: true, Entries: []engineEntry{clipEntry(), clipEntry()}}
	set.Entries[1].ID = "abc124"
	const page = "https://video.example.org/p/abc123?s=1"

	for _, c := range []struct {
		name               string
		reply              engineReply
		call               func(*Resolver) error
		plat, rpc, outcome string
		id                 bool
		exc, reason        string
	}{
		{"clip", clip, resolveURL(page), "example", rpcResolve, outcomeOK, true, "", ""},
		{"candidates", set, resolveURL(page), "example", rpcResolve, outcomeCandidates, false, "", ""},
		{"refusal", engineReply{Class: classUnavailable, Status: 404, Exc: "HTTPError"}, resolveURL(page), "example", rpcResolve, classUnavailable, false, "", ""},
		{"broken", engineReply{Class: classBroken, Exc: "KeyError"}, resolveURL(page), "example", rpcResolve, classBroken, false, "KeyError", ""},
		{"no rule", clip, resolveURL("https://other.example.net/x"), platformNone, rpcResolve, classUnsupported, false, "", whyNoRule},
		{"no extractor", engineReply{Class: classUnsupported, Exc: "DownloadError", Reason: whyNoExtractor}, resolveURL(page), "example", rpcResolve, classUnsupported, false, "", whyNoExtractor},
		{"no result", engineReply{Class: classUnsupported, Reason: whyNoResult}, locateOf("example"), "example", rpcLocate, classUnsupported, false, "", whyNoResult},
		{"empty set", engineReply{Set: true}, resolveURL(page), "example", rpcResolve, classUnsupported, false, "", whySetSize},
		{"reason of another class", engineReply{Class: classUnavailable, Reason: whyNoVideo}, resolveURL(page), "example", rpcResolve, classUnavailable, false, "", ""},
		{"signed", clip, resolveURL("https://u:p@example.org/x"), platformNone, rpcResolve, classSigned, false, "", ""},
		{"locator", clip, locateOf("example"), "example", rpcLocate, outcomeOK, false, "", ""},
		{"no platform", clip, locateOf("nope"), platformNone, rpcLocate, classOff, false, "", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, _ := testResolver(t, answer(c.reply), cdnFiles())
			total := count(t, "resolver_extract_total", "platform", c.plat, "rpc", c.rpc, "outcome", c.outcome)
			secs := count(t, "resolver_extract_seconds", "platform", c.plat, "rpc", c.rpc)
			hook.Reset()
			if err := c.call(s); err != nil {
				t.Fatal(err)
			}
			if d := count(t, "resolver_extract_total", "platform", c.plat, "rpc", c.rpc, "outcome", c.outcome) - total; d != 1 {
				t.Errorf("resolver_extract_total{%s,%s,%s} +%v, want +1", c.plat, c.rpc, c.outcome, d)
			}
			if d := count(t, "resolver_extract_seconds", "platform", c.plat, "rpc", c.rpc) - secs; d != 1 {
				t.Errorf("resolver_extract_seconds{%s,%s} count +%v, want +1", c.plat, c.rpc, d)
			}
			var lines []*log.Entry
			for _, e := range hook.AllEntries() {
				for _, bad := range []string{"example.org/", "abc123", "cdn.example.net", "s=1"} {
					if strings.Contains(e.Message+fmt.Sprint(e.Data), bad) {
						t.Errorf("log entry %q %v holds %q", e.Message, e.Data, bad)
					}
				}
				if e.Message == "clip call finished" {
					lines = append(lines, e)
				}
			}
			if len(lines) != 1 {
				t.Fatalf("%d lines \"clip call finished\", want 1", len(lines))
			}
			e := lines[0]
			if e.Level != log.InfoLevel || e.Data["platform"] != c.plat || e.Data["rpc"] != c.rpc || e.Data["outcome"] != c.outcome {
				t.Errorf("line %v %v", e.Level, e.Data)
			}
			if _, ok := e.Data["ms"].(int64); !ok {
				t.Errorf("ms %#v, want an int64", e.Data["ms"])
			}
			if id, ok := e.Data["id"].(string); ok != c.id || ok && id == "" {
				t.Errorf("id %#v, want one: %v", e.Data["id"], c.id)
			}
			if exc, ok := e.Data["exc"]; ok != (c.exc != "") || ok && exc != c.exc {
				t.Errorf("exc %#v, want %q", exc, c.exc)
			}
			if reason, ok := e.Data["reason"]; ok != (c.reason != "") || ok && reason != c.reason {
				t.Errorf("reason %#v, want %q", reason, c.reason)
			}
			for k := range e.Data {
				if !strings.Contains(" platform rpc outcome ms id exc reason ", " "+k+" ") {
					t.Errorf("field %q", k)
				}
			}
		})
	}

	t.Run("invalid", func(t *testing.T) {
		s, _ := testResolver(t, answer(clip), cdnFiles())
		total, _ := metricSum(t, "resolver_extract_total")
		secs, _ := metricSum(t, "resolver_extract_seconds")
		hook.Reset()
		_, err1 := s.Resolve(ctx, &lrp.ResolveRequest{Url: "ftp://example.org/x"})
		_, err2 := s.Locate(ctx, &lrp.LocateRequest{})
		if status.Code(err1) != codes.InvalidArgument || status.Code(err2) != codes.InvalidArgument {
			t.Fatalf("%v, %v, want InvalidArgument", err1, err2)
		}
		if v, _ := metricSum(t, "resolver_extract_total"); v != total {
			t.Errorf("resolver_extract_total %v, want %v", v, total)
		}
		if v, _ := metricSum(t, "resolver_extract_seconds"); v != secs {
			t.Errorf("resolver_extract_seconds %v, want %v", v, secs)
		}
		if n := len(hook.AllEntries()); n != 0 {
			t.Errorf("%d log entries, want none", n)
		}
	})
}

func TestSeriesOnLoad(t *testing.T) {
	// A rule of its own: the other tests count calls of example.
	pf := testPlatforms(t, `{"name":"onload","hosts":["onload.example.net"],"extractors":["examplevideo"],"key":"{id}","enabled":true}`)
	s := newResolver(pf, answer(engineReply{}).run, filteredDial)
	done := make(chan error)
	go func() { done <- s.Serve() }()
	s.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	for _, c := range [][]string{
		{"resolver_extract_total", "platform", "onload", "rpc", rpcLocate, "outcome", classOff},
		{"resolver_extract_total", "platform", "onload", "rpc", rpcResolve, "outcome", outcomeCandidates},
		{"resolver_extract_seconds", "platform", "onload", "rpc", rpcLocate},
		{"resolver_breaker_trips_total", "platform", "onload"},
		{"resolver_rejected_total", "platform", "onload", "reason", reasonBreaker},
		{"resolver_rejected_total", "platform", "onload", "reason", reasonBusy},
		{"resolver_extract_total", "platform", platformNone, "rpc", rpcResolve, "outcome", classUnsupported},
		{"resolver_extract_total", "platform", platformNone, "rpc", rpcLocate, "outcome", classOff},
	} {
		if _, n := metricSum(t, c[0], c[1:]...); n != 1 {
			t.Errorf("%v: %d series, want 1", c, n)
		}
	}
	if v, n := metricSum(t, "resolver_extract_total", "platform", "onload"); n != 2*(2+len(classes)) || v != 0 {
		t.Errorf("resolver_extract_total{onload}: %d series of %v, want %d of 0", n, v, 2*(2+len(classes)))
	}
	if v, _ := metricSum(t, "resolver_rejected_total", "platform", "onload"); v != 0 {
		t.Errorf("resolver_rejected_total{onload} %v, want 0", v)
	}
	if _, n := metricSum(t, "resolver_extract_total", "platform", "dark"); n != 0 {
		t.Errorf("an off rule has %d series", n)
	}
}
