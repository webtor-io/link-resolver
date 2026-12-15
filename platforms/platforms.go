// Package platforms reads the clip platform list, the file named by
// LINK_PLATFORMS_FILE (key platforms.json of ConfigMap links), which the
// resolver and rest-api share. The list is private: the platforms live in the
// deployment values, not in the code, and no host or extractor of the list is
// logged.
//
// The file is {"platforms":[rule, ...]}, a rule is
//
//	{"name":"example","hosts":["example.org"],"extractors":["examplevideo"],
//	 "key":"{id}","ua":"honest","secret":["^/c/"],"doors":[],"enabled":true,
//	 "rewrite":[{"path":"^/m/(.+)$","to":"/$1"}],"gone":[">Not found<"]}
//
// Its fields:
//
//   - name: a links platform name (links.ValidPlat), unique in the file; it is
//     part of every clip ID made under the rule, so a rename gives new IDs;
//   - hosts: lower-case host names without scheme, port or trailing dot, each
//     covering itself and its subdomains;
//   - extractors: engine extractor names, ^[a-z0-9][a-z0-9.:_-]*$, never
//     generic, default, all or end;
//   - key: the clip key template, {id}, {display_id}, {channel_id} and
//     {uploader_id} with printable ASCII but space and braces between, at
//     least one placeholder;
//   - ua: "" or "honest" (HonestUA), or "default" (the engine's own);
//   - secret: RE2 patterns on path?query of the post address that mark it
//     signed;
//   - rewrite: optional; the first whose RE2 pattern path matches the path
//     of the post address replaces it with to ($1 for a group), which starts
//     with "/", before the engine reads the address: another form of the
//     post's address read as the plain one;
//   - gone: optional, non-empty strings; the post's own page (read from the
//     host and path of the address, after redirects) holding one says the
//     post is not there, and a call with no clip, unsupported or broken is
//     unavailable; every other class stands;
//   - doors: the claims domains the rule serves, all when empty;
//   - enabled: a rule without true is off.
//
// A rule that breaks any of these is skipped, said so with its number and the
// field, not the value. Unknown fields are ignored: a field a newer resolver
// reads must not break an older reader.
package platforms

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"
	"github.com/webtor-io/torrent-store/links"
)

// Reload is how often a File reads its file again.
const Reload = 30 * time.Second

// HonestUA is the User-Agent of a rule with ua "" or "honest".
const HonestUA = "Webtor/1 (+https://webtor.io)"

// Rule is one platform of the list.
type Rule struct {
	Name       string    `json:"name"`
	Hosts      []string  `json:"hosts"`
	Extractors []string  `json:"extractors"`
	Key        string    `json:"key"`
	UA         string    `json:"ua"`
	Secret     []string  `json:"secret"`
	Doors      []string  `json:"doors"`
	Enabled    bool      `json:"enabled"`
	Rewrite    []Rewrite `json:"rewrite"`
	Gone       []string  `json:"gone"`
}

// Rewrite is one path rewrite of a rule: RE2 Path, replacement To.
type Rewrite struct {
	Path string `json:"path"`
	To   string `json:"to"`
}

// File is the platform list file, read again every Reload, so an edit
// applies without a restart.
type File struct {
	path string
	now  func() time.Time

	mu      sync.Mutex
	loaded  bool
	at      time.Time
	rules   []Rule // the enabled rules in file order, replaced, never changed
	missing bool   // the last read found no file
	read    bool   // text holds the file as last parsed
	text    string // to parse and log only when the file changed
}

// NewFile reads path lazily; "" is nil, which has no platform. now nil is
// time.Now.
func NewFile(path string, now func() time.Time) *File {
	if path == "" {
		return nil
	}
	if now == nil {
		now = time.Now
	}
	return &File{path: path, now: now}
}

// Path is the file read.
func (f *File) Path() string {
	if f == nil {
		return ""
	}
	return f.path
}

// Match is the enabled rule whose hosts cover host. The nearest listed host
// wins; of two rules listing it, the first in the file.
func (f *File) Match(host string) (Rule, bool) {
	rules := f.enabled()
	for host = hostKey(host); host != ""; _, host, _ = strings.Cut(host, ".") {
		for _, r := range rules {
			if slices.Contains(r.Hosts, host) {
				return r, true
			}
		}
	}
	return Rule{}, false
}

// Rule is the enabled rule of that name.
func (f *File) Rule(name string) (Rule, bool) {
	for _, r := range f.enabled() {
		if r.Name == name {
			return r, true
		}
	}
	return Rule{}, false
}

