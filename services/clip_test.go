package services

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/webtor-io/link-resolver/platforms"
	lrp "github.com/webtor-io/link-resolver/proto"
	"github.com/webtor-io/torrent-store/links"
)

func TestClipKey(t *testing.T) {
	e := engineEntry{ID: "42", DisplayID: "d9", ChannelID: "c1", UploaderID: "u7"}
	for _, r := range []struct {
		tmpl string
		e    engineEntry
		key  string
		ok   bool
	}{
		{"{id}", engineEntry{ID: "abc123"}, "abc123", true},
		{"{channel_id}/{id}", e, "c1/42", true},
		{"{display_id}", e, "d9", true},
		{"{uploader_id}-{id}", e, "u7-42", true},
		{"{channel_id}/{id}", engineEntry{ID: "42"}, "", false},
	} {
		if key, ok := clipKey(r.tmpl, r.e); key != r.key || ok != r.ok {
			t.Errorf("%s: %q %v, want %q %v", r.tmpl, key, ok, r.key, r.ok)
		}
	}
}

func TestClipItems(t *testing.T) {
	for _, r := range []struct {
		keys  []string
		items []int
	}{
		{[]string{"a", "b", "c"}, []int{0, 0, 0}},
		{[]string{"a", "b", "a"}, []int{0, 0, 2}},
		{[]string{"x", "x"}, []int{0, 1}},
	} {
		if items := clipItems(r.keys); !slices.Equal(items, r.items) {
			t.Errorf("%q: %v, want %v", r.keys, items, r.items)
		}
	}
}

func TestClipName(t *testing.T) {
	for _, r := range []struct{ title, ext, name string }{
		{"Launch", "mp4", "Launch.mp4"},
		{"Watch https://example.org/x now", "mp4", "Watch now.mp4"},
		{"line one\nline two", "webm", "line one line two.webm"},
		{"AC/DC 1\\2", "mp4", "AC DC 1 2.mp4"},
		{"..hidden", "mp4", "hidden.mp4"},
		{"a\u202Eexe", "mp4", "aexe.mp4"},
		{"one\u2028two\u200B", "mp4", "one two.mp4"},
		{"", "mov", "video.mov"},
		{"HTTPS://example.org/only", "mp4", "video.mp4"},
		{strings.Repeat("界", 100), "mp4", strings.Repeat("界", 83) + ".mp4"},
	} {
		if name := clipName(r.title, r.ext); name != r.name {
			t.Errorf("%q: %q, want %q", r.title, name, r.name)
		}
	}
	if n := utf8.RuneCountInString(candidateTitle(strings.Repeat("я", 100))); n != 80 {
		t.Errorf("candidate title of %d runes", n)
	}
	if c := candidateTitle("Watch https://example.org/x now"); c != "Watch now" {
		t.Errorf("candidate title %q", c)
	}
}

func TestClipDesc(t *testing.T) {
	for _, r := range []struct{ in, out string }{
		{"a\x00b", "ab"},
		{"\xff", "\uFFFD"},
		{strings.Repeat("я", 400), strings.Repeat("я", 300)},
		{"", ""},
		// Ruling S1: what the store's desc refuses is dropped, a line or
		// paragraph separator becomes a space, '\n' stays.
		{"a\u202Eb\u200Bc\u2028d\u2029e\tf\r\ng", "abc d ef\ng"},
	} {
		if d := clipDesc(r.in); d != r.out {
			t.Errorf("%q: %q, want %q", r.in, d, r.out)
		}
	}
}

func TestClipPageOffRule(t *testing.T) { // Review Focus 3
	rule := platforms.Rule{Name: "example", Hosts: []string{"example.org"}}
	const norm = "https://example.org/p/abc123?s=1"
	for _, r := range []struct{ webpage, request, page string }{
		{"https://VIDEO.example.org/p/abc123#t=1", norm, "https://video.example.org/p/abc123"},
		{"https://cdn.example.net/v/1", norm, norm},
		{"http://video.example.org/p/abc123", norm, norm},
		{"", norm, norm},
		{"", "http://example.org/p/abc123?s=1", "https://example.org/p/abc123?s=1"},
	} {
		if p := clipPage(rule, r.webpage, r.request); p != r.page {
			t.Errorf("%q, %q: %q, want %q", r.webpage, r.request, p, r.page)
		}
	}
}

