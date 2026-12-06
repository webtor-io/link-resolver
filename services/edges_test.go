package services

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/webtor-io/link-resolver/platforms"
	"github.com/webtor-io/torrent-store/links"
)

// fileData is n bytes of i % 251, so that no two edges of a file are alike.
func fileData(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i % 251)
	}
	return b
}

// file serves data by http.ServeContent, under ETag etag when it is not ""
// and Last-Modified mod when it is not zero.
func file(data []byte, etag string, mod time.Time) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if etag != "" {
			w.Header().Set("ETag", etag)
		}
		http.ServeContent(w, r, "", mod, bytes.NewReader(data))
	}
}

func redirect(to string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", to)
		w.WriteHeader(http.StatusFound)
	}
}

// recorder keeps the headers of every request its handler gets.
type recorder struct {
	h    http.Handler
	mu   sync.Mutex
	reqs []http.Header
}

func (r *recorder) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	r.reqs = append(r.reqs, req.Header.Clone())
	r.mu.Unlock()
	r.h.ServeHTTP(w, req)
}

func (r *recorder) requests() []http.Header {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.reqs)
}

// edgeClientFor serves each host's handler on its port 80, and over TLS on
// its port 443, and gives a client routed to them; every other address goes
// through the real filter.
func edgeClientFor(t *testing.T, hosts map[string]http.Handler) (*edgeClient, func() []string) {
	t.Helper()
	routes := map[string]string{}
	var roots *x509.CertPool
	for host, h := range hosts {
		srv, tlsSrv := httptest.NewServer(h), httptest.NewTLSServer(h)
		t.Cleanup(srv.Close)
		t.Cleanup(tlsSrv.Close)
		routes[host+":80"], routes[host+":443"] = srv.Listener.Addr().String(), tlsSrv.Listener.Addr().String()
		roots = tlsSrv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	}
	dial, dialed := routedDial(routes)
	c := newEdgeClient(dial)
	// Every test server has one certificate, of example.com, not of the routed hosts.
	c.http.Transport.(*http.Transport).TLSClientConfig = &tls.Config{RootCAs: roots, ServerName: "example.com"}
	t.Cleanup(c.http.CloseIdleConnections)
	return c, dialed
}

func readEdges(t *testing.T, c *edgeClient, rawURL string, headers map[string]string, cookie string) (edges, string, int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return c.read(ctx, rawURL, headers, cookie)
}

const cdnURL = "https://cdn.example.org/v.mp4"

var cdnHeaders = map[string]string{"User-Agent": platforms.HonestUA, "Referer": "https://video.example.org/"}

