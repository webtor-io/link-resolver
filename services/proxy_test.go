package services

import (
	"bufio"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func startProxy(t *testing.T, dial dialFunc) *runProxy {
	t.Helper()
	p, err := newRunProxy(dial)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close() })
	return p
}

func proxyClient(t *testing.T, p *runProxy, tlsConf *tls.Config) *http.Client {
	t.Helper()
	u, err := url.Parse(p.URL())
	if err != nil {
		t.Fatal(err)
	}
	tr := &http.Transport{Proxy: http.ProxyURL(u), TLSClientConfig: tlsConf}
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr, Timeout: 5 * time.Second}
}

// rawRequest writes one request with the given request line straight to the
// proxy's port and returns the status code and the reader of the connection.
func rawRequest(t *testing.T, p *runProxy, line string) (int, net.Conn, *bufio.Reader) {
	t.Helper()
	c, err := net.Dial("tcp", strings.TrimPrefix(p.URL(), "http://"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	if err := c.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(c, line+"\r\nHost: files.example.org\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(c)
	res, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("%s: %v", line, err)
	}
	return res.StatusCode, c, br
}

// countingServer answers with h and counts the requests it gets.
func countingServer(t *testing.T, h http.HandlerFunc) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		h(w, r)
	}))
	t.Cleanup(s.Close)
	return s, &hits
}

