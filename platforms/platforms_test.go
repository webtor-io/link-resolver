package platforms

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

const ruleA = `{"name":"example","hosts":["example.org"],"extractors":["examplevideo"],"key":"{id}","ua":"honest","secret":["^/c/"],"doors":[],"enabled":true}`
const ruleB = `{"name":"other","hosts":["video.example.org","example.net"],"extractors":["othervideo"],"key":"{channel_id}/{id}","enabled":true}`

func list(rules ...string) string { return `{"platforms":[` + strings.Join(rules, ",") + `]}` }

func write(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

// open writes text to a fresh file and gives a File on it whose clock stands
// still until the test moves *clock.
func open(t *testing.T, text string) (f *File, path string, clock *time.Time) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "platforms.json")
	write(t, path, text)
	c := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	return NewFile(path, func() time.Time { return c }), path, &c
}

// with is ruleA with key set to v.
func with(t *testing.T, key string, v any) string {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(ruleA), &m); err != nil {
		t.Fatal(err)
	}
	m[key] = v
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func lines(hook *logtest.Hook) []string {
	var got []string
	for _, e := range hook.AllEntries() {
		s, _ := e.String()
		got = append(got, s)
	}
	return got
}

func TestMatch(t *testing.T) {
	third := `{"name":"third","hosts":["example.net"],"extractors":["chanvideo"],"key":"{id}","enabled":true}`
	f, _, _ := open(t, list(ruleA, ruleB, third))
	for host, want := range map[string]string{
		"example.org":             "example",
		"a.b.example.org":         "example",
		"EXAMPLE.ORG.":            "example",
		"video.example.org":       "other",
		"x.video.example.org":     "other",
		"example.net":             "other", // also third's: the first rule in the file wins
		"notexample.org":          "",
		"example.org.example.lan": "",
		"":                        "",
		"192.0.2.1":               "",
	} {
		r, ok := f.Match(host)
		if ok != (want != "") || r.Name != want {
			t.Errorf("Match(%q) = %q, %v, want %q", host, r.Name, ok, want)
		}
	}
	r := Rule{Hosts: []string{"example.org"}}
	if !r.Covers("a.example.org") || r.Covers("badexample.org") {
		t.Errorf("Covers: a.example.org %v, badexample.org %v", r.Covers("a.example.org"), r.Covers("badexample.org"))
	}
}

func TestRuleAndEnabled(t *testing.T) {
	dark := `{"name":"dark","hosts":["thp.test"],"extractors":["darkvideo"],"key":"{id}"}`
	f, _, _ := open(t, list(ruleA, ruleB, dark))
	if _, ok := f.Match("thp.test"); ok {
		t.Error("a rule without enabled matches")
	}
	if _, ok := f.Rule("dark"); ok {
		t.Error("a rule without enabled is found by name")
	}
	if r, ok := f.Rule("example"); !ok || r.UA != "honest" {
		t.Errorf(`Rule("example") = %+v, %v`, r, ok)
	}
	if r, ok := f.Rule("other"); !ok || r.UA != "" {
		t.Errorf(`Rule("other") = %+v, %v`, r, ok)
	}
	var names []string
	for _, r := range f.Enabled() {
		names = append(names, r.Name)
	}
	if !slices.Equal(names, []string{"example", "other"}) {
		t.Errorf("Enabled() names %q", names)
	}
	e := f.Enabled()
	e[0].Name = "x"
	if f.Enabled()[0].Name != "example" {
		t.Error("Enabled() hands out the File's own slice")
	}
}

