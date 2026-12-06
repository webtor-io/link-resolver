package services

import (
	"context"
	"net"
	"slices"
	"sync"
)

// routedDial dials an address listed in routes at the test server it names
// and every other address through filteredDial, the real filter; dialed gets
// every address asked for.
func routedDial(routes map[string]string) (dial dialFunc, dialed func() []string) {
	var (
		mu    sync.Mutex
		addrs []string
	)
	dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
		mu.Lock()
		addrs = append(addrs, addr)
		mu.Unlock()
		if to, ok := routes[addr]; ok {
			return (&net.Dialer{}).DialContext(ctx, network, to)
		}
		return filteredDial(ctx, network, addr)
	}
	dialed = func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(addrs)
	}
	return dial, dialed
}