func TestProxyConnect(t *testing.T) {
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	// The tunnel closed by Close below ends a handshake the upstream logs.
	upstream.Config.ErrorLog = log.New(io.Discard, "", 0)
	upstream.StartTLS()
	t.Cleanup(upstream.Close)
	dial, _ := routedDial(map[string]string{"cdn.example.org:443": upstream.Listener.Addr().String()})
	p := startProxy(t, dial)

	pool := x509.NewCertPool()
	pool.AddCert(upstream.Certificate())
	// The httptest certificate has the IP SAN 127.0.0.1; verification stays on.
	c := proxyClient(t, p, &tls.Config{RootCAs: pool, ServerName: "127.0.0.1"})
	res, err := c.Get("https://cdn.example.org/x")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if res.StatusCode != http.StatusOK || string(body) != "ok" {
		t.Fatalf("got %d %q, want 200 \"ok\"", res.StatusCode, body)
	}
	if p.Refused() {
		t.Error("Refused() after a routed CONNECT")
	}

	// An open tunnel ends with Close.
	code, conn, br := rawRequest(t, p, "CONNECT cdn.example.org:443 HTTP/1.1")
	if code != http.StatusOK {
		t.Fatalf("CONNECT: %d, want 200", code)
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	_, err = br.ReadByte()
	var ne net.Error
	if err == nil || errors.As(err, &ne) && ne.Timeout() {
		t.Fatalf("tunnel read after Close: %v, want the tunnel closed", err)
	}
}

func TestProxyAbsoluteForm(t *testing.T) {
	var uri, host string
	var header http.Header
	var connClose bool
	upstream, _ := countingServer(t, func(w http.ResponseWriter, r *http.Request) {
		uri, host, header, connClose = r.RequestURI, r.Host, r.Header.Clone(), r.Close
	})
	dial, _ := routedDial(map[string]string{"files.example.org:80": upstream.Listener.Addr().String()})
	p := startProxy(t, dial)

	req, err := http.NewRequest(http.MethodGet, "http://files.example.org/a?b=1", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Proxy-Connection", "keep-alive")
	req.Header.Set("X-Forwarded-For", "192.0.2.7")
	req.Header.Set("Forwarded", "for=192.0.2.7")
	res, err := proxyClient(t, p, nil).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status %d, want 200", res.StatusCode)
	}
	if uri != "/a?b=1" || host != "files.example.org" {
		t.Errorf("upstream saw %q on host %q, want \"/a?b=1\" on \"files.example.org\"", uri, host)
	}
	for _, h := range []string{"Proxy-Connection", "X-Forwarded-For", "Forwarded"} {
		if v, ok := header[h]; ok {
			t.Errorf("upstream got %s: %q", h, v)
		}
	}
	// A connection kept for reuse could outlive Close.
	if !connClose {
		t.Error("upstream connection kept alive")
	}
	if p.Refused() {
		t.Error("Refused() after a routed request")
	}
}

// closedPort is a loopback address nothing listens on.
func closedPort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

func TestProxyRefuses(t *testing.T) {
	upstream, hits := countingServer(t, func(w http.ResponseWriter, r *http.Request) {})
	down := closedPort(t)
	routes := map[string]string{"files.example.org:80": upstream.Listener.Addr().String(),
		"down.example.org:443": down, "down.example.org:80": down}
	for _, c := range []struct {
		line    string
		want    int
		refused bool
	}{
		// A did:web document on 10.0.0.1 takes the same path once DNS has answered.
		{"CONNECT 10.0.0.1:443 HTTP/1.1", http.StatusForbidden, true},
		{"CONNECT localhost:443 HTTP/1.1", http.StatusForbidden, true}, // a name resolved, then refused
		{"CONNECT [::1]:443 HTTP/1.1", http.StatusForbidden, true},
		{"CONNECT 192.0.2.1:8443 HTTP/1.1", http.StatusForbidden, true}, // port
		{"GET http://169.254.169.254/latest/meta-data/ HTTP/1.1", http.StatusForbidden, true},
		// Go's client never puts userinfo in a proxy request line, urllib does.
		{"GET http://u:p@files.example.org/ HTTP/1.1", http.StatusForbidden, true},
		{"GET http://192.0.2.1:8080/ HTTP/1.1", http.StatusForbidden, true},
		{"GET ftp://files.example.org/ HTTP/1.1", http.StatusForbidden, true},
		{"GET /relative HTTP/1.1", http.StatusBadRequest, false},
		{"CONNECT /relative HTTP/1.1", http.StatusBadRequest, false},
		// A host that is down is the network's failure, not our filter's: a
		// refusal here would turn every outage into local.
		{"CONNECT down.example.org:443 HTTP/1.1", http.StatusBadGateway, false},
		{"GET http://down.example.org/x HTTP/1.1", http.StatusBadGateway, false},
	} {
		dial, _ := routedDial(routes)
		p := startProxy(t, dial)
		code, _, _ := rawRequest(t, p, c.line)
		if code != c.want || p.Refused() != c.refused {
			t.Errorf("%s: %d, Refused() %v; want %d, %v", c.line, code, p.Refused(), c.want, c.refused)
		}
	}
	if n := hits.Load(); n != 0 {
		t.Errorf("upstream hit %d times, want 0", n)
	}
}

func TestProxyRedirectToMetadata(t *testing.T) {
	upstream, hits := countingServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
	})
	dial, _ := routedDial(map[string]string{"files.example.org:80": upstream.Listener.Addr().String()})
	p := startProxy(t, dial)
	res, err := proxyClient(t, p, nil).Get("http://files.example.org/")
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusForbidden || !p.Refused() {
		t.Errorf("status %d, Refused() %v; want 403, true", res.StatusCode, p.Refused())
	}
	if n := hits.Load(); n != 1 {
		t.Errorf("upstream hit %d times, want 1", n)
	}
}

func TestProxyRunsAreSeparate(t *testing.T) {
	first := startProxy(t, filteredDial)
	second := startProxy(t, filteredDial)
	if code, _, _ := rawRequest(t, first, "CONNECT 10.0.0.1:443 HTTP/1.1"); code != http.StatusForbidden || !first.Refused() {
		t.Fatalf("first: %d, Refused() %v; want 403, true", code, first.Refused())
	}
	if second.Refused() {
		t.Error("second.Refused() after a refusal on the first proxy")
	}
}