func TestEdgesRead(t *testing.T) {
	t.Run("two edges", func(t *testing.T) {
		b := fileData(200000)
		cdn := &recorder{h: file(b, `"5f3a"`, time.Time{})}
		c, _ := edgeClientFor(t, map[string]http.Handler{"cdn.example.org": cdn})
		e, class, _ := readEdges(t, c, cdnURL, cdnHeaders, "s=1")
		fp, _ := links.ContentFP(200000, b[:65536], b[134464:])
		if class != "" || e.Size != 200000 || e.ETag != `"5f3a"` || e.MTime != "" || e.FP != fp {
			t.Fatalf("class %q, edges %+v; want fp %s", class, e, fp)
		}
		var ranges []string
		for _, h := range cdn.requests() {
			ranges = append(ranges, h.Get("Range"))
			if h.Get("Cookie") != "s=1" || h.Get("Referer") != "https://video.example.org/" || h.Get("User-Agent") != platforms.HonestUA {
				t.Errorf("request headers %v", h)
			}
		}
		if !slices.Equal(ranges, []string{"bytes=0-65535", "bytes=134464-199999"}) {
			t.Fatalf("ranges %q", ranges)
		}
	})
	t.Run("sizes", func(t *testing.T) {
		for _, r := range []struct {
			size   int
			ranges []string
		}{
			{100000, []string{"bytes=0-65535", "bytes=65536-99999"}},
			{65536, []string{"bytes=0-65535"}},
			{10, []string{"bytes=0-65535"}},
		} {
			b := fileData(r.size)
			cdn := &recorder{h: file(b, `"5f3a"`, time.Time{})}
			c, _ := edgeClientFor(t, map[string]http.Handler{"cdn.example.org": cdn})
			e, class, _ := readEdges(t, c, cdnURL, cdnHeaders, "")
			head, tail := b[:min(r.size, links.Edge)], b[min(r.size, links.Edge):]
			fp, _ := links.ContentFP(int64(r.size), head, tail)
			var ranges []string
			for _, h := range cdn.requests() {
				ranges = append(ranges, h.Get("Range"))
			}
			if class != "" || e.Size != int64(r.size) || e.FP != fp || !slices.Equal(ranges, r.ranges) {
				t.Errorf("%d bytes: class %q, edges %+v, ranges %q; want fp %s, ranges %q", r.size, class, e, ranges, fp, r.ranges)
			}
		}
	})
	t.Run("user agent", func(t *testing.T) {
		for _, r := range []struct {
			headers map[string]string
			ua      string
		}{
			{map[string]string{"Referer": "https://video.example.org/"}, platforms.HonestUA},
			{map[string]string{"User-Agent": "u/1"}, "u/1"},
		} {
			cdn := &recorder{h: file(fileData(10), `"5f3a"`, time.Time{})}
			c, _ := edgeClientFor(t, map[string]http.Handler{"cdn.example.org": cdn})
			if _, class, _ := readEdges(t, c, cdnURL, r.headers, ""); class != "" {
				t.Fatal(class)
			}
			if ua := cdn.requests()[0].Get("User-Agent"); ua != r.ua {
				t.Errorf("headers %v: CDN saw User-Agent %q, want %q", r.headers, ua, r.ua)
			}
		}
	})

	b := fileData(200000)
	mod := time.Date(2026, 11, 3, 10, 0, 0, 0, time.UTC)
	withCC := func(cc string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", cc)
			file(b, `"5f3a"`, time.Time{})(w, r)
		}
	}
	status := func(code int) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }
	}
	for _, r := range []struct {
		name   string
		h      http.Handler
		class  string
		status int
		check  func(edges) bool
	}{
		{"weak etag", file(b, `W/"x"`, time.Time{}), classNoRange, 206, nil},
		{"last-modified only", file(b, "", mod), "", 206, func(e edges) bool {
			return e.ETag == "" && e.MTime == "Tue, 03 Nov 2026 10:00:00 GMT"
		}},
		{"weak etag and last-modified", file(b, `W/"x"`, mod), "", 206, func(e edges) bool {
			return e.ETag == "" && e.MTime == "Tue, 03 Nov 2026 10:00:00 GMT"
		}},
		{"etag of 300 bytes", file(b, `"`+strings.Repeat("x", 298)+`"`, time.Time{}), classNoRange, 206, nil},
		{"200 to a range", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("ETag", `"5f3a"`)
			_, _ = w.Write(b)
		}), classNoRange, 200, nil},
		{"206 of another range", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("ETag", `"5f3a"`)
			w.Header().Set("Content-Range", "bytes 0-9/1000")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(b[:10])
		}), classNoRange, 206, nil},
		{"tail of another etag", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			etag := `"5f3a"`
			if !strings.HasPrefix(r.Header.Get("Range"), "bytes=0-") {
				etag = `"other"`
			}
			file(b, etag, time.Time{})(w, r)
		}), classNoRange, 206, nil},
		{"tail of another offset", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.Header.Set("Range", "bytes=0-65535") // the head again, as long as the tail asked
			file(b, `"5f3a"`, time.Time{})(w, r)
		}), classNoRange, 206, nil},
		{"tail of another length", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			data := b
			if !strings.HasPrefix(r.Header.Get("Range"), "bytes=0-") {
				data = fileData(200001)
			}
			file(data, `"5f3a"`, time.Time{})(w, r)
		}), classNoRange, 206, nil},
		{"404", status(404), classUnavailable, 404, nil},
		{"410", status(410), classUnavailable, 410, nil},
		{"429", status(429), classRateLimited, 429, nil},
		{"401", status(401), classRefused, 401, nil},
		{"403", status(403), classRefused, 403, nil},
		{"503", status(503), classNetwork, 503, nil},
		{"416", status(416), classNoRange, 416, nil},
		{"private", withCC("private"), "", 206, func(e edges) bool { return e.NoStore && e.MaxAge == nil }},
		{"s-maxage over max-age", withCC("max-age=60, s-maxage=30"), "", 206, func(e edges) bool {
			return !e.NoStore && e.MaxAge != nil && *e.MaxAge == 30
		}},
	} {
		t.Run(r.name, func(t *testing.T) {
			c, _ := edgeClientFor(t, map[string]http.Handler{"cdn.example.org": r.h})
			e, class, st := readEdges(t, c, cdnURL, cdnHeaders, "")
			if class != r.class || st != r.status || r.check != nil && !r.check(e) {
				t.Fatalf("class %q, status %d, edges %+v; want %q, %d", class, st, e, r.class, r.status)
			}
		})
	}
	t.Run("headers held past the deadline", func(t *testing.T) {
		c, _ := edgeClientFor(t, map[string]http.Handler{"cdn.example.org": http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-time.After(3 * time.Second):
			}
		})})
		c.timeout = 200 * time.Millisecond
		start := time.Now()
		if _, class, st := readEdges(t, c, cdnURL, cdnHeaders, ""); class != classTimeout || st != 0 {
			t.Fatalf("class %q, status %d; want timeout, 0", class, st)
		}
		if d := time.Since(start); d > 2*time.Second {
			t.Fatalf("took %v", d)
		}
	})
}

