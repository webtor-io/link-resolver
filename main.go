package main

import (
	"os"

	log "github.com/sirupsen/logrus"
	"github.com/urfave/cli"
	s "github.com/webtor-io/link-resolver/services"
)

func main() {
	app := cli.NewApp()
	app.Name = "link-resolver"
	app.Usage = "Resolves clips of platform posts for link resources"
	app.Version = "0.0.1"
	log.SetFormatter(&log.TextFormatter{
		FullTimestamp: true,
	})
	configure(app)
	app.Commands = []cli.Command{s.SmokeCommand()}
	err := app.Run(os.Args)
	if err != nil {
		log.WithError(err).Fatal("Failed to serve application")
	}
}
