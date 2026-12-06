package main

import (
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/urfave/cli"
)

// The ports the chart and the Service expect, as main parses them.
func TestAppFlags(t *testing.T) {
	app := cli.NewApp()
	configure(app)
	var c *cli.Context
	app.Action = func(ctx *cli.Context) error { c = ctx; return nil }
	if err := app.Run([]string{"link-resolver"}); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]int{"port": 50051, "probe-port": 8081, "pprof-port": 8082, "prom-port": 8083} {
		if got := c.Int(name); got != want {
			t.Errorf("%s: %d, want %d", name, got, want)
		}
	}
}

// TestImagePins: the Go build stage names a version, not latest, and
// Dependabot moves the python base by digest only (ruling R27).
func TestImagePins(t *testing.T) {
	read := func(p string) string {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	if !regexp.MustCompile(`(?m)^FROM golang:[0-9]+\.[0-9]+\S* AS build$`).MatchString(read("Dockerfile")) {
		t.Error("the Go build stage names no version")
	}
	if !strings.Contains(read(".github/dependabot.yml"), `      - dependency-name: python
        update-types: ["version-update:semver-major", "version-update:semver-minor"]`) {
		t.Error("Dependabot may move the python base to another version")
	}
}
