package main

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestViewerAccessNetworks(t *testing.T) {
	const lan = "192.168.1.10:8765"
	for _, test := range []struct {
		allow, remote, local string
		want                 bool
	}{
		{"tailscale", "127.0.0.1:5000", "127.0.0.1:8765", true},
		{"tailscale", "[::1]:5000", "[::1]:8765", true},
		{"tailscale", "100.64.0.1:5000", "100.100.1.2:8765", true},
		{"tailscale", "100.127.255.254:5000", "100.100.1.2:8765", true},
		{"tailscale", "[::ffff:100.80.1.1]:5000", "[::ffff:100.100.1.2]:8765", true},
		{"tailscale", "[fd7a:115c:a1e0::5]:5000", "[fd7a:115c:a1e0::1]:8765", true},
		// This machine, using its own LAN address.
		{"tailscale", "192.168.1.10:5000", lan, true},
		{"tailscale", "192.168.1.11:5000", lan, false},
		{"tailscale", "100.63.255.255:5000", lan, false},
		{"tailscale", "100.128.0.1:5000", lan, false},
		{"tailscale", "172.17.0.2:5000", "172.17.0.1:8765", false},
		{"tailscale", "8.8.8.8:5000", lan, false},
		{"tailscale", "[fe80::1%eth0]:5000", "[fe80::2%eth0]:8765", false},
		{"tailscale", "not an address", lan, false},
		{"", "127.0.0.1:5000", "127.0.0.1:8765", true},
		{"", "100.64.0.1:5000", lan, false},
		{"tailscale,192.168.1.0/24", "192.168.1.11:5000", lan, true},
		{"tailscale, 192.168.1.11", "192.168.1.11:5000", lan, true},
		{"tailscale,192.168.1.11", "192.168.1.12:5000", lan, false},
		{"192.168.1.0/24", "100.64.0.1:5000", lan, false},
		{"all", "8.8.8.8:5000", lan, true},
		{"all", "[2001:db8::1]:5000", "[2001:db8::2]:8765", true},
	} {
		access, err := newViewerAccess(test.allow, "", false)
		if err != nil {
			t.Fatal(err)
		}
		local, err := net.ResolveTCPAddr("tcp", test.local)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest("GET", "http://192.168.1.10:8765/", nil)
		r = r.WithContext(context.WithValue(r.Context(), http.LocalAddrContextKey, net.Addr(local)))
		r.RemoteAddr = test.remote
		if got := access.problem(r) == ""; got != test.want {
			t.Errorf("allow %q: %s to %s allowed = %v, want %v", test.allow, test.remote, test.local, got, test.want)
		}
	}
}

func TestViewerAccessHostNames(t *testing.T) {
	for _, test := range []struct {
		host           string
		open, loopback bool // expected on a network and on a loopback listener
	}{
		{"192.168.1.10:8765", true, false},
		{"100.100.1.2:8765", true, false},
		{"[fd7a:115c:a1e0::1]:8765", true, false},
		{"127.0.0.1:8765", true, true},
		{"[::1]:8765", true, true},
		{"localhost:8765", true, true},
		{"LOCALHOST", true, true},
		{"workstation:8765", true, false},
		{"workstation.tail1234.ts.net:8765", true, false},
		{"workstation.tail1234.ts.net", true, false},
		{"Desktop.Example.com:8765", true, true}, // named with --host
		{"evil.example:8765", false, false},
		{"desktop.example.com.evil.example:8765", false, false},
		{"evil-ts.net:8765", false, false},
		{"ts.net.evil.example:8765", false, false},
		{"127.0.0.1.evil.example:8765", false, false},
		{"localhost.evil.example:8765", false, false},
		{"evil.example.:8765", false, false},
		{"", false, false},
		{":8765", false, false},
	} {
		for _, loopback := range []bool{false, true} {
			access, err := newViewerAccess("tailscale", "desktop.example.com", loopback)
			if err != nil {
				t.Fatal(err)
			}
			want := test.open
			if loopback {
				want = test.loopback
			}
			r := httptest.NewRequest("GET", "/", nil)
			r.RemoteAddr, r.Host = "127.0.0.1:5000", test.host
			if got := access.problem(r) == ""; got != want {
				t.Errorf("host %q, loopback %v: allowed = %v, want %v", test.host, loopback, got, want)
			}
		}
	}
}

func TestViewerAccessSettings(t *testing.T) {
	for _, allow := range []string{"lan", "192.168.1.0/33", "192.168.1", "tailscale,nowhere"} {
		if _, err := newViewerAccess(allow, "", false); err == nil {
			t.Errorf("--allow %q was accepted", allow)
		}
	}
	for _, host := range []string{"example.com:8765", "http://example.com", "[::1]"} {
		if _, err := newViewerAccess("tailscale", host, false); err == nil {
			t.Errorf("--host %q was accepted", host)
		}
	}
}
