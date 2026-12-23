package main

import (
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
)

// Tailscale gives every device an address in these ranges.
var tailscaleNetworks = []netip.Prefix{
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("fd7a:115c:a1e0::/48"),
}

// Decides which requests reach the viewer and its API. The default desktop
// needs no login to view, so this runs before anything else.
type viewerAccess struct {
	networks []netip.Prefix // besides this machine
	names    []string       // extra host names, in lower case
	loopback bool           // the service listens on loopback only

	mu     sync.Mutex
	logged map[string]bool
}

// allow lists networks: tailscale, all, or addresses and CIDR ranges. hosts
// lists the extra names that a viewer URL may use.
func newViewerAccess(allow, hosts string, loopback bool) (*viewerAccess, error) {
	a := &viewerAccess{loopback: loopback, logged: make(map[string]bool)}
	for _, item := range splitList(allow) {
		switch item {
		case "tailscale":
			a.networks = append(a.networks, tailscaleNetworks...)
			continue
		case "all":
			a.networks = append(a.networks, netip.MustParsePrefix("0.0.0.0/0"), netip.MustParsePrefix("::/0"))
			continue
		}
		prefix, err := netip.ParsePrefix(item)
		if err != nil {
			address, addressErr := netip.ParseAddr(item)
			if addressErr != nil {
				return nil, fmt.Errorf("--allow %q must be tailscale, all, or a network such as 192.168.1.0/24", item)
			}
			prefix = netip.PrefixFrom(address, address.BitLen())
		}
		a.networks = append(a.networks, prefix.Masked())
	}
	for _, name := range splitList(hosts) {
		if strings.ContainsAny(name, ":/[]") {
			return nil, errors.New("--host takes host names without a port, such as desktop.example.com")
		}
		a.names = append(a.names, name)
	}
	return a, nil
}

func splitList(list string) []string {
	return strings.FieldsFunc(strings.ToLower(list), func(c rune) bool { return c == ',' || c == ' ' })
}

// Returns why a request is refused, or "".
func (a *viewerAccess) problem(r *http.Request) string {
	if !a.knownAddress(r) {
		remote, _, _ := net.SplitHostPort(r.RemoteAddr)
		a.logOnce("Refused %q: its network is not allowed (see stream --allow)", remote)
		return "WinControl does not accept connections from this network. Open its Tailscale address, or allow this network with wincontrol stream --allow."
	}
	if !a.knownHost(r.Host) {
		a.logOnce("Refused the host name %q: it is not allowed (see stream --host)", r.Host)
		return "WinControl does not recognize this host name. Open its IP address or Tailscale name, or allow the name with wincontrol stream --host."
	}
	return ""
}

// A connection from this machine comes from loopback or, when it is made to
// one of the machine's other addresses, from that same address. Linux drops
// packets from outside that claim either.
func (a *viewerAccess) knownAddress(r *http.Request) bool {
	remote, ok := plainAddress(r.RemoteAddr)
	if !ok {
		return false
	}
	if remote.IsLoopback() {
		return true
	}
	if local, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr); ok {
		if address, ok := plainAddress(local.String()); ok && address == remote {
			return true
		}
	}
	return slices.ContainsFunc(a.networks, func(network netip.Prefix) bool { return network.Contains(remote) })
}

func plainAddress(hostport string) (netip.Addr, bool) {
	address, err := netip.ParseAddrPort(hostport)
	return address.Addr().Unmap().WithZone(""), err == nil
}

// Stops DNS rebinding: a website that points its own name at this service
// would share an origin with it, and could read the desktop through the
// browser of someone allowed to connect. Such a name always reaches us in the
// Host header. A website cannot take over an IP address, a name without a dot
// or a ts.net name, whose DNS Tailscale runs.
func (a *viewerAccess) knownHost(host string) bool {
	name := strings.ToLower((&url.URL{Host: host}).Hostname())
	if name == "" {
		return false
	}
	if name == "localhost" || slices.Contains(a.names, name) {
		return true
	}
	if address, err := netip.ParseAddr(name); err == nil {
		return !a.loopback || address.IsLoopback()
	}
	return !a.loopback && (!strings.Contains(name, ".") || strings.HasSuffix(name, ".ts.net"))
}

// Logs each refused address or name once, so that a mistake is easy to find
// and a scanner cannot fill the log.
func (a *viewerAccess) logOnce(format, value string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(value) > 253 || a.logged[value] || len(a.logged) >= 100 {
		return
	}
	a.logged[value] = true
	log.Printf(format, value)
}