// chain redirects /r/<n> to /r/<n-1> and serves the file at /r/0.
func chain(b []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		n, _ := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/r/"))
		if n > 0 {
			redirect(fmt.Sprintf("/r/%d", n-1))(w, r)
			return
		}
		file(b, `"5f3a"`, time.Time{})(w, r)
	}
}

func TestEdgesRedirect(t *testing.T) {
	b := fileData(10)
	t.Run("metadata address", func(t *testing.T) {
		c, dialed := edgeClientFor(t, map[string]http.Handler{"cdn.example.org": redirect("http://169.254.169.254/x")})
		if _, class, _ := readEdges(t, c, cdnURL, cdnHeaders, "s=1"); class != classLocal {
			t.Fatalf("class %q, want local", class)
		}
		if d := dialed(); !slices.Equal(d, []string{"cdn.example.org:443", "169.254.169.254:80"}) {
			t.Fatalf("dialed %v", d)
		}
	})
	for _, r := range []struct {
		name, start string
		h           http.Handler
		class       string
	}{
		{"credentials", cdnURL, redirect("http://u:p@media.example.net/v.mp4"), classLocal},
		{"another scheme", cdnURL, redirect("ftp://media.example.net/"), classLocal},
		{"5 redirects", "https://cdn.example.org/r/5", chain(b), ""},
		{"6 redirects", "https://cdn.example.org/r/6", chain(b), classNetwork},
		{"location that does not parse", cdnURL, redirect(":::"), classNetwork},
		{"locator of another scheme", "ftp://cdn.example.org/v.mp4", file(b, `"5f3a"`, time.Time{}), classLocal},
		{"locator with credentials", "https://u:p@cdn.example.org/v.mp4", file(b, `"5f3a"`, time.Time{}), classLocal},
	} {
		t.Run(r.name, func(t *testing.T) {
			c, dialed := edgeClientFor(t, map[string]http.Handler{"cdn.example.org": r.h})
			if _, class, _ := readEdges(t, c, r.start, cdnHeaders, ""); class != r.class {
				t.Fatalf("class %q, want %q", class, r.class)
			}
			for _, d := range dialed() {
				if d != "cdn.example.org:443" {
					t.Fatalf("dialed %v", dialed())
				}
			}
		})
	}
}