func TestRuleValidation(t *testing.T) {
	hook := logtest.NewGlobal()
	defer hook.Reset()
	for _, c := range []struct {
		key   string
		value any
		field string
	}{
		{"name", "Bad_Name", "name"},
		{"name", "", "name"},
		{"name", strings.Repeat("a", 33), "name"},
		{"hosts", []string{}, "hosts"},
		{"hosts", []string{"Example.org"}, "hosts"},
		{"hosts", []string{"example.org:443"}, "hosts"},
		{"hosts", []string{"https://example.org"}, "hosts"},
		{"hosts", []string{"example.org."}, "hosts"},
		{"hosts", []string{""}, "hosts"},
		{"hosts", []string{"user@example.org"}, "hosts"},
		{"hosts", []string{"example .org"}, "hosts"},
		{"extractors", []string{}, "extractors"},
		{"extractors", []string{"generic"}, "extractors"},
		{"extractors", []string{"default"}, "extractors"},
		{"extractors", []string{"all"}, "extractors"},
		{"extractors", []string{"end"}, "extractors"},
		{"extractors", []string{"-examplevideo"}, "extractors"},
		{"extractors", []string{"example.*"}, "extractors"},
		{"extractors", []string{"Examplevideo"}, "extractors"},
		{"key", "", "key"},
		{"key", "abc", "key"},
		{"key", "{id} x", "key"},
		{"key", "{title}", "key"},
		{"key", "{id", "key"},
		{"ua", "browser", "ua"},
		{"secret", []string{"("}, "secret"},
		{"rewrite", []Rewrite{{Path: "(", To: "/$1"}}, "rewrite"},
		{"rewrite", []Rewrite{{Path: "", To: "/"}}, "rewrite"},
		{"rewrite", []Rewrite{{Path: "^/m/(.+)$", To: "$1"}}, "rewrite"},
		{"rewrite", []Rewrite{{Path: "^/m/(.+)$", To: "/$1"}, {Path: "^/t/", To: ""}}, "rewrite"},
		{"rewrite", "^/m/", "json"},
		{"gone", []string{"Not found", ""}, "gone"},
		{"gone", "Not found", "json"},
		{"hosts", "example.org", "json"},
	} {
		name := c.key + "=" + mustJSON(t, c.value)
		f, _, _ := open(t, list(with(t, c.key, c.value)))
		hook.Reset()
		if _, ok := f.Match("example.org"); ok {
			t.Errorf("%s: the rule is not skipped", name)
		}
		var warned bool
		for _, e := range hook.AllEntries() {
			if e.Level == log.WarnLevel && e.Message == "link platforms: rule skipped" &&
				e.Data["rule"] == 0 && e.Data["field"] == c.field {
				warned = true
			}
		}
		if !warned {
			t.Errorf("%s: no warning for rule 0, field %s in %q", name, c.field, lines(hook))
		}
		bad, _ := c.value.(string)
		if v, ok := c.value.([]string); ok && len(v) > 0 {
			bad = v[0]
		}
		for _, l := range lines(hook) {
			if bad != "" && strings.Contains(l, bad) {
				t.Errorf("%s: logged %q", name, l)
			}
		}
	}

	f, _, _ := open(t, list(ruleA, `{"name":"example","hosts":["example.net"],"extractors":["examplevideo"],"key":"{id}","enabled":true}`))
	hook.Reset()
	if _, ok := f.Match("example.org"); !ok {
		t.Error("the first rule of a name is skipped")
	}
	if _, ok := f.Match("example.net"); ok {
		t.Error("the second rule of a name is taken")
	}
	if e := hook.AllEntries(); len(e) != 2 || e[0].Data["rule"] != 1 || e[0].Data["field"] != "name" {
		t.Errorf("lines %q, want a warning for rule 1, field name, then a load", lines(hook))
	}

	f, _, _ = open(t, list(with(t, "build", true)))
	if _, ok := f.Match("example.org"); !ok {
		t.Error("an unknown field skips the rule")
	}

	f, _, _ = open(t, list(`{"name":"example","hosts":["example.org"],"extractors":["examplevideo"],"key":"{id}","enabled":true,`+
		`"rewrite":[{"path":"^/m/(.+)$","to":"/$1"}],"gone":["Not found"]}`))
	if r, ok := f.Match("example.org"); !ok || !slices.Equal(r.Rewrite, []Rewrite{{Path: "^/m/(.+)$", To: "/$1"}}) ||
		!slices.Equal(r.Gone, []string{"Not found"}) {
		t.Errorf("a rule with rewrite and gone: %+v, %v", r, ok)
	}

	// Ruling R8: an extractor name may hold a dot.
	f, _, _ = open(t, list(with(t, "extractors", []string{"vm.examplevideo"})))
	hook.Reset()
	if _, ok := f.Match("example.org"); !ok {
		t.Errorf("a dotted extractor skips the rule: %q", lines(hook))
	}
	for _, e := range hook.AllEntries() {
		if e.Level == log.WarnLevel {
			t.Errorf("a dotted extractor warns: %q", lines(hook))
		}
	}
}

