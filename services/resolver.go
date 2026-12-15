package services

import (
	"context"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/pkg/errors"
	log "github.com/sirupsen/logrus"
	"github.com/urfave/cli"
	"github.com/webtor-io/link-resolver/platforms"
	lrp "github.com/webtor-io/link-resolver/proto"
	"github.com/webtor-io/torrent-store/links"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	PlatformsFileFlag = "link-platforms-file"
	EngineFlag        = "engine"
	SlotsFlag         = "resolver-slots"
)

// engineFlag is the server's and the smoke's.
var engineFlag = cli.StringFlag{
	Name:   EngineFlag,
	Usage:  "engine command, split at spaces",
	Value:  "python3 -I /app/driver.py",
	EnvVar: "RESOLVER_ENGINE",
}

func RegisterResolverFlags(f []cli.Flag) []cli.Flag {
	return append(f,
		cli.StringFlag{
			Name:   PlatformsFileFlag,
			Usage:  "clip platform list, re-read every 30s; clips are off without it",
			EnvVar: "LINK_PLATFORMS_FILE",
		},
		engineFlag,
		cli.IntFlag{
			Name:   SlotsFlag,
			Usage:  "engine runs at once on this pod",
			Value:  defaultSlots,
			EnvVar: "RESOLVER_SLOTS",
		},
	)
}

// pickRe is the position of a candidate of a set.
var pickRe = regexp.MustCompile(`^(0|1?[0-9])$`)

// Resolver answers Resolve and Locate. No address, page, key or locator of a
// call reaches a log line or a status text.
type Resolver struct {
	lrp.UnimplementedLinkResolverServer
	platforms *platforms.File // nil: no platform
	run       func(context.Context, engineRequest) engineReply
	dial      dialFunc
	edges     *edgeClient
	guard     *guard
	now       func() time.Time
	done      chan struct{}
}

func NewResolver(c *cli.Context) (*Resolver, error) {
	slots := c.Int(SlotsFlag)
	if slots < 1 {
		return nil, errors.New("RESOLVER_SLOTS must be at least 1")
	}
	argv := strings.Fields(c.String(EngineFlag))
	if len(argv) == 0 {
		return nil, errors.New("the engine command is empty")
	}
	path := c.String(PlatformsFileFlag)
	if path == "" {
		log.Info("link platforms: off, LINK_PLATFORMS_FILE is not set")
	} else {
		log.Infof("link platforms: %s, re-read every %v", path, platforms.Reload)
	}
	s := newResolver(platforms.NewFile(path, nil), newEngine(argv).run, filteredDial)
	s.guard = newGuard(slots, s.now)
	return s, nil
}

func newResolver(pf *platforms.File, run func(context.Context, engineRequest) engineReply, dial dialFunc) *Resolver {
	s := &Resolver{platforms: pf, run: run, dial: dial, edges: newEdgeClient(dial), now: time.Now, done: make(chan struct{})}
	s.guard = newGuard(defaultSlots, s.now)
	return s
}

// Serve keeps a 0 series of every enabled platform, read again every
// platforms.Reload, until Close. Its first read logs the platform list.
func (s *Resolver) Serve() error {
	t := time.NewTicker(platforms.Reload)
	defer t.Stop()
	for {
		s.syncSeries()
		select {
		case <-t.C:
		case <-s.done:
			return nil
		}
	}
}

func (s *Resolver) Close() { close(s.done) }

// syncSeries inits the series of every enabled rule; a rule seen before
// keeps its counts, since creating a series twice is a no-op.
func (s *Resolver) syncSeries() {
	for _, r := range s.platforms.Enabled() {
		initPlatformSeries(r.Name)
	}
}

// call is what a Resolve or Locate leaves in metrics and in its log line.
type call struct {
	rpc, plat string
	id        string // the clip's link ID
	exc       string // the engine's exception type
	reason    string // why unsupported, a why* word
}

// admit lets the call reach the engine of plat, or turns it away with
// RESOURCE_EXHAUSTED.
func (s *Resolver) admit(plat string) (release func(), err error) {
	release, reason, retry := s.guard.admit(plat)
	if reason != "" {
		rejectedTotal.WithLabelValues(plat, reason).Inc()
		return nil, busyError(reason, retry)
	}
	return release, nil
}