func TestRewritePage(t *testing.T) {
	rule := platforms.Rule{Rewrite: []platforms.Rewrite{
		{Path: "^/m/([^/]+/[0-9]+)/?$", To: "/$1"},
		{Path: "^/m/", To: "/other/"},
		{Path: "^/x$", To: "//evil.example/y"},
		{Path: "^/d/(.+)$", To: "/x/../$1"},
	}}
	for addr, want := range map[string]string{
		"https://example.org/m/chan/12":      "https://example.org/chan/12",
		"https://example.org/m/chan/12/?t=1": "https://example.org/chan/12?t=1",
		"https://example.org/m/chan":         "https://example.org/other/chan", // the first that matches
		"https://example.org/chan/12":        "https://example.org/chan/12",
		"https://example.org/p?s=/m/chan/12": "https://example.org/p?s=/m/chan/12", // the path only
		"https://example.org":                "https://example.org",
		"https://example.org/x":              "https://example.org//evil.example/y", // the host stays
		"https://example.org/d/chan/12":      "https://example.org/chan/12",         // in normal form again
	} {
		if got := rewritePage(rule, addr); got != want {
			t.Errorf("%q: %q, want %q", addr, got, want)
		}
	}
	if got := rewritePage(platforms.Rule{}, "https://example.org/m/chan/12"); got != "https://example.org/m/chan/12" {
		t.Errorf("no rewrite: %q", got)
	}
}

const fpABC = "53dff1494e925cbbd0fde98aa217f8f217611de69253f53d6fc9a488e25a765a"

