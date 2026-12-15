package services

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/urfave/cli"
	"github.com/webtor-io/link-resolver/platforms"
	lrp "github.com/webtor-io/link-resolver/proto"
	"github.com/webtor-io/torrent-store/links"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// testPlatforms is a platform list file of the rules example, chan and dark
// (off), then rules.
func testPlatforms(t *testing.T, rules ...string) *platforms.File {
	t.Helper()
	rules = append([]string{
		`{"name":"example","hosts":["example.org"],"extractors":["examplevideo"],"key":"{id}","secret":["^/c/"],"enabled":true}`,
		`{"name":"chan","hosts":["example.lan"],"extractors":["chanvideo"],"key":"{channel_id}/{id}","ua":"default","enabled":true}`,
		`{"name":"dark","hosts":["thp.test"],"extractors":["darkvideo"],"key":"{id}"}`,
	}, rules...)
	path := filepath.Join(t.TempDir(), "platforms.json")
	if err := os.WriteFile(path, []byte(`{"platforms":[`+strings.Join(rules, ",")+`]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	return platforms.NewFile(path, nil)
}

// fakeRun is the resolver's engine in these tests: it keeps every request
// and answers it with reply.
type fakeRun struct {
	reply func(context.Context, engineRequest) engineReply
	mu    sync.Mutex
	reqs  []engineRequest
}

func answer(r engineReply) *fakeRun {
	return &fakeRun{reply: func(context.Context, engineRequest) engineReply { return r }}
}

func (f *fakeRun) run(ctx context.Context, req engineRequest) engineReply {
	f.mu.Lock()
	f.reqs = append(f.reqs, req)
	f.mu.Unlock()
	return f.reply(ctx, req)
}

func (f *fakeRun) requests() []engineRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.reqs)
}

// cdnData is the CDN's file.
var cdnData = fileData(200000)

// cdnFiles serves cdnData at /v.mp4 with a strong ETag, 404 at /404 and the
// whole file with 200 at /200.
func cdnFiles() http.Handler {
	m := http.NewServeMux()
	m.Handle("/v.mp4", file(cdnData, `"5f3a"`, time.Time{}))
	m.HandleFunc("/404", http.NotFound)
	m.HandleFunc("/200", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(cdnData) })
	return m
}

// testResolver is a resolver over testPlatforms and engine f whose edges
// read cdn at cdn.example.net (80, and 443 over TLS); dialed are the
// addresses the edges asked for.
func testResolver(t *testing.T, f *fakeRun, cdn http.Handler) (s *Resolver, dialed func() []string) {
	t.Helper()
	s = newResolver(testPlatforms(t), f.run, filteredDial)
	s.edges, dialed = edgeClientFor(t, map[string]http.Handler{"cdn.example.net": cdn})
	return s, dialed
}

// clipEntry is the engine's record of the post at video.example.org/p/abc123.
func clipEntry() engineEntry {
	return engineEntry{
		ID: "abc123", WebpageURL: "https://video.example.org/p/abc123", Title: "Launch",
		FormatID: "http-720p", Ext: "mp4", Protocol: "https", URL: "https://cdn.example.net/v.mp4",
		Headers: map[string]string{"User-Agent": platforms.HonestUA, "Referer": "https://video.example.org/", "X-A": "1"},
		Cookie:  "s=1",
	}
}

// with is the engine's reply of clipEntry changed by change.
func with(change func(*engineEntry)) engineReply {
	e := clipEntry()
	change(&e)
	return engineReply{Entries: []engineEntry{e}}
}

func resolve(t *testing.T, s *Resolver, req *lrp.ResolveRequest) *lrp.ResolveReply {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	r, err := s.Resolve(ctx, req)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	return r
}

func locate(t *testing.T, s *Resolver, req *lrp.LocateRequest) *lrp.LocateReply {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	r, err := s.Locate(ctx, req)
	if err != nil {
		t.Fatalf("Locate: %v", err)
	}
	return r
}

func wantRefusal(t *testing.T, r interface{ GetRefusal() *lrp.Refusal }, class string, st int32) {
	t.Helper()
	if got := r.GetRefusal(); got.GetClass() != class || got.GetStatus() != st {
		t.Errorf("reply %v, want refusal %s %d", r, class, st)
	}
}

func TestResolveClip(t *testing.T) {
	cdn := &recorder{h: cdnFiles()}
	f := answer(engineReply{Entries: []engineEntry{clipEntry()}})
	s, _ := testResolver(t, f, cdn)
	r := resolve(t, s, &lrp.ResolveRequest{Url: "HTTPS://Video.Example.org/p/abc123?s=1#x"})

	fp, _ := links.ContentFP(200000, cdnData[:links.Edge], cdnData[200000-links.Edge:])
	want := &lrp.Clip{Plat: "example", Key: "abc123", Item: 0, Page: "https://video.example.org/p/abc123", Fmt: "http-720p",
		Size: 200000, Type: "video/mp4", Name: "Launch.mp4", Etag: `"5f3a"`, Fp: fp}
	if !proto.Equal(r.GetClip(), want) {
		t.Fatalf("reply %v\nwant clip %v", r, want)
	}
	reqs := f.requests()
	if len(reqs) != 1 {
		t.Fatalf("engine requests %+v", reqs)
	}
	q := reqs[0]
	if q.URL != "https://video.example.org/p/abc123?s=1" || !slices.Equal(q.Extractors, []string{"examplevideo"}) ||
		q.UA != "honest" || q.Fmt != "" || q.Op != "" || !strings.HasPrefix(q.Proxy, "http://127.0.0.1:") {
		t.Errorf("engine request %+v", q)
	}
	hs := cdn.requests()
	if len(hs) != 2 {
		t.Fatalf("CDN requests %v", hs)
	}
	for _, h := range hs {
		if h.Get("Cookie") != "s=1" || h.Get("Referer") != "https://video.example.org/" || h.Get("X-A") != "" {
			t.Errorf("CDN request headers %v", h)
		}
	}
}

func TestResolveRefusals(t *testing.T) {
	entries := func(n int) []engineEntry {
		es := make([]engineEntry, n)
		for i := range es {
			es[i] = clipEntry()
			es[i].ID = fmt.Sprint(i + 1)
		}
		return es
	}
	type row struct {
		name   string
		url    string
		reply  engineReply
		class  string
		status int32
		cdnHit bool // the edges were read
	}
	rows := []row{
		{name: "host of no rule", url: "https://other.example.net/x", class: classUnsupported},
		{name: "host of an off rule", url: "https://thp.test/x", class: classUnsupported},
		{name: "secret path", url: "https://example.org/c/123/45", class: classSigned},
		{name: "credentials", url: "https://u:p@example.org/x", class: classSigned},
		{name: "empty set", reply: engineReply{Set: true}, class: classUnsupported},
		{name: "21 entries", reply: engineReply{Set: true, Entries: entries(21)}, class: classUnsupported},
		{name: "a stream format", reply: with(func(e *engineEntry) { e.Protocol = "m3u8_native" }), class: classNoFormat},
		{name: "no id", reply: with(func(e *engineEntry) { e.ID = "" }), class: classBroken},
		{name: "CDN 404", reply: with(func(e *engineEntry) { e.URL = "https://cdn.example.net/404" }), class: classUnavailable, status: 404, cdnHit: true},
		{name: "CDN 200", reply: with(func(e *engineEntry) { e.URL = "https://cdn.example.net/200" }), class: classNoRange, status: 200, cdnHit: true},
	}
	for _, c := range []struct {
		class  string
		status int
	}{
		{classUnsupported, 0}, {classUnavailable, 404}, {classLogin, 0}, {classGeo, 0}, {classNoFormat, 0},
		{classRateLimited, 429}, {classRefused, 403}, {classNetwork, 0}, {classTimeout, 0}, {classBroken, 0},
	} {
		rows = append(rows, row{name: "engine " + c.class, reply: engineReply{Class: c.class, Status: c.status, Exc: "E"}, class: c.class, status: int32(c.status)})
	}
	for _, c := range rows {
		t.Run(c.name, func(t *testing.T) {
			f := answer(c.reply)
			s, dialed := testResolver(t, f, cdnFiles())
			u := c.url
			if u == "" {
				u = "https://video.example.org/p/abc123"
			}
			wantRefusal(t, resolve(t, s, &lrp.ResolveRequest{Url: u}), c.class, c.status)
			if c.url != "" && len(f.requests()) != 0 {
				t.Errorf("engine called: %+v", f.requests())
			}
			if hit := len(dialed()) > 0; hit != c.cdnHit {
				t.Errorf("CDN dialed %v, want %v", dialed(), c.cdnHit)
			}
		})
	}
}

func TestResolveInvalid(t *testing.T) {
	f := answer(engineReply{Entries: []engineEntry{clipEntry()}})
	s, _ := testResolver(t, f, cdnFiles())
	const u = "https://example.org/p/1"
	for _, req := range []*lrp.ResolveRequest{
		{Url: "ftp://example.org/x"},
		{Url: "not a url"},
		{Url: ""},
		{Url: u, Pick: "20"},
		{Url: u, Pick: "01"},
		{Url: u, Pick: "a"},
		{Url: u, Pick: "-1"},
		{Url: u, Pick: "1", Key: "k"},
		{Url: u, Key: "k", Item: 20},
		{Url: u, Key: "k", Item: -1},
	} {
		_, err := s.Resolve(context.Background(), req)
		if status.Code(err) != codes.InvalidArgument || strings.Contains(err.Error(), "example") {
			t.Errorf("%v: %v, want InvalidArgument without the address", req, err)
		}
	}
	if len(f.requests()) != 0 {
		t.Errorf("engine called: %+v", f.requests())
	}
}

func TestResolveSet(t *testing.T) {
	set := func(n int) engineReply {
		r := engineReply{Set: true}
		for i, title := range []string{"One", "Two", ""}[:n] {
			e := clipEntry()
			e.ID, e.Title, e.Duration = fmt.Sprint(i+1), title, []float64{10.7, 0, 5}[i]
			r.Entries = append(r.Entries, e)
		}
		return r
	}
	const u = "https://video.example.org/p/abc123"
	s, _ := testResolver(t, answer(set(3)), cdnFiles())

	r := resolve(t, s, &lrp.ResolveRequest{Url: u})
	var got []string
	for _, c := range r.GetCandidates().GetItems() {
		got = append(got, fmt.Sprintf("%s %d", c.Title, c.Duration))
	}
	if !slices.Equal(got, []string{"One 10", "Two 0", "video 5"}) {
		t.Errorf("candidates %q of %v", got, r)
	}
	if c := resolve(t, s, &lrp.ResolveRequest{Url: u, Pick: "1"}).GetClip(); c.GetKey() != "2" || c.GetItem() != 0 || c.GetName() != "Two.mp4" {
		t.Errorf("pick 1: clip %v", c)
	}
	if c := resolve(t, s, &lrp.ResolveRequest{Url: u, Pick: "2"}).GetClip(); c.GetKey() != "3" || c.GetName() != "video.mp4" {
		t.Errorf("pick 2: clip %v", c)
	}
	wantRefusal(t, resolve(t, s, &lrp.ResolveRequest{Url: u, Pick: "3"}), classUnavailable, 0)

	s, _ = testResolver(t, answer(set(1)), cdnFiles())
	if c := resolve(t, s, &lrp.ResolveRequest{Url: u}).GetClip(); c.GetKey() != "1" {
		t.Errorf("set of one: clip %v", c)
	}

	twenty := engineReply{Set: true}
	for i := range 20 {
		e := clipEntry()
		e.ID = fmt.Sprint(i + 1)
		twenty.Entries = append(twenty.Entries, e)
	}
	s, _ = testResolver(t, answer(twenty), cdnFiles())
	if n := len(resolve(t, s, &lrp.ResolveRequest{Url: u}).GetCandidates().GetItems()); n != 20 {
		t.Errorf("set of 20: %d candidates", n)
	}
}

func TestResolveByKey(t *testing.T) {
	cdn := http.NewServeMux()
	for i, n := range []int{100001, 100002, 100003} {
		cdn.Handle(fmt.Sprintf("/%d.mp4", i), file(fileData(n), `"e"`, time.Time{}))
	}
	var r engineReply
	for i, id := range []string{"42", "43", "42"} {
		e := clipEntry()
		e.ID, e.ChannelID, e.WebpageURL = id, "c1", "https://example.lan/c1/"+id
		e.URL = fmt.Sprintf("https://cdn.example.net/%d.mp4", i)
		r.Entries = append(r.Entries, e)
	}
	r.Set = true
	f := answer(r)
	s, _ := testResolver(t, f, cdn)
	const u = "https://example.lan/c1/42"

	c := resolve(t, s, &lrp.ResolveRequest{Url: u, Key: "c1/42", Item: 2}).GetClip()
	if c.GetPlat() != "chan" || c.GetKey() != "c1/42" || c.GetItem() != 2 || c.GetSize() != 100003 {
		t.Errorf("item 2: clip %v", c)
	}
	if c := resolve(t, s, &lrp.ResolveRequest{Url: u, Key: "c1/42"}).GetClip(); c.GetItem() != 0 || c.GetSize() != 100001 {
		t.Errorf("item 0: clip %v", c)
	}
	wantRefusal(t, resolve(t, s, &lrp.ResolveRequest{Url: u, Key: "c1/44"}), classUnavailable, 0)
	wantRefusal(t, resolve(t, s, &lrp.ResolveRequest{Url: u, Key: "c1/43", Item: 1}), classUnavailable, 0)
	for _, q := range f.requests() {
		if q.UA != "default" || !slices.Equal(q.Extractors, []string{"chanvideo"}) {
			t.Errorf("engine request %+v", q)
		}
	}
}

// metadataEngine asks its proxy for the cloud metadata address, keeps the
// status in got and answers refused 403, as the engine would.
func metadataEngine(got *int) *fakeRun {
	return &fakeRun{reply: func(_ context.Context, req engineRequest) engineReply {
		proxy, _ := url.Parse(req.Proxy)
		c := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxy)}}
		resp, err := c.Get("http://169.254.169.254/latest/meta-data/")
		if err == nil {
			*got = resp.StatusCode
			resp.Body.Close()
		}
		return engineReply{Class: classRefused, Status: 403, Exc: "HTTPError"}
	}}
}

func TestResolveLocalWins(t *testing.T) {
	var got int
	f := metadataEngine(&got)
	s, _ := testResolver(t, f, cdnFiles())
	wantRefusal(t, resolve(t, s, &lrp.ResolveRequest{Url: "https://example.org/p/1"}), classLocal, 0)
	if got != http.StatusForbidden {
		t.Errorf("the engine got %d through the proxy, want 403", got)
	}
}

func TestResolveCanceled(t *testing.T) {
	t.Run("engine", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		f := &fakeRun{reply: func(ctx context.Context, _ engineRequest) engineReply {
			cancel()
			<-ctx.Done()
			return engineReply{Class: classBroken, Exc: "canceled"}
		}}
		s, _ := testResolver(t, f, cdnFiles())
		_, err := s.Resolve(ctx, &lrp.ResolveRequest{Url: "https://example.org/p/1"})
		if status.Code(err) != codes.Canceled {
			t.Errorf("%v, want Canceled", err)
		}
	})
	t.Run("edges", func(t *testing.T) { // Task 5: a cancel comes from the edges as network
		ctx, cancel := context.WithCancel(context.Background())
		cdn := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			cancel()
			<-r.Context().Done()
		})
		s, _ := testResolver(t, answer(engineReply{Entries: []engineEntry{clipEntry()}}), cdn)
		_, err := s.Resolve(ctx, &lrp.ResolveRequest{Url: "https://example.org/p/1"})
		if status.Code(err) != codes.Canceled {
			t.Errorf("%v, want Canceled", err)
		}
	})
}

func TestLocate(t *testing.T) {
	req := func(change func(*lrp.LocateRequest)) *lrp.LocateRequest {
		r := &lrp.LocateRequest{Plat: "example", Page: "https://video.example.org/p/abc123", Key: "abc123", Fmt: "http-720p"}
		if change != nil {
			change(r)
		}
		return r
	}
	t.Run("locator", func(t *testing.T) {
		f := answer(engineReply{Entries: []engineEntry{clipEntry()}})
		s, dialed := testResolver(t, f, cdnFiles())
		r := locate(t, s, req(nil))
		want := &lrp.Locator{Url: "https://cdn.example.net/v.mp4",
			Headers: map[string]string{"User-Agent": platforms.HonestUA, "Referer": "https://video.example.org/"}, Cookie: "s=1"}
		if !proto.Equal(r.GetLocator(), want) {
			t.Errorf("reply %v, want locator %v", r, want)
		}
		q := f.requests()
		if len(q) != 1 || q[0].URL != "https://video.example.org/p/abc123" || q[0].Fmt != "http-720p" || q[0].UA != "honest" ||
			!slices.Equal(q[0].Extractors, []string{"examplevideo"}) || !strings.HasPrefix(q[0].Proxy, "http://127.0.0.1:") {
			t.Errorf("engine requests %+v", q)
		}
		if len(dialed()) != 0 {
			t.Errorf("Locate read the CDN: %v", dialed())
		}
	})
	for _, c := range []struct {
		name     string
		req      *lrp.LocateRequest
		reply    engineReply
		class    string
		status   int32
		noEngine bool
	}{
		{name: "no such platform", req: req(func(r *lrp.LocateRequest) { r.Plat = "nope" }), class: classOff, noEngine: true},
		{name: "rule off", req: req(func(r *lrp.LocateRequest) { r.Plat = "dark"; r.Page = "https://thp.test/p/1" }), class: classOff, noEngine: true},
		{name: "page off the rule", req: req(func(r *lrp.LocateRequest) { r.Page = "https://example.net/p/1" }), class: classOff, noEngine: true},
		{name: "secret page", req: req(func(r *lrp.LocateRequest) { r.Page = "https://video.example.org/c/1" }), class: classSigned, noEngine: true}, // ruling S3
		{name: "other format", req: req(nil), reply: with(func(e *engineEntry) { e.FormatID = "hd" }), class: classNoFormat},
		{name: "a stream format", req: req(nil), reply: with(func(e *engineEntry) { e.Protocol = "m3u8_native" }), class: classNoFormat},
		{name: "other entry", req: req(nil), reply: with(func(e *engineEntry) { e.ID = "zzz" }), class: classUnavailable},
		{name: "other item", req: req(func(r *lrp.LocateRequest) { r.Item = 1 }), reply: engineReply{Entries: []engineEntry{clipEntry()}}, class: classUnavailable},
		{name: "no key", req: req(nil), reply: with(func(e *engineEntry) { e.ID = "" }), class: classBroken},
		{name: "engine rate_limited", req: req(nil), reply: engineReply{Class: classRateLimited, Status: 429}, class: classRateLimited, status: 429},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := answer(c.reply)
			s, _ := testResolver(t, f, cdnFiles())
			wantRefusal(t, locate(t, s, c.req), c.class, c.status)
			if called := len(f.requests()) > 0; called == c.noEngine {
				t.Errorf("engine called %v", f.requests())
			}
		})
	}
}

func TestLocateLocatorURL(t *testing.T) { // ruling S4; R2: a cookie only over https
	for _, c := range []struct{ url, class string }{
		{"https://cdn.example.net:443/v.mp4", ""},
		{"http://cdn.example.net/v.mp4", classNetwork},
		{"https://u:p@cdn.example.net/v.mp4", classNetwork},
		{"https://127.0.0.1/v.mp4", classNetwork},
		{"https://10.0.0.1/v.mp4", classNetwork},
		{"https://169.254.169.254/v.mp4", classNetwork},
		{"https://[::1]/v.mp4", classNetwork},
		{"https://[::ffff:10.0.0.1]/v.mp4", classNetwork},
		{"https://cdn.example.net:8443/v.mp4", classNetwork},
		{"https:///v.mp4", classNetwork},
		{"://cdn.example.net/v.mp4", classNetwork},
		// ruling R27: names that are this host or an IPv4 address in another form
		{"https://localhost/v.mp4", classNetwork},
		{"https://LocalHost/v.mp4", classNetwork},
		{"https://cdn.localhost/v.mp4", classNetwork},
		{"https://cdn.example.net./v.mp4", classNetwork},
		{"https://127.0.0.1./v.mp4", classNetwork},
		{"https://2130706433/v.mp4", classNetwork},
		{"https://0x7f000001/v.mp4", classNetwork},
		{"https://0X7F.1/v.mp4", classNetwork},
		{"https://127.1/v.mp4", classNetwork},
		{"https://0177.0.0.1/v.mp4", classNetwork},
		{"https://192.0.2.1/v.mp4", ""},
		{"https://v1.123.example.net/v.mp4", ""},
	} {
		t.Run(c.url, func(t *testing.T) {
			s, _ := testResolver(t, answer(with(func(e *engineEntry) { e.URL = c.url })), cdnFiles())
			r := locate(t, s, &lrp.LocateRequest{Plat: "example", Page: "https://video.example.org/p/abc123", Key: "abc123", Fmt: "http-720p"})
			if c.class != "" {
				wantRefusal(t, r, c.class, 0)
			} else if l := r.GetLocator(); l.GetUrl() != c.url || l.GetCookie() != "s=1" {
				t.Errorf("reply %v, want the locator with its cookie", r)
			}
		})
	}
}

func TestLocateThumb(t *testing.T) { // a thumbnail leaves only as publicHTTPS, and never refuses the locator
	for _, c := range []struct{ thumb, want string }{
		{"https://img.example.net/t.jpg", "https://img.example.net/t.jpg"},
		{"http://img.example.net/t.jpg", ""},
		{"https://u:p@img.example.net/t.jpg", ""},
		{"https://10.0.0.1/t.jpg", ""},
		{"https://localhost/t.jpg", ""},
		{"https://img.example.net:8443/t.jpg", ""},
		{"", ""},
	} {
		t.Run(c.thumb, func(t *testing.T) {
			s, _ := testResolver(t, answer(with(func(e *engineEntry) { e.Thumb = c.thumb })), cdnFiles())
			r := locate(t, s, &lrp.LocateRequest{Plat: "example", Page: "https://video.example.org/p/abc123", Key: "abc123", Fmt: "http-720p"})
			l := r.GetLocator()
			if l.GetUrl() == "" || l.GetCookie() != "s=1" {
				t.Fatalf("reply %v, want the locator with its cookie", r)
			}
			if l.GetThumb() != c.want {
				t.Errorf("thumb %q, want %q", l.GetThumb(), c.want)
			}
		})
	}
}

func TestSecretPageFailsClosed(t *testing.T) {
	rule := platforms.Rule{Secret: []string{"^/c/"}}
	if !secretPage(platforms.Rule{Secret: []string{"("}}, "https://example.org/p/1") || !secretPage(rule, "://example.org/p/1") {
		t.Error("a pattern that does not compile, or an address that does not parse, is not secret")
	}
	if secretPage(rule, "https://example.org/p/1?c=/c/") || !secretPage(rule, "https://example.org/c/1") {
		t.Error("the pattern is not matched against path and query")
	}
}

// A rule's rewrite: the engine reads the plain form of the post's address,
// the secret patterns hold for both forms, and the gone markers go to the
// engine.
func TestResolveRewrite(t *testing.T) {
	const pre = `{"name":"pre","hosts":["example.com"],"extractors":["prevideo"],"key":"{id}","secret":["^/c/"],` +
		`"rewrite":[{"path":"^/m/(.+)$","to":"/$1"}],"gone":["Not found"],"enabled":true}`
	f := answer(engineReply{Entries: []engineEntry{clipEntry()}})
	s := newResolver(testPlatforms(t, pre), f.run, filteredDial)
	s.edges, _ = edgeClientFor(t, map[string]http.Handler{"cdn.example.net": cdnFiles()})

	// the entry's page is on no host of the rule: the clip's is the address the engine read
	r := resolve(t, s, &lrp.ResolveRequest{Url: "https://example.com/m/chan/12?t=1"})
	if p := r.GetClip().GetPage(); p != "https://example.com/chan/12?t=1" {
		t.Errorf("clip page %q, reply %v", p, r)
	}
	reqs := f.requests()
	if len(reqs) != 1 || reqs[0].URL != "https://example.com/chan/12?t=1" || !slices.Equal(reqs[0].Gone, []string{"Not found"}) {
		t.Fatalf("engine requests %+v", reqs)
	}
	wantRefusal(t, resolve(t, s, &lrp.ResolveRequest{Url: "https://example.com/m/c/1/2"}), classSigned, 0)
	if n := len(f.requests()); n != 1 {
		t.Errorf("the engine read a secret page: %d requests", n)
	}
	// a rule without rewrite or gone: the address as pasted, no markers
	resolve(t, s, &lrp.ResolveRequest{Url: "https://video.example.org/m/abc123"})
	if q := f.requests()[1]; q.URL != "https://video.example.org/m/abc123" || q.Gone != nil {
		t.Errorf("engine request %+v", q)
	}

	// the breaker's page (ruling R21) is the address the engine read, so
	// both forms of one post are one page
	s = newResolver(testPlatforms(t, pre), answer(engineReply{Class: classRefused, Status: 403, Exc: "HTTPError"}).run, filteredDial)
	wantRefusal(t, resolve(t, s, &lrp.ResolveRequest{Url: "https://example.com/m/chan/12"}), classRefused, 403)
	if pages := s.guard.refusals["pre"]; len(pages) != 1 || pages["/chan/12"].IsZero() {
		t.Errorf("refused pages %v, want /chan/12", pages)
	}
}

func TestResolveSecretWebpage(t *testing.T) { // ruling S3: the engine's page is not the clip's when secret
	s, _ := testResolver(t, answer(with(func(e *engineEntry) { e.WebpageURL = "https://video.example.org/c/9" })), cdnFiles())
	const u = "https://video.example.org/p/abc123"
	if p := resolve(t, s, &lrp.ResolveRequest{Url: u}).GetClip().GetPage(); p != u {
		t.Errorf("clip page %q, want %q", p, u)
	}
}

func TestLocateInvalid(t *testing.T) {
	f := answer(engineReply{Entries: []engineEntry{clipEntry()}})
	s, _ := testResolver(t, f, cdnFiles())
	ok := lrp.LocateRequest{Plat: "example", Page: "https://example.org/x", Key: "k", Fmt: "f"}
	for _, change := range []func(r *lrp.LocateRequest){
		func(r *lrp.LocateRequest) { r.Plat = "Bad" },
		func(r *lrp.LocateRequest) { r.Key = "" },
		func(r *lrp.LocateRequest) { r.Fmt = "a+b" },
		func(r *lrp.LocateRequest) { r.Fmt = "" },
		func(r *lrp.LocateRequest) { r.Page = "http://example.org/x" },
		func(r *lrp.LocateRequest) { r.Page = "https://EXAMPLE.org/x" },
		func(r *lrp.LocateRequest) { r.Page = "https://u:p@example.org/x" },
		func(r *lrp.LocateRequest) { r.Item = 20 },
		func(r *lrp.LocateRequest) { r.Item = -1 },
	} {
		r := proto.Clone(&ok).(*lrp.LocateRequest)
		change(r)
		_, err := s.Locate(context.Background(), r)
		if status.Code(err) != codes.InvalidArgument || strings.Contains(err.Error(), "example") {
			t.Errorf("%v: %v, want InvalidArgument without the address", r, err)
		}
	}
	if len(f.requests()) != 0 {
		t.Errorf("engine called: %+v", f.requests())
	}
}

func TestLocateSetOtherEntriesLackFmt(t *testing.T) { // Review Focus 1
	one, two := clipEntry(), clipEntry()
	one.ID, one.FormatID, one.URL = "1", "sd", "https://cdn.example.net/1.mp4"
	two.ID, two.FormatID, two.URL = "2", "hd", "https://cdn.example.net/2.mp4"
	s, _ := testResolver(t, answer(engineReply{Set: true, Entries: []engineEntry{one, two}}), cdnFiles())
	r := locate(t, s, &lrp.LocateRequest{Plat: "example", Page: "https://video.example.org/p/abc123", Key: "2", Fmt: "hd"})
	if r.GetLocator().GetUrl() != "https://cdn.example.net/2.mp4" {
		t.Errorf("reply %v, want the locator of entry 2", r)
	}
}

func TestNoPlatformsFile(t *testing.T) {
	f := answer(engineReply{Entries: []engineEntry{clipEntry()}})
	s := newResolver(nil, f.run, filteredDial)
	wantRefusal(t, resolve(t, s, &lrp.ResolveRequest{Url: "https://example.org/x"}), classUnsupported, 0)
	wantRefusal(t, locate(t, s, &lrp.LocateRequest{Plat: "example", Page: "https://example.org/x", Key: "x", Fmt: "f"}), classOff, 0)
	if len(f.requests()) != 0 {
		t.Errorf("engine called: %+v", f.requests())
	}
}

func TestStartLines(t *testing.T) {
	hook := logtest.NewGlobal()
	defer log.StandardLogger().ReplaceHooks(log.LevelHooks{})
	path := filepath.Join(t.TempDir(), "platforms.json")
	run := func(args ...string) error {
		hook.Reset()
		app := cli.NewApp()
		app.Flags = RegisterResolverFlags(nil)
		app.Action = func(c *cli.Context) error {
			_, err := NewResolver(c)
			return err
		}
		return app.Run(append([]string{"link-resolver"}, args...))
	}
	for _, c := range []struct {
		args []string
		want string
	}{
		{nil, "link platforms: off, LINK_PLATFORMS_FILE is not set"},
		{[]string{"--link-platforms-file", path}, "link platforms: " + path + ", re-read every 30s"},
	} {
		if err := run(c.args...); err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, e := range hook.AllEntries() {
			got = append(got, e.Message)
		}
		if !slices.Equal(got, []string{c.want}) {
			t.Errorf("%q: lines %q, want %q", c.args, got, c.want)
		}
	}
	if err := run("--engine", " "); err == nil {
		t.Error("an empty engine command started")
	}
}
