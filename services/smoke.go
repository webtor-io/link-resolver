package services

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/textproto"
	"os"
	"slices"
	"strings"
	"sync"

	"github.com/pkg/errors"
	"github.com/urfave/cli"
)

const requirementsFlag = "requirements"

// SmokeCommand checks the engine of the image without network: its version
// against the pin, the extractors of SMOKE_EXTRACTORS, and that it reaches
// the network only through the proxy it is given.
func SmokeCommand() cli.Command {
	return cli.Command{
		Name:  "smoke",
		Usage: "checks the engine offline: version, extractors (SMOKE_EXTRACTORS, comma-separated), proxy",
		Flags: []cli.Flag{
			engineFlag,
			cli.StringFlag{
				Name:  requirementsFlag,
				Usage: "the engine's pip requirements, with its yt-dlp==X line",
				Value: "/app/requirements.txt",
			},
		},
		Action: func(c *cli.Context) error {
			argv := strings.Fields(c.String(EngineFlag))
			if len(argv) == 0 {
				return errors.New("the engine command is empty")
			}
			var list []string
			for _, x := range strings.Split(os.Getenv("SMOKE_EXTRACTORS"), ",") {
				if x = strings.TrimSpace(x); x != "" {
					list = append(list, x)
				}
			}
			return smoke(context.Background(), newEngine(argv).run, c.String(requirementsFlag), list, os.Stdout)
		},
	}
}

// smoke writes one line a step to out and stops at the first failure. The
// extractor list is private: a missing name is told by its number.
func smoke(ctx context.Context, run func(context.Context, engineRequest) engineReply, requirements string, extractors []string, out io.Writer) error {
	pin, err := pinnedVersion(requirements)
	if err != nil {
		return err
	}
	v := run(ctx, engineRequest{Op: "version"})
	if !sameVersion(v.Version, pin) {
		return errors.Errorf("engine: yt-dlp %q (class %q, exc %q), the requirements pin %s", v.Version, v.Class, v.Exc, pin)
	}
	if v.CA <= 0 {
		return errors.Errorf("engine: %d CA certificates", v.CA)
	}
	_, _ = fmt.Fprintf(out, "engine: yt-dlp %s, %d CA certificates\n", v.Version, v.CA)

	if len(extractors) == 0 {
		_, _ = fmt.Fprintln(out, "extractors: SMOKE_EXTRACTORS is empty, not checked")
	} else {
		have := run(ctx, engineRequest{Op: "extractors"}).Extractors
		for i, x := range extractors {
			if !slices.Contains(have, x) {
				return errors.Errorf("extractor #%d of SMOKE_EXTRACTORS is missing from the engine", i+1)
			}
		}
		_, _ = fmt.Fprintf(out, "extractors: %d of %d present\n", len(extractors), len(extractors))
	}

	for _, p := range []struct {
		url string
		saw func(line string) bool
	}{
		{"https://example.org/smoke", func(l string) bool { return strings.HasPrefix(l, "CONNECT example.org:443 ") }},
		{"http://example.org/smoke", func(l string) bool { return strings.HasSuffix(l, " http://example.org/smoke HTTP/1.1") }},
	} {
		if err := smokeProxy(ctx, run, p.url, p.saw); err != nil {
			return err
		}
	}
	_, _ = fmt.Fprintln(out, "proxy: https and http go through the proxy")
	return nil
}

// smokeProxy extracts addr behind a stub proxy that records the first line
// of each request and refuses it with 403. The engine must have sent addr
// through the stub and answered with a refusal.
func smokeProxy(ctx context.Context, run func(context.Context, engineRequest) engineReply, addr string, saw func(string) bool) error {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return errors.Wrap(err, "proxy: the stub")
	}
	defer l.Close()
	var (
		mu    sync.Mutex
		lines []string
	)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				r := textproto.NewReader(bufio.NewReader(c))
				line, _ := r.ReadLine()
				_, _ = r.ReadMIMEHeader()
				mu.Lock()
				lines = append(lines, line)
				mu.Unlock()
				_, _ = io.WriteString(c, "HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
			}()
		}
	}()
	reply := run(ctx, engineRequest{URL: addr, Extractors: []string{"generic"}, UA: "honest", Proxy: "http://" + l.Addr().String()})
	mu.Lock()
	through := slices.ContainsFunc(lines, saw)
	mu.Unlock()
	if !through {
		return errors.Errorf("proxy: the engine did not send %s through the proxy", addr)
	}
	if reply.Class == "" {
		return errors.Errorf("proxy: the engine answered %s without a refusal", addr)
	}
	return nil
}

// pinnedVersion is X of the line yt-dlp==X of the requirements file.
func pinnedVersion(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", errors.Wrap(err, "requirements")
	}
	for _, l := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(l), "yt-dlp=="); ok {
			if f := strings.Fields(v); len(f) > 0 {
				return f[0], nil
			}
		}
	}
	return "", errors.Errorf("requirements: no yt-dlp==X line in %s", path)
}

// sameVersion compares the release numbers only, without leading zeros: the
// engine says 2026.12.06 or, built from the nightly branch, 2026.12.06.003813,
// where the package index (and so the update bot and the dev build path) has
// 2026.12.6 or 2026.12.6.3813.dev0.
func sameVersion(engine, pin string) bool {
	release := func(v string) string {
		var r []string
		for _, p := range strings.Split(v, ".") {
			if p == "" || strings.Trim(p, "0123456789") != "" {
				break
			}
			r = append(r, strings.TrimLeft(p, "0"))
		}
		return strings.Join(r, ".")
	}
	return release(engine) == release(pin)
}
