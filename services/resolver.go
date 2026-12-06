package services

import (
	"github.com/urfave/cli"
	lrp "github.com/webtor-io/link-resolver/proto"
)

// Resolver answers Resolve and Locate.
type Resolver struct {
	lrp.UnimplementedLinkResolverServer
}

func NewResolver(c *cli.Context) (*Resolver, error) {
	return &Resolver{}, nil
}