// engineRefusal opens plat's breaker on the platform's own rate limit at
// once, and on its refusals only of refusedPages distinct pages (ruling S5).
// Our filter's refusal is local by now; an edge's 403 or 429 never comes
// here. It runs before the call's slot is released.
//
// A page is the rule and the page's path, without scheme, host and query
// (ruling R21): one post written another way is not another page.
// ponytail: a platform whose post is in the query needs a key of its own.
func (s *Resolver) engineRefusal(plat string, page *url.URL, class string) {
	opened := false
	switch class {
	case classRateLimited:
		opened = s.guard.trip(plat)
	case classRefused:
		opened = s.guard.refused(plat, page.EscapedPath()) // the guard keeps pages per rule
	}
	if opened {
		breakerTrips.WithLabelValues(plat).Inc()
	}
}

// finish counts a call that got a reply and logs it in one line.
func (s *Resolver) finish(c *call, outcome string, start time.Time) {
	d := time.Since(start)
	extractTotal.WithLabelValues(c.plat, c.rpc, outcome).Inc()
	extractSeconds.WithLabelValues(c.plat, c.rpc).Observe(d.Seconds())
	f := log.Fields{"platform": c.plat, "rpc": c.rpc, "outcome": outcome, "ms": d.Milliseconds()}
	if c.id != "" {
		f["id"] = c.id
	}
	if outcome == classBroken && c.exc != "" {
		f["exc"] = c.exc
	}
	// Only of unsupported: local replaces the engine's class, not its reason.
	if outcome == classUnsupported && c.reason != "" {
		f["reason"] = c.reason
	}
	log.WithFields(f).Info("clip call finished")
}

// extract runs the engine on addr under rule, behind a proxy of its own. A
// refusal of our filter during the run answers local whatever the engine
// made of it: the engine sees only the proxy's 403.
func (s *Resolver) extract(ctx context.Context, rule platforms.Rule, addr, fmtID string) engineReply {
	p, err := newRunProxy(s.dial)
	if err != nil {
		return engineReply{Class: classBroken, Exc: "proxy"}
	}
	defer p.Close()
	ua := "honest"
	if rule.UA == "default" {
		ua = "default"
	}
	r := s.run(ctx, engineRequest{URL: addr, Extractors: rule.Extractors, UA: ua, Proxy: p.URL(), Fmt: fmtID, Gone: rule.Gone})
	if r.Class != "" && p.Refused() {
		r.Class, r.Status = classLocal, 0
	}
	return r
}

// Resolve counts and logs each reply; an error (invalid, canceled, turned
// away) is not an extraction.
func (s *Resolver) Resolve(ctx context.Context, r *lrp.ResolveRequest) (*lrp.ResolveReply, error) {
	start := time.Now()
	c := &call{rpc: rpcResolve, plat: platformNone}
	rep, err := s.resolve(ctx, r, c)
	if err == nil {
		outcome := rep.GetRefusal().GetClass()
		switch {
		case rep.GetClip() != nil:
			outcome = outcomeOK
		case rep.GetCandidates() != nil:
			outcome = outcomeCandidates
		}
		s.finish(c, outcome, start)
	}
	return rep, err
}

