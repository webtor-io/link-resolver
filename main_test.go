package main

import (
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
