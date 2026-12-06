package services

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/webtor-io/link-resolver/platforms"
	"github.com/webtor-io/torrent-store/links"
)

// A clip's fp, size and validators are read by the resolver itself: the
// first and the last links.Edge bytes of the format's file, from its locator
// with the locator's headers and cookie, through the address filter.

// edgeTimeout is the ceiling of one read of both edges, redirects included.
const edgeTimeout = 10 * time.Second

const edgeMaxRedirects = 5

// The longest ETag and Last-Modified a descriptor keeps.
const (
	maxEdgeETag  = 256
	maxEdgeMtime = 64
)

// edges is what the ends of a file give its descriptor.
type edges struct {
	Size        int64
	ETag, MTime string // a strong ETag, Last-Modified; "" when absent or not kept
	FP          string
	NoStore     bool
	MaxAge      *int64
}

type edgeClient struct {
	http    *http.Client
	timeout time.Duration
}

// newEdgeClient dials through dial, nil being filteredDial. Redirects are
// followed by hand, so each one is judged.
func newEdgeClient(dial dialFunc) *edgeClient {
	if dial == nil {
		dial = filteredDial
	}
	return &edgeClient{
		http: &http.Client{
			Transport: &http.Transport{
				Proxy:              nil, // a proxy would dial the address instead of the filter
				DialContext:        dial,
				DisableCompression: true, // a range is of the file, not of its gzip
				IdleConnTimeout:    30 * time.Second,
			},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		timeout: edgeTimeout,
	}
}

// edgePart is one range of a file.
type edgePart struct {
	body        []byte
	total       int64
	etag, mtime string
	header      http.Header
}

// read answers the edges of the file at rawURL, or a class with the status
// that caused it. headers go on every request, a User-Agent of HonestUA when
// they have none; cookie only on a hop onto rawURL's host, and only over
// https (ruling R2). No address is logged or returned.
func (c *edgeClient) read(ctx context.Context, rawURL string, headers map[string]string, cookie string) (e edges, class string, status int) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	u, err := url.Parse(rawURL)
	if err != nil {
		return e, classNetwork, 0
	}
	h := http.Header{}
	for k, v := range headers {
		h.Set(k, v)
	}
	if h.Get("User-Agent") == "" {
		h.Set("User-Agent", platforms.HonestUA)
	}
	host := u.Hostname()
	// Copied from magnet2torrent bfc07d4 server/probe_media.go:318-341, the
	// tail read from where the redirects of the head led.
	head, u, class, status := c.part(ctx, u, h, host, cookie, 0, links.Edge-1)
	if class != "" {
		return e, class, status
	}
	if head.etag == "" && head.mtime == "" {
		return e, classNoRange, status
	}
	var tail []byte
	if head.total > links.Edge {
		t, _, class, status := c.part(ctx, u, h, host, cookie, max(links.Edge, head.total-links.Edge), head.total-1)
		if class != "" {
			return e, class, status
		}
		if t.total != head.total || t.etag != head.etag || t.mtime != head.mtime {
			return e, classNoRange, status
		}
		tail = t.body
	}
	fp, err := links.ContentFP(head.total, head.body, tail)
	if err != nil {
		return e, classNoRange, status
	}
	nostore, maxage := cacheControl(strings.Join(head.header.Values("Cache-Control"), ","))
	return edges{Size: head.total, ETag: head.etag, MTime: head.mtime, FP: fp, NoStore: nostore, MaxAge: maxage}, "", status
}

// part fetches bytes start to end of the file at u, following up to
// edgeMaxRedirects redirects, each through the filter; final is where they
// led. A class comes instead of a part.
func (c *edgeClient) part(ctx context.Context, u *url.URL, h http.Header, cookieHost, cookie string, start, end int64) (p edgePart, final *url.URL, class string, status int) {
	for redirects := 0; ; redirects++ {
		if u.Scheme != "http" && u.Scheme != "https" || u.User != nil {
			return p, nil, classLocal, 0
		}
		hh := h.Clone()
		hh.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
		if cookie != "" && strings.EqualFold(u.Hostname(), cookieHost) {
			if u.Scheme != "https" {
				return p, nil, classNetwork, 0 // ruling R2: never a cookie over http
			}
			hh.Set("Cookie", cookie)
		}
		// http.Client refuses a Location that does not parse: network below.
		resp, err := c.http.Do((&http.Request{Method: http.MethodGet, URL: u, Header: hh}).WithContext(ctx))
		if err != nil {
			return p, nil, edgeErrorClass(ctx, err), 0
		}
		loc := resp.Header.Get("Location")
		switch resp.StatusCode {
		case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		default:
			loc = ""
		}
		if loc == "" {
			p, class, status = readPart(ctx, resp, start, end)
			resp.Body.Close()
			return p, u, class, status
		}
		resp.Body.Close()
		if redirects == edgeMaxRedirects {
			return p, nil, classNetwork, resp.StatusCode
		}
		if u, err = u.Parse(loc); err != nil {
			return p, nil, classNetwork, resp.StatusCode
		}
	}
}

