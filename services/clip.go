package services

import (
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/webtor-io/link-resolver/platforms"
	lrp "github.com/webtor-io/link-resolver/proto"
	"github.com/webtor-io/torrent-store/links"
)

// fmtRe is a clip's format_id as links.Verify takes it: "+", a format merged
// from separate tracks, is refused.
var fmtRe = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,64}$`)

// clipTypes are the media types of the engine's ext a clip may have.
var clipTypes = map[string]string{"mp4": "video/mp4", "m4v": "video/x-m4v", "mov": "video/quicktime", "webm": "video/webm"}

// allowedHeaders are the only headers of a format a locator passes on.
var allowedHeaders = []string{"User-Agent", "Referer", "Origin", "Accept", "Accept-Language", "Sec-Fetch-Mode"}

const (
	maxClipName  = 255
	maxClipDesc  = 300
	maxCandidate = 80
)

var urlRe = regexp.MustCompile(`(?i)https?://\S+`)

// Copied from magnet2torrent bfc07d4 server/probe_media.go:194-209.

// cleanName is name as one segment of UTF-8 without the characters
// links.Verify of the store refuses: control, format (bidi overrides among
// them) and line or paragraph separators; no spaces at the ends or dots in
// front. "" when nothing is left.
func cleanName(name string) string {
	name = strings.ToValidUTF8(name, "\uFFFD")
	name = name[strings.LastIndexAny(name, `/\`)+1:]
	name = strings.Map(func(r rune) rune {
		if unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp) {
			return -1
		}
		return r
	}, name)
	name = strings.TrimLeftFunc(name, func(r rune) bool { return r == '.' || unicode.IsSpace(r) })
	return strings.TrimRightFunc(name, unicode.IsSpace)
}

// cleanTitle is a title without its URLs, as one line of single spaces (a
// line or paragraph separator is a space to strings.Fields), cleanName'd;
// "video" when nothing is left.
func cleanTitle(title string) string {
	title = strings.NewReplacer("/", " ", `\`, " ").Replace(urlRe.ReplaceAllString(title, ""))
	if t := cleanName(strings.Join(strings.Fields(title), " ")); t != "" {
		return t
	}
	return "video"
}

// clipName is the file name of a clip of that title: at most maxClipName
// bytes, ending "."+ext.
func clipName(title, ext string) string {
	base := cleanTitle(title)
	for len(base)+1+len(ext) > maxClipName {
		_, n := utf8.DecodeLastRuneInString(base)
		base = base[:len(base)-n]
	}
	return base + "." + ext
}

// candidateTitle is the title of an entry of a set, at most maxCandidate runes.
func candidateTitle(title string) string {
	return truncRunes(cleanTitle(title), maxCandidate)
}

// clipDesc is the start of a description as the store keeps it: valid
// UTF-8, at most maxClipDesc runes, nothing hidden but '\n' (ruling S1): a
// line or paragraph separator becomes a space, other control and format
// characters are dropped.
func clipDesc(d string) string {
	d = strings.Map(func(r rune) rune {
		switch {
		case r == '\n':
			return r
		case unicode.In(r, unicode.Zl, unicode.Zp):
			return ' '
		case unicode.IsControl(r), unicode.Is(unicode.Cf, r):
			return -1
		}
		return r
	}, strings.ToValidUTF8(d, "\uFFFD"))
	return truncRunes(d, maxClipDesc)
}

func truncRunes(s string, n int) string {
	for i := range s {
		if n == 0 {
			return s[:i]
		}
		n--
	}
	return s
}

// clipKey fills the rule's key template with the entry's fields; false when
// a field it names is empty.
func clipKey(template string, e engineEntry) (string, bool) {
	fields := []string{"{id}", e.ID, "{display_id}", e.DisplayID, "{channel_id}", e.ChannelID, "{uploader_id}", e.UploaderID}
	for i := 0; i < len(fields); i += 2 {
		if fields[i+1] == "" && strings.Contains(template, fields[i]) {
			return "", false
		}
	}
	return strings.NewReplacer(fields...).Replace(template), true
}

// clipItems are the items of a set's entries by their keys: 0, or the
// entry's position when another entry has its key.
func clipItems(keys []string) []int {
	n := map[string]int{}
	for _, k := range keys {
		n[k]++
	}
	items := make([]int, len(keys))
	for i, k := range keys {
		if n[k] > 1 {
			items[i] = i
		}
	}
	return items
}

// secretPage reports whether addr, an address in normal form, is a secret
// page of rule: its path and query match a pattern of rule.Secret (ruling
// S3). What does not parse or compile counts as secret.
func secretPage(rule platforms.Rule, addr string) bool {
	u, err := url.Parse(addr)
	if err != nil {
		return true
	}
	pathQuery := strings.TrimPrefix(addr, u.Scheme+"://"+u.Host)
	for _, re := range rule.Secret {
		if m, err := regexp.MatchString(re, pathQuery); m || err != nil {
			return true
		}
	}
	return false
}

// rewritePage is addr, an address in normal form, with its path rewritten by
// the first rewrite of rule whose pattern matches it, in normal form again;
// addr when none matches or the result is no address. Only the path changes:
// a replacement starts with "/", so the host stays.
func rewritePage(rule platforms.Rule, addr string) string {
	u, err := url.Parse(addr)
	if err != nil {
		return addr
	}
	base := u.Scheme + "://" + u.Host
	path, query, hasQuery := strings.Cut(strings.TrimPrefix(addr, base), "?")
	for _, w := range rule.Rewrite {
		re, err := regexp.Compile(w.Path)
		if err != nil || !re.MatchString(path) {
			continue
		}
		out := base + re.ReplaceAllString(path, w.To)
		if hasQuery {
			out += "?" + query
		}
		if p, err := links.Normalize(out); err == nil {
			return p
		}
		return addr
	}
	return addr
}

// clipPage is the entry's page when it is an https address on a host of the
// rule and not a secret page of it; else the request's, over https, as
// links.Verify asks of a clip's page (Review Focus 3: an embedded clip of
// another site, or http).
func clipPage(rule platforms.Rule, webpageURL, requestNorm string) string {
	if p, err := links.Normalize(webpageURL); err == nil && strings.HasPrefix(p, "https://") && !secretPage(rule, p) {
		if u, err := url.Parse(p); err == nil && rule.Covers(u.Hostname()) {
			return p
		}
	}
	if rest, ok := strings.CutPrefix(requestNorm, "http://"); ok {
		requestNorm = "https://" + rest
	}
	p, _ := links.Normalize(requestNorm)
	return p
}

// formatClass is no_format when the entry's format is not one file over
// https of a clip type.
func formatClass(e engineEntry) string {
	if e.Protocol != "https" || !fmtRe.MatchString(e.FormatID) || clipTypes[e.Ext] == "" {
		return classNoFormat
	}
	return ""
}

// locatorHeaders are the allowed headers of a format, canonical keys, those
// with a value that would split a header dropped.
func locatorHeaders(h map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range h {
		k = http.CanonicalHeaderKey(k)
		if slices.Contains(allowedHeaders, k) && !strings.ContainsAny(v, "\r\n\x00") {
			out[k] = v
		}
	}
	return out
}

// cleanCookie is "" for a Cookie value that would split a header.
func cleanCookie(c string) string {
	if strings.ContainsAny(c, "\r\n\x00") {
		return ""
	}
	return c
}

// buildClip is the clip of entry e under platform plat, checked by
// links.Verify as the store will check its descriptor: a clip the store would
// refuse is broken here and never leaves. id is its link ID.
func buildClip(plat, page string, e engineEntry, key string, item int, ed edges) (c *lrp.Clip, id string, class string) {
	if class := formatClass(e); class != "" {
		return nil, "", class
	}
	typ := clipTypes[e.Ext]
	// No CC: Verify asks only MaxAge >= 0 of it, and cacheControl gives no
	// negative one.
	d := &links.Descriptor{V: 1, K: links.KindClip, SK: links.ClipKey(plat, key, item),
		Plat: plat, Key: key, Item: item, Page: page, Fmt: e.FormatID,
		Size: ed.Size, Type: typ, Name: clipName(e.Title, links.Ext(typ)), Desc: clipDesc(e.Desc),
		ETag: ed.ETag, MTime: ed.MTime, FP: ed.FP}
	id = d.ID()
	if links.Verify(id, d) != nil {
		return nil, "", classBroken
	}
	return &lrp.Clip{Plat: plat, Key: key, Item: int32(item), Page: page, Fmt: d.Fmt, Size: d.Size,
		Type: typ, Name: d.Name, Desc: d.Desc, Etag: d.ETag, Mtime: d.MTime, Fp: d.FP,
		Nostore: ed.NoStore, Maxage: ed.MaxAge}, id, ""
}