func mustJSON(t *testing.T, v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Contract §8 item 7: a missing file is an empty list, a broken one keeps the
// list read before.
func TestReload(t *testing.T) {
	f, path, clock := open(t, list(ruleA))
	match := func(step string, want bool) {
		t.Helper()
		if _, ok := f.Match("example.org"); ok != want {
			t.Fatalf("%s: Match = %v, want %v", step, ok, want)
		}
	}
	hook := logtest.NewGlobal()
	defer hook.Reset()
	warned := func(step, msg string) {
		t.Helper()
		if e := hook.LastEntry(); e == nil || e.Level != log.WarnLevel || e.Message != msg {
			t.Fatalf("%s: last line %q, want warning %q", step, lines(hook), msg)
		}
		hook.Reset()
	}

	match("1", true)
	write(t, path, list())
	match("2: re-read before Reload", true)
	*clock = clock.Add(Reload)
	match("2", false)

	write(t, path, list(ruleA))
	*clock = clock.Add(Reload)
	match("3", true)

	hook.Reset()
	write(t, path, "{")
	*clock = clock.Add(Reload)
	match("4: a broken file", true)
	warned("4", "failed to parse link platforms, keeping the list read before")
	*clock = clock.Add(Reload)
	match("4: still broken", true)
	warned("4: still broken", "failed to parse link platforms, keeping the list read before")

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatal(err)
	}
	*clock = clock.Add(Reload)
	match("5: a read error", true)
	warned("5", "failed to read link platforms, keeping the list read before")

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	*clock = clock.Add(Reload)
	match("6: a missing file", false)
}

// An info line comes only when the file changes or goes missing; no line
// names a host or an extractor of the list.
func TestLoadLogs(t *testing.T) {
	f, path, clock := open(t, list(ruleA))
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	hook := logtest.NewGlobal()
	defer hook.Reset()
	var all []string
	step := func(name string, want ...string) []*log.Entry {
		t.Helper()
		hook.Reset()
		f.Enabled()
		*clock = clock.Add(Reload)
		e := hook.AllEntries()
		all = append(all, lines(hook)...)
		var got []string
		for _, x := range e {
			got = append(got, x.Message)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("%s: lines %q, want %q", name, got, want)
		}
		return e
	}
	const loaded, off = "link platforms loaded", "clips: off, the platform list is empty"

	step("missing at start", off)
	step("still missing")
	write(t, path, list(ruleA))
	if e := step("back", loaded); e[0].Level != log.InfoLevel || e[0].Data["enabled"] != 1 || e[0].Data["skipped"] != 0 {
		t.Fatalf("back: %s %v", e[0].Level, e[0].Data)
	}
	step("unchanged")
	write(t, path, list(ruleA, with(t, "name", "Bad_Name")))
	if e := step("one skipped", "link platforms: rule skipped", loaded); e[1].Data["enabled"] != 1 || e[1].Data["skipped"] != 1 {
		t.Fatalf("one skipped: %v", e[1].Data)
	}
	write(t, path, list())
	if e := step("empty", off); e[0].Level != log.InfoLevel || e[0].Data["skipped"] != 0 {
		t.Fatalf("empty: %s %v", e[0].Level, e[0].Data)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	step("gone", off)
	step("still gone")

	for _, l := range all {
		if strings.Contains(l, "example.org") || strings.Contains(l, "examplevideo") {
			t.Errorf("logged %q", l)
		}
	}
}

func TestNilFile(t *testing.T) {
	f := NewFile("", nil)
	if f != nil {
		t.Fatal("no path, yet a File")
	}
	if _, ok := f.Match("example.org"); ok {
		t.Error("nil matches")
	}
	if _, ok := f.Rule("example"); ok {
		t.Error("nil has a rule")
	}
	if f.Enabled() != nil || f.Path() != "" {
		t.Error("nil has rules or a path")
	}
}