func (s *Resolver) resolve(ctx context.Context, r *lrp.ResolveRequest, c *call) (*lrp.ResolveReply, error) {
	switch {
	case r.Pick != "" && !pickRe.MatchString(r.Pick):
		return nil, status.Error(codes.InvalidArgument, "pick is not a position 0 to 19")
	case r.Pick != "" && r.Key != "":
		return nil, status.Error(codes.InvalidArgument, "pick and key are exclusive")
	case r.Key != "" && !validItem(r.Item):
		return nil, status.Error(codes.InvalidArgument, "item is not 0 to 19")
	}
	norm, err := links.Normalize(r.Url)
	if errors.Is(err, links.ErrSigned) {
		return resolveRefusal(classSigned, 0), nil
	}
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "url is not an http(s) address with a host")
	}
	u, _ := url.Parse(norm)
	rule, ok := s.platforms.Match(u.Hostname())
	if !ok {
		c.reason = whyNoRule
		return resolveRefusal(classUnsupported, 0), nil
	}
	c.plat = rule.Name
	// The secret patterns hold for the address as pasted and as the engine
	// will read it.
	page := rewritePage(rule, norm)
	if secretPage(rule, norm) || secretPage(rule, page) {
		return resolveRefusal(classSigned, 0), nil
	}
	norm = page
	u, _ = url.Parse(norm)
	release, err := s.admit(rule.Name)
	if err != nil {
		return nil, err
	}
	defer release()

	rep := s.extract(ctx, rule, norm, "")
	if err := ctx.Err(); err != nil {
		return nil, status.FromContextError(err).Err()
	}
	c.exc, c.reason = rep.Exc, rep.Reason
	if rep.Class != "" {
		s.engineRefusal(rule.Name, u, rep.Class)
		return resolveRefusal(rep.Class, rep.Status), nil
	}
	if n := len(rep.Entries); n == 0 || n > links.MaxClipItems {
		c.reason = whySetSize
		return resolveRefusal(classUnsupported, 0), nil
	}
	keys, items, ok := entryKeys(rule.Key, rep.Entries)
	if !ok {
		return resolveRefusal(classBroken, 0), nil
	}

	i := -1
	switch {
	case r.Key != "":
		i = entryOf(keys, items, r.Key, r.Item)
	case r.Pick != "":
		if n, _ := strconv.Atoi(r.Pick); n < len(rep.Entries) {
			i = n
		}
	case len(rep.Entries) == 1:
		i = 0
	default:
		cs := make([]*lrp.ClipCandidate, len(rep.Entries))
		for j, e := range rep.Entries {
			cs[j] = &lrp.ClipCandidate{Title: candidateTitle(e.Title), Duration: int32(e.Duration)}
		}
		return &lrp.ResolveReply{Result: &lrp.ResolveReply_Candidates{Candidates: &lrp.ClipCandidates{Items: cs}}}, nil
	}
	if i < 0 {
		return resolveRefusal(classUnavailable, 0), nil
	}

	e := rep.Entries[i]
	if class := formatClass(e); class != "" {
		return resolveRefusal(class, 0), nil
	}
	ed, class, st := s.edges.read(ctx, e.URL, locatorHeaders(e.Headers), cleanCookie(e.Cookie))
	if err := ctx.Err(); err != nil { // the edges answer a cancel as network
		return nil, status.FromContextError(err).Err()
	}
	if class != "" {
		return resolveRefusal(class, st), nil
	}
	clip, id, class := buildClip(rule.Name, clipPage(rule, e.WebpageURL, norm), e, keys[i], items[i], ed)
	if class != "" {
		return resolveRefusal(class, 0), nil
	}
	c.id = id
	return &lrp.ResolveReply{Result: &lrp.ResolveReply_Clip{Clip: clip}}, nil
}

// Locate counts and logs each reply, as Resolve does.
func (s *Resolver) Locate(ctx context.Context, r *lrp.LocateRequest) (*lrp.LocateReply, error) {
	start := time.Now()
	c := &call{rpc: rpcLocate, plat: platformNone}
	rep, err := s.locate(ctx, r, c)
	if err == nil {
		outcome := rep.GetRefusal().GetClass()
		if rep.GetLocator() != nil {
			outcome = outcomeOK
		}
		s.finish(c, outcome, start)
	}
	return rep, err
}