// clipDescriptor is the descriptor rest-api writes of c (contract §2.8).
func clipDescriptor(t *testing.T, id string, c *lrp.Clip) string {
	t.Helper()
	d := &links.Descriptor{V: 1, K: links.KindClip, SK: links.ClipKey(c.GetPlat(), c.GetKey(), int(c.GetItem())),
		Plat: c.GetPlat(), Key: c.GetKey(), Item: int(c.GetItem()), Page: c.GetPage(), Fmt: c.GetFmt(),
		Size: c.GetSize(), Type: c.GetType(), Name: c.GetName(), Desc: c.GetDesc(), ETag: c.GetEtag(), MTime: c.GetMtime(), FP: c.GetFp()}
	if err := links.Verify(id, d); err != nil {
		t.Fatal(err)
	}
	b, err := links.Encode(d)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestBuildClipVectors(t *testing.T) { // contract §2.4
	thirty := int64(30)
	for _, r := range []struct {
		name, page, key string
		e               engineEntry
		item            int
		ed              edges
		id, canon       string
	}{
		{"A", "https://video.example.org/p/abc123", "abc123",
			engineEntry{Title: "Launch", FormatID: "http-720p", Ext: "mp4", Protocol: "https"}, 0,
			edges{Size: 12582912, ETag: `"5f3a"`, FP: fpABC, NoStore: true, MaxAge: &thirty},
			"a71016d62482a5939f139a2e6119b74b34ee2998",
			`{"v":1,"k":"clip","sk":"8807970d6046f5f17e315c31eb29343685980bb2","plat":"example","key":"abc123","page":"https://video.example.org/p/abc123","fmt":"http-720p","size":12582912,"type":"video/mp4","name":"Launch.mp4","etag":"\"5f3a\"","fp":"53dff1494e925cbbd0fde98aa217f8f217611de69253f53d6fc9a488e25a765a"}`},
		{"B", "https://example.net/c1/42", "c1/42",
			engineEntry{Title: "c1/42", Desc: "a post", FormatID: "hd", Ext: "mp4", Protocol: "https"}, 2,
			edges{Size: 734003, MTime: "Tue, 03 Nov 2026 10:00:00 GMT", FP: fpABC},
			"a71016d6248214a26415ee5f83954927482b2d92",
			`{"v":1,"k":"clip","sk":"d1ae0d4a65da7773fd800cb220678c55093d333d","plat":"example","key":"c1/42","item":2,"page":"https://example.net/c1/42","fmt":"hd","size":734003,"type":"video/mp4","name":"c1 42.mp4","desc":"a post","mtime":"Tue, 03 Nov 2026 10:00:00 GMT","fp":"53dff1494e925cbbd0fde98aa217f8f217611de69253f53d6fc9a488e25a765a"}`},
	} {
		c, id, class := buildClip("example", r.page, r.e, r.key, r.item, r.ed)
		if class != "" || id != r.id {
			t.Fatalf("%s: class %q, id %s; want %s", r.name, class, id, r.id)
		}
		if got := clipDescriptor(t, id, c); got != r.canon {
			t.Errorf("%s: descriptor\n%s\nwant\n%s", r.name, got, r.canon)
		}
		if c.GetNostore() != r.ed.NoStore || (c.Maxage == nil) != (r.ed.MaxAge == nil) || c.Maxage != nil && *c.Maxage != *r.ed.MaxAge {
			t.Errorf("%s: nostore %v, maxage %v", r.name, c.GetNostore(), c.Maxage)
		}
	}

	good := engineEntry{Title: "Launch", FormatID: "hd", Ext: "mp4", Protocol: "https"}
	ed := edges{Size: 100, ETag: `"5f3a"`, FP: fpABC}
	with := func(f func(*engineEntry)) engineEntry { e := good; f(&e); return e }
	for _, r := range []struct {
		name  string
		e     engineEntry
		key   string
		item  int
		ed    edges
		class string
	}{
		{"good", good, "abc123", 0, ed, ""},
		{"merged format", with(func(e *engineEntry) { e.FormatID = "137+140" }), "abc123", 0, ed, classNoFormat},
		{"no format id", with(func(e *engineEntry) { e.FormatID = "" }), "abc123", 0, ed, classNoFormat},
		{"mkv", with(func(e *engineEntry) { e.Ext = "mkv" }), "abc123", 0, ed, classNoFormat},
		{"m3u8", with(func(e *engineEntry) { e.Protocol = "m3u8_native" }), "abc123", 0, ed, classNoFormat},
		{"key with a space", good, "a b", 0, ed, classBroken},
		{"item 20", good, "abc123", 20, ed, classBroken},
		{"no validator", good, "abc123", 0, edges{Size: 100, FP: fpABC}, classBroken},
	} {
		c, id, class := buildClip("example", "https://video.example.org/p/abc123", r.e, r.key, r.item, r.ed)
		if class != r.class || (class == "") != (c != nil && id != "") {
			t.Errorf("%s: class %q, clip %v, id %q; want %q", r.name, class, c, id, r.class)
		}
	}
}

func TestClipTextOddities(t *testing.T) { // Review Focus 4, ruling S1
	ed := edges{Size: 100, ETag: `"5f3a"`, FP: fpABC}
	for _, r := range []struct{ record, name, desc string }{
		{`{"title":"\u202Eabc\u0000 https://example.org/x \ud800","description":"\u0000x\ud800\n"}`, "abc \uFFFD.mp4", "x\uFFFD\n"},
		{`{"title":"https://example.org/only","description":"a\u202Eb\u200Bc\u2028d"}`, "video.mp4", "abc d"},
	} {
		var e engineEntry
		if err := json.Unmarshal([]byte(r.record), &e); err != nil {
			t.Fatal(err)
		}
		e.FormatID, e.Ext, e.Protocol = "hd", "mp4", "https"
		c, _, class := buildClip("example", "https://video.example.org/p/abc123", e, "abc123", 0, ed)
		if class != "" || c.GetName() != r.name || c.GetDesc() != r.desc {
			t.Errorf("%s: class %q, name %q, desc %q; want %q, %q", r.record, class, c.GetName(), c.GetDesc(), r.name, r.desc)
		}
	}
}

func TestLocatorHeaders(t *testing.T) {
	h := locatorHeaders(map[string]string{"user-agent": "u", "Referer": "r", "X-A": "1", "Cookie": "c", "Origin": "o\r\nX: y"})
	if want := map[string]string{"User-Agent": "u", "Referer": "r"}; !maps.Equal(h, want) {
		t.Errorf("%v, want %v", h, want)
	}
	for in, out := range map[string]string{"a=1\r\nX: y": "", "a=1\x00": "", "a=1; b=2": "a=1; b=2"} {
		if c := cleanCookie(in); c != out {
			t.Errorf("%q: %q, want %q", in, c, out)
		}
	}
}
