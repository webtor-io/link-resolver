package services

import (
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pkg/errors"
)

// runProxy is the HTTP proxy of one engine run. The engine has no address
// filter of its own, so every connection it makes goes through here and is
// dialled by dial: https as a CONNECT tunnel, http as an absolute-form
// request. A refused address answers 403 and marks the run with Refused.
// The proxy logs nothing: the addresses it sees come from the request.
type runProxy struct {
	ln      net.Listener
	srv     *http.Server
	tr      *http.Transport
	rp      *httputil.ReverseProxy
	dial    dialFunc
	refused atomic.Bool

	mu     sync.Mutex
	closed bool
	conns  map[net.Conn]struct{} // tunnel ends: the server forgets a hijacked connection
}

func newRunProxy(dial dialFunc) (*runProxy, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, errors.Wrap(err, "failed to listen for the engine proxy")
	}
	quiet := log.New(io.Discard, "", 0)
	p := &runProxy{ln: ln, dial: dial, conns: map[net.Conn]struct{}{}}
	// No keep-alive: a connection pooled after Close would outlive the run.
	p.tr = &http.Transport{Proxy: nil, DialContext: dial, ResponseHeaderTimeout: 10 * time.Second, DisableKeepAlives: true}
	p.rp = &httputil.ReverseProxy{
		// Rewrite starts with the forwarding headers stripped and adds none.
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL = pr.In.URL
			pr.Out.Host = ""
		},
		Transport:    p.tr,
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) { p.fail(w, err) },
		ErrorLog:     quiet,
	}
	p.srv = &http.Server{Handler: p, ErrorLog: quiet}
	go func() { _ = p.srv.Serve(ln) }()
	return p, nil
}

// URL is the proxy address to hand to the engine.
func (p *runProxy) URL() string {
	return "http://" + p.ln.Addr().String()
}

// Refused reports whether the filter refused an address during the run.
func (p *runProxy) Refused() bool {
	return p.refused.Load()
}

// Close closes the listener and every connection the proxy holds.
func (p *runProxy) Close() error {
	p.mu.Lock()
	p.closed = true
	for c := range p.conns {
		_ = c.Close()
	}
	p.mu.Unlock()
	err := p.srv.Close()
	_ = p.ln.Close() // Serve may not have taken it yet
	p.tr.CloseIdleConnections()
	return err
}

func (p *runProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodConnect && r.URL.Host != "":
		p.connect(w, r)
	case !r.URL.IsAbs():
		w.WriteHeader(http.StatusBadRequest)
	case r.URL.Scheme != "http" || r.URL.User != nil:
		p.refuse(w)
	default:
		p.rp.ServeHTTP(w, r)
	}
}

func (p *runProxy) connect(w http.ResponseWriter, r *http.Request) {
	up, err := p.dial(r.Context(), "tcp", r.URL.Host)
	if err != nil {
		p.fail(w, err)
		return
	}
	conn, brw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		_ = up.Close()
		return
	}
	if !p.track(conn, up) {
		return
	}
	defer p.untrack(conn, up)
	if _, err := io.WriteString(conn, "HTTP/1.1 200 Connection established\r\n\r\n"); err != nil {
		return
	}
	go func() {
		_, _ = io.Copy(up, brw.Reader) // the reader may hold bytes sent past the request
		_ = up.Close()
		_ = conn.Close()
	}()
	_, _ = io.Copy(conn, up)
}

// track holds the tunnel ends for Close; after Close it closes them instead.
func (p *runProxy) track(cs ...net.Conn) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range cs {
		if p.closed {
			_ = c.Close()
		} else {
			p.conns[c] = struct{}{}
		}
	}
	return !p.closed
}

func (p *runProxy) untrack(cs ...net.Conn) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range cs {
		_ = c.Close()
		delete(p.conns, c)
	}
}

func (p *runProxy) fail(w http.ResponseWriter, err error) {
	if errors.Is(err, errResolverAddress) {
		p.refuse(w)
		return
	}
	w.WriteHeader(http.StatusBadGateway)
}

func (p *runProxy) refuse(w http.ResponseWriter) {
	p.refused.Store(true)
	w.WriteHeader(http.StatusForbidden)
}