func (s *Resolver) locate(ctx context.Context, r *lrp.LocateRequest, c *call) (*lrp.LocateReply, error) {
	switch {
	case !links.ValidPlat(r.Plat):
		return nil, status.Error(codes.InvalidArgument, "plat is not a platform name")
	case r.Key == "":
		return nil, status.Error(codes.InvalidArgument, "key is empty")
	case !fmtRe.MatchString(r.Fmt):
		return nil, status.Error(codes.InvalidArgument, "fmt is not a format id")
	case !strings.HasPrefix(r.Page, "https://"):
		return nil, status.Error(codes.InvalidArgument, "page is not an https address")
	case !validItem(r.Item):
		return nil, status.Error(codes.InvalidArgument, "item is not 0 to 19")
	}
	if p, err := links.Normalize(r.Page); err != nil || p != r.Page {
		return nil, status.Error(codes.InvalidArgument, "page is not in normal form")
	}
	u, _ := url.Parse(r.Page)
	rule, ok := s.platforms.Rule(r.Plat)
	if !ok {
		return locateRefusal(classOff, 0), nil
	}
	c.plat = rule.Name
	if !rule.Covers(u.Hostname()) {
		return locateRefusal(classOff, 0), nil
	}
	if secretPage(rule, r.Page) {
		return locateRefusal(classSigned, 0), nil
	}
	release, err := s.admit(rule.Name)
	if err != nil {
		return nil, err
	}
	defer release()

	rep := s.extract(ctx, rule, r.Page, r.Fmt)
	if err := ctx.Err(); err != nil {
		return nil, status.FromContextError(err).Err()
	}
	c.exc, c.reason = rep.Exc, rep.Reason
	if rep.Class != "" {
		s.engineRefusal(rule.Name, u, rep.Class)
		return locateRefusal(rep.Class, rep.Status), nil
	}
	keys, items, ok := entryKeys(rule.Key, rep.Entries)
	if !ok {
		return locateRefusal(classBroken, 0), nil
	}
	i := entryOf(keys, items, r.Key, r.Item)
	if i < 0 {
		return locateRefusal(classUnavailable, 0), nil
	}
	e := rep.Entries[i]
	// The engine falls back to another format of the entry when fmt is gone.
	if e.FormatID != r.Fmt || formatClass(e) != "" {
		return locateRefusal(classNoFormat, 0), nil
	}
	// Ruling S4: link-seeder's dial filter enforces; this is our own check.
	// Only an https locator leaves, so its cookie never goes over http (R2).
	if !publicHTTPS(e.URL) {
		return locateRefusal(classNetwork, 0), nil
	}
	l := &lrp.Locator{Url: e.URL, Headers: locatorHeaders(e.Headers), Cookie: cleanCookie(e.Cookie)}
	// A thumbnail that is not ours to read is dropped, never a refusal.
	if publicHTTPS(e.Thumb) {
		l.Thumb = e.Thumb
	}
	return &lrp.LocateReply{Result: &lrp.LocateReply_Locator{Locator: l}}, nil
}

func validItem(item int32) bool { return 0 <= item && item < links.MaxClipItems }

// numericLabelRe matches a label an IPv4 parser reads as a number.
var numericLabelRe = regexp.MustCompile(`^([0-9]+|0x[0-9a-f]*)$`)

// publicHTTPS reports whether raw is an https address without credentials,
// on port 443, whose host is an IP literal public to the address filter or
// a name. A name that is this host or an IPv4 address in another form is
// refused (ruling R27): localhost, *.localhost, a trailing dot, and a last
// label that is a number (2130706433, 0x7f000001, 127.1).
func publicHTTPS(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Hostname() == "" || (u.Port() != "" && u.Port() != "443") {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if ip, err := netip.ParseAddr(host); err == nil {
		return !isLocalNetworkAddr(ip)
	}
	last := host[strings.LastIndexByte(host, '.')+1:]
	return host != "localhost" && !strings.HasSuffix(host, ".localhost") && last != "" && !numericLabelRe.MatchString(last)
}

// entryKeys are the keys of entries by the rule's key template and their
// items; false when an entry lacks a field the template names.
func entryKeys(template string, entries []engineEntry) (keys []string, items []int, ok bool) {
	keys = make([]string, len(entries))
	for i, e := range entries {
		if keys[i], ok = clipKey(template, e); !ok {
			return nil, nil, false
		}
	}
	return keys, clipItems(keys), true
}

// entryOf is the position of the entry of (key, item), -1 when none.
func entryOf(keys []string, items []int, key string, item int32) int {
	for i := range keys {
		if keys[i] == key && items[i] == int(item) {
			return i
		}
	}
	return -1
}

func resolveRefusal(class string, st int) *lrp.ResolveReply {
	return &lrp.ResolveReply{Result: &lrp.ResolveReply_Refusal{Refusal: &lrp.Refusal{Class: class, Status: int32(st)}}}
}

func locateRefusal(class string, st int) *lrp.LocateReply {
	return &lrp.LocateReply{Result: &lrp.LocateReply_Refusal{Refusal: &lrp.Refusal{Class: class, Status: int32(st)}}}
}
