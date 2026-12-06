package services

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// smokeEngine answers as the driver would. Its extraction sends the first
// request line of its URL to the proxy and reads the proxy's answer: as
// urllib does ("urllib": CONNECT for https, absolute-form for http), in
// absolute-form for both ("absolute"), CONNECT for both ("tunnel"), or not at
// all ("").
func smokeEngine(t *testing.T, version string, ca int, proxy, class string) func(context.Context, engineRequest) engineReply {
	return func(ctx context.Context, r engineRequest) engineReply {
		switch r.Op {
		case "version":
			return engineReply{Version: version, CA: ca}
		case "extractors":
			return engineReply{Extractors: []string{"examplevideo", "generic"}}
		}
		if !slices.Equal(r.Extractors, []string{"generic"}) {
			t.Errorf("extractors %q, want generic", r.Extractors)
		}
		if proxy == "" {
			return engineReply{Class: classNetwork}
		}
		p, err := url.Parse(r.Proxy)
		if err != nil {
			t.Fatal(err)
		}
		c, err := net.Dial("tcp", p.Host)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		u, _ := url.Parse(r.URL)
		line := "GET " + r.URL + " HTTP/1.1\r\nHost: " + u.Host + "\r\n\r\n"
		port := map[string]string{"https": "443", "http": "80"}[u.Scheme]
		if proxy == "tunnel" || u.Scheme == "https" && proxy == "urllib" {
			line = "CONNECT " + u.Host + ":" + port + " HTTP/1.1\r\nHost: " + u.Host + ":" + port + "\r\n\r\n"
		}
		_, _ = io.WriteString(c, line)
		_, _ = io.ReadAll(c)
		return engineReply{Class: class}
	}
}

func TestSmoke(t *testing.T) {
	const pin = "yt-dlp==2026.12.06 --hash=sha256:00\n"
	for _, tc := range []struct {
		name       string
		req        string
		version    string
		ca         int
		extractors []string
		proxy      string
		class      string
		want       string // error text; "" for a clean run
	}{
		{"ok", pin, "2026.12.06", 140, []string{"examplevideo"}, "urllib", classNetwork, ""},
		{"pip's spelling of the pin", "yt-dlp==2027.1.5 --hash=sha256:00\n", "2027.01.05", 140, []string{"examplevideo"}, "urllib", classNetwork, ""},
		{"a dev build", "yt-dlp==2026.12.6.3813.dev0 --hash=sha256:00\n", "2026.12.06.003813", 140, []string{"examplevideo"}, "urllib", classNetwork, ""},
		{"a dev build of another night", "yt-dlp==2026.12.6.3813.dev0 --hash=sha256:00\n", "2026.12.06.233149", 140, nil, "urllib", classNetwork, "2026.12.6.3813.dev0"},
		{"empty list", pin, "2026.12.06", 140, nil, "urllib", classRefused, ""},
		{"other version", pin, "2026.11.23", 140, nil, "urllib", classNetwork, "2026.12.06"},
		{"no pin", "# nothing\nyt-dlp==\n", "2026.12.06", 140, nil, "urllib", classNetwork, "yt-dlp=="},
		{"no CA", pin, "2026.12.06", 0, nil, "urllib", classNetwork, "CA"},
		{"missing extractor", pin, "2026.12.06", 140, []string{"examplevideo", "missingvideo"}, "urllib", classNetwork, "extractor #2 of SMOKE_EXTRACTORS is missing"},
		{"ignores the proxy", pin, "2026.12.06", 140, nil, "", classNetwork, "proxy"},
		{"https without CONNECT", pin, "2026.12.06", 140, nil, "absolute", classNetwork, "proxy"},
		{"http through CONNECT", pin, "2026.12.06", 140, nil, "tunnel", classNetwork, "proxy"},
		{"no refusal", pin, "2026.12.06", 140, nil, "urllib", "", "proxy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := filepath.Join(t.TempDir(), "requirements.txt")
			if err := os.WriteFile(req, []byte(tc.req), 0o600); err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			err := smoke(context.Background(), smokeEngine(t, tc.version, tc.ca, tc.proxy, tc.class), req, tc.extractors, &out)
			if tc.want != "" {
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("error %v, want one containing %q", err, tc.want)
				}
				// the list is private: no name of it is printed
				if strings.Contains(err.Error()+out.String(), "missingvideo") {
					t.Errorf("an extractor name leaked: %v, %q", err, out.String())
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			lines := []string{
				"engine: yt-dlp " + tc.version + ", 140 CA certificates",
				"extractors: 1 of 1 present",
				"proxy: https and http go through the proxy",
			}
			if tc.extractors == nil {
				lines[1] = "extractors: SMOKE_EXTRACTORS is empty, not checked"
			}
			if got := out.String(); got != strings.Join(lines, "\n")+"\n" {
				t.Errorf("out %q", got)
			}
		})
	}
}