func TestEdgesCookieStaysOnHost(t *testing.T) {
	b := fileData(200000)
	t.Run("another host", func(t *testing.T) {
		cdn := &recorder{h: redirect("http://media.example.net/v.mp4")}
		media := &recorder{h: file(b, `"5f3a"`, time.Time{})}
		c, _ := edgeClientFor(t, map[string]http.Handler{"cdn.example.org": cdn, "media.example.net": media})
		if _, class, _ := readEdges(t, c, cdnURL, cdnHeaders, "s=1"); class != "" {
			t.Fatal(class)
		}
		if h := cdn.requests()[0]; h.Get("Cookie") != "s=1" {
			t.Fatalf("no cookie on the locator's own host: %v", h)
		}
		reqs := media.requests()
		if len(reqs) != 2 {
			t.Fatalf("media.example.net got %d requests, want 2", len(reqs))
		}
		for _, h := range reqs {
			if h.Get("Cookie") != "" || h.Get("Referer") != "https://video.example.org/" || h.Get("User-Agent") != platforms.HonestUA {
				t.Fatalf("hop onto media.example.net: %v", h)
			}
		}
	})
	t.Run("its host in another case", func(t *testing.T) {
		h := &recorder{h: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v.mp4" {
				redirect("https://CDN.EXAMPLE.ORG/v2.mp4")(w, r)
				return
			}
			file(b, `"5f3a"`, time.Time{})(w, r)
		})}
		c, _ := edgeClientFor(t, map[string]http.Handler{"cdn.example.org": h, "CDN.EXAMPLE.ORG": h})
		if _, class, _ := readEdges(t, c, cdnURL, cdnHeaders, "s=1"); class != "" {
			t.Fatal(class)
		}
		reqs := h.requests()
		if len(reqs) != 3 {
			t.Fatalf("%d requests, want 3", len(reqs))
		}
		for _, r := range reqs {
			if r.Get("Cookie") != "s=1" {
				t.Fatalf("cookie dropped: %v", r)
			}
		}
	})
	t.Run("over http without a cookie", func(t *testing.T) {
		c, _ := edgeClientFor(t, map[string]http.Handler{"cdn.example.org": file(b, `"5f3a"`, time.Time{})})
		if _, class, _ := readEdges(t, c, "http://cdn.example.org/v.mp4", cdnHeaders, ""); class != "" {
			t.Fatal(class)
		}
	})
	// Ruling R2: a cookie never goes over http. The hop it would go on is
	// refused before it is dialed.
	for _, r := range []struct {
		name, start string
		h           http.Handler
	}{
		{"a locator over http", "http://cdn.example.org/v.mp4", file(b, `"5f3a"`, time.Time{})},
		{"a redirect onto http of its host", cdnURL, redirect("http://cdn.example.org/v2.mp4")},
	} {
		t.Run(r.name, func(t *testing.T) {
			c, dialed := edgeClientFor(t, map[string]http.Handler{"cdn.example.org": r.h})
			if _, class, _ := readEdges(t, c, r.start, cdnHeaders, "s=1"); class != classNetwork || slices.Contains(dialed(), "cdn.example.org:80") {
				t.Fatalf("class %q, dialed %v; want network, cdn.example.org:80 not dialed", class, dialed())
			}
		})
	}
}

// TestEdgesDefaultDialerRefuses: the client of the process (no dial given)
// judges the address it connects to.
func TestEdgesDefaultDialerRefuses(t *testing.T) {
	c := newEdgeClient(nil)
	t.Cleanup(c.http.CloseIdleConnections)
	if _, class, _ := readEdges(t, c, "http://127.0.0.1/v.mp4", nil, ""); class != classLocal {
		t.Fatalf("class %q, want local", class)
	}
}