// readPart judges a response to a request of bytes start to end: its
// status, then whether it is exactly that range of a known total.
// Copied from magnet2torrent bfc07d4 server/probe_media.go:287-311, with the
// status classes of this resolver.
func readPart(ctx context.Context, resp *http.Response, start, end int64) (p edgePart, class string, status int) {
	switch s := resp.StatusCode; {
	case s == http.StatusNotFound, s == http.StatusGone:
		return p, classUnavailable, s
	case s == http.StatusTooManyRequests:
		return p, classRateLimited, s
	case s == http.StatusUnauthorized, s == http.StatusForbidden:
		return p, classRefused, s
	case s >= 500:
		return p, classNetwork, s
	case s != http.StatusPartialContent:
		return p, classNoRange, s
	}
	a, b, total, ok := parseContentRange(resp.Header.Get("Content-Range"))
	if !ok || a != start || b != min(end, total-1) {
		return p, classNoRange, resp.StatusCode
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, b-a+2))
	if err != nil {
		return p, edgeErrorClass(ctx, err), 0
	}
	if int64(len(body)) != b-a+1 {
		return p, classNoRange, resp.StatusCode
	}
	// A weak ETag validates nothing byte for byte; a header that is not UTF-8
	// is no proto string; a long one or a Last-Modified that is no date would
	// take the descriptor over the 8 KiB the store keeps.
	p = edgePart{body: body, total: total, etag: resp.Header.Get("ETag"), mtime: resp.Header.Get("Last-Modified"), header: resp.Header}
	if strings.HasPrefix(p.etag, "W/") || !utf8.ValidString(p.etag) || len(p.etag) > maxEdgeETag {
		p.etag = ""
	}
	if _, err := http.ParseTime(p.mtime); err != nil || len(p.mtime) > maxEdgeMtime {
		p.mtime = ""
	}
	return p, "", resp.StatusCode
}

// edgeErrorClass classes a failed request; the error itself, which quotes
// the address, goes nowhere.
func edgeErrorClass(ctx context.Context, err error) string {
	var ne net.Error
	switch {
	case errors.Is(err, errResolverAddress):
		return classLocal
	case errors.Is(ctx.Err(), context.DeadlineExceeded), errors.As(err, &ne) && ne.Timeout():
		return classTimeout
	}
	return classNetwork
}

// Copied from magnet2torrent bfc07d4 server/probe_media.go:240-274.

// parseContentRange reads "bytes a-b/n" with 0 <= a <= b < n, nothing else.
func parseContentRange(v string) (start, end, total int64, ok bool) {
	rng, ok1 := strings.CutPrefix(v, "bytes ")
	rng, n, ok2 := strings.Cut(rng, "/")
	a, b, ok3 := strings.Cut(rng, "-")
	start, err1 := strconv.ParseInt(a, 10, 64)
	end, err2 := strconv.ParseInt(b, 10, 64)
	total, err3 := strconv.ParseInt(n, 10, 64)
	ok = ok1 && ok2 && ok3 && err1 == nil && err2 == nil && err3 == nil && 0 <= start && start <= end && end < total
	return
}

// cacheControl reads what the descriptor keeps of Cache-Control: no-store or
// private, and s-maxage, else max-age.
func cacheControl(v string) (nostore bool, maxage *int64) {
	var maxAge, sMaxAge *int64
	for d := range strings.SplitSeq(v, ",") {
		name, val, _ := strings.Cut(d, "=")
		switch name = strings.ToLower(strings.TrimSpace(name)); name {
		case "no-store", "private":
			nostore = true
		case "max-age", "s-maxage":
			n, err := strconv.ParseInt(strings.TrimSpace(val), 10, 64)
			if err != nil || n < 0 {
				continue
			}
			if name == "s-maxage" {
				sMaxAge = &n
			} else {
				maxAge = &n
			}
		}
	}
	return nostore, cmp.Or(sMaxAge, maxAge)
}
