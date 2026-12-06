package main

import (
	log "github.com/sirupsen/logrus"
	"github.com/urfave/cli"
	cs "github.com/webtor-io/common-services"
	s "github.com/webtor-io/link-resolver/services"
)

func configure(app *cli.App) {
	app.Flags = cs.RegisterProbeFlags([]cli.Flag{})
	app.Flags = cs.RegisterPprofFlags(app.Flags)
	app.Flags = cs.RegisterPromFlags(app.Flags)
	app.Flags = s.RegisterGRPCFlags(app.Flags)
	app.Flags = s.RegisterResolverFlags(app.Flags)
	app.Action = run
}

func run(c *cli.Context) error {
	var services []cs.Servable

	// Setting Resolver
	resolver, err := s.NewResolver(c)
	if err != nil {
		return err
	}
	services = append(services, resolver)
	defer resolver.Close()

	// Setting GRPC
	grpc := s.NewGRPC(c, resolver)
	services = append(services, grpc)
	defer grpc.Close()

	// Setting Probe
	probe := cs.NewProbe(c)
	if probe != nil {
		services = append(services, probe)
		defer probe.Close()
	}

	// Setting Prom
	prom := cs.NewProm(c)
	if prom != nil {
		services = append(services, prom)
		defer prom.Close()
	}

	// Setting Pprof
	pprof := cs.NewPprof(c)
	if pprof != nil {
		services = append(services, pprof)
		defer pprof.Close()
	}

	// Setting Serve
	serve := cs.NewServe(services...)

	// And SERVE!
	err = serve.Serve()
	if err != nil {
		log.WithError(err).Error("got server error")
	}
	return err
}