// Enabled is a copy of the enabled rules in file order.
func (f *File) Enabled() []Rule { return slices.Clone(f.enabled()) }

// Covers reports whether host is one of r.Hosts or their subdomain: a
// subdomain is one more label, not any longer string.
func (r Rule) Covers(host string) bool {
	for host = hostKey(host); host != ""; _, host, _ = strings.Cut(host, ".") {
		if slices.Contains(r.Hosts, host) {
			return true
		}
	}
	return false
}

func hostKey(host string) string { return strings.TrimSuffix(strings.ToLower(host), ".") }

func (f *File) enabled() []Rule {
	if f == nil {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if now := f.now(); !f.loaded || now.Sub(f.at) >= Reload {
		f.loaded, f.at = true, now
		f.load()
	}
	return f.rules
}

// load reads the file. A missing file is an empty list: a key removed from
// the ConfigMap turns clips off. A read error or a file that does not parse
// into {"platforms":[...]} keeps the list read before, and says so on every
// read; `null`, `{}` and `{"platforms":null}` parse, and are an empty list.
// Info lines come only on a change: the file goes missing or reads other than
// before.
func (f *File) load() {
	b, err := os.ReadFile(f.path)
	if errors.Is(err, fs.ErrNotExist) {
		if !f.missing {
			logLoad(0, 0)
		}
		f.missing, f.read, f.rules = true, false, nil
		return
	}
	if err != nil {
		log.WithError(err).Warn("failed to read link platforms, keeping the list read before")
		return
	}
	f.missing = false
	if f.read && string(b) == f.text {
		return
	}
	var top struct {
		Platforms []json.RawMessage `json:"platforms"`
	}
	if json.Unmarshal(b, &top) != nil { // the error would quote the file
		log.Warn("failed to parse link platforms, keeping the list read before")
		return
	}
	f.read, f.text = true, string(b)
	var rules []Rule
	names := map[string]bool{}
	skipped := 0
	for i, raw := range top.Platforms {
		var r Rule
		field := "json"
		if json.Unmarshal(raw, &r) == nil {
			field = invalid(r, names)
		}
		if field != "" {
			skipped++
			log.WithField("rule", i).WithField("field", field).Warn("link platforms: rule skipped")
			continue
		}
		names[r.Name] = true
		if r.Enabled {
			rules = append(rules, r)
		}
	}
	f.rules = rules
	logLoad(len(rules), skipped)
}

func logLoad(enabled, skipped int) {
	if enabled == 0 {
		log.WithField("skipped", skipped).Info("clips: off, the platform list is empty")
		return
	}
	log.WithField("enabled", enabled).WithField("skipped", skipped).Info("link platforms loaded")
}

var (
	extractorRe = regexp.MustCompile(`^[a-z0-9][a-z0-9.:_-]*$`)
	// printable ASCII but space and braces, around placeholders, one at least
	keyRe = regexp.MustCompile(`^[!-z|~]*(?:\{(?:id|display_id|channel_id|uploader_id)\}[!-z|~]*)+$`)
)

// invalid is the first field of r that breaks its rule, "" if none; names
// are the names taken by the rules before.
func invalid(r Rule, names map[string]bool) string {
	switch {
	case !links.ValidPlat(r.Name) || names[r.Name]:
		return "name"
	case len(r.Hosts) == 0 || slices.ContainsFunc(r.Hosts, badHost):
		return "hosts"
	case len(r.Extractors) == 0 || slices.ContainsFunc(r.Extractors, badExtractor):
		return "extractors"
	case !keyRe.MatchString(r.Key):
		return "key"
	case r.UA != "" && r.UA != "honest" && r.UA != "default":
		return "ua"
	case slices.ContainsFunc(r.Secret, func(s string) bool { _, err := regexp.Compile(s); return err != nil }):
		return "secret"
	case slices.ContainsFunc(r.Rewrite, func(w Rewrite) bool {
		_, err := regexp.Compile(w.Path)
		return err != nil || w.Path == "" || !strings.HasPrefix(w.To, "/")
	}):
		return "rewrite"
	case slices.Contains(r.Gone, ""):
		return "gone"
	}
	return ""
}

func badHost(h string) bool {
	return h == "" || h != strings.ToLower(h) || strings.ContainsAny(h, "/:@ ") || strings.HasSuffix(h, ".")
}

// badExtractor: the name must start with a letter or digit, since a leading
// "-" excludes in the engine's list; all and default name many extractors,
// generic and end take any address.
func badExtractor(e string) bool {
	switch e {
	case "generic", "default", "all", "end":
		return true
	}
	return !extractorRe.MatchString(e)
}
