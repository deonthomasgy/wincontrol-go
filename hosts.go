package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Passwords are stored only in the owner's private configuration directory.
type savedHost struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Host        string `json:"host"`
	User        string `json:"user"`
	Domain      string `json:"domain"`
	Size        string `json:"size"`
	Password    string `json:"password,omitempty"`
	Protocol    string `json:"protocol,omitempty"`
	VNCPort     int    `json:"vncPort,omitempty"`
	HasPassword bool   `json:"hasPassword,omitempty"`
}
type hostStore struct {
	Active string      `json:"active"`
	Hosts  []savedHost `json:"hosts"`
}

var hostsMu sync.Mutex

func readHosts() (hostStore, error) {
	var store hostStore
	path, err := rdpConfigPath()
	if err != nil {
		return store, err
	}
	data, err := readPrivate(filepath.Join(filepath.Dir(path), "hosts.json"))
	if errors.Is(err, os.ErrNotExist) {
		return store, nil
	}
	if err != nil {
		return store, err
	}
	err = json.Unmarshal(data, &store)
	return store, err
}
func writeHosts(store hostStore) error {
	path, err := rdpConfigPath()
	if err != nil {
		return err
	}
	if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(store, "", "  ")
	if err != nil {
		return err
	}
	return saveScreenshot(filepath.Join(filepath.Dir(path), "hosts.json"), data)
}
func applyActiveHost(config *rdpConfig) error {
	hostsMu.Lock()
	defer hostsMu.Unlock()
	store, err := readHosts()
	if err != nil {
		return err
	}
	for _, host := range store.Hosts {
		if host.ID == store.Active {
			config.host, config.user, config.domain, config.password, config.size = host.Host, host.User, host.Domain, host.Password, host.Size
			config.profileID = host.ID
			config.vncPort = host.VNCPort
			if host.Protocol == "vnc" {
				config.mode = "vnc"
			} else if config.mode == "vnc" {
				config.mode = "direct"
			}
			break
		}
	}
	return nil
}
func (c *desktopControl) savedHosts(w http.ResponseWriter, r *http.Request) {
	if !c.apiReady(w, r) {
		return
	}
	hostsMu.Lock()
	defer hostsMu.Unlock()
	store, err := readHosts()
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	if r.Method == "POST" {
		var host savedHost
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16384))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&host) != nil || decoder.Decode(&struct{}{}) != io.EOF {
			http.Error(w, "Invalid host profile", 400)
			return
		}
		host.Name, host.Host, host.User = strings.TrimSpace(host.Name), strings.TrimSpace(host.Host), strings.TrimSpace(host.User)
		for _, value := range []string{host.Name, host.Host, host.User, host.Domain, host.Password, host.Size} {
			if strings.ContainsAny(value, "\r\n\x00") {
				http.Error(w, "Settings cannot contain line breaks", 400)
				return
			}
		}
		if host.Name == "" || host.Host == "" || host.User == "" || (host.Size != "" && !rdpSize.MatchString(host.Size)) {
			http.Error(w, "Enter a name, address, username and valid resolution", 400)
			return
		}
		index := -1
		for i, old := range store.Hosts {
			if old.ID == host.ID {
				index = i
				// Older clients omit the protocol when editing an existing profile.
				if host.Protocol == "" {
					host.Protocol, host.VNCPort = old.Protocol, old.VNCPort
				}
				if host.Password == "" && (old.Protocol == "vnc") == (host.Protocol == "vnc") {
					host.Password = old.Password
				}
				break
			}
		}
		if host.ID != "" && index < 0 {
			http.Error(w, "Host profile was removed", 404)
			return
		}
		if host.Protocol != "" && host.Protocol != "rdp" && host.Protocol != "vnc" {
			http.Error(w, "Unknown desktop protocol", 400)
			return
		}
		if host.Protocol == "vnc" {
			host.Domain = ""
		} else {
			host.VNCPort = 0
		}
		if _, err := (rdpConfig{mode: host.Protocol, host: host.Host, user: host.User, vncPort: host.VNCPort, size: host.Size}).directOptions(false); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		if host.Password == "" && host.Protocol != "vnc" {
			http.Error(w, "Enter a password", 400)
			return
		}
		host.HasPassword = false
		if index < 0 {
			id := make([]byte, 16)
			if _, err := rand.Read(id); err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			host.ID = hex.EncodeToString(id)
			store.Hosts = append(store.Hosts, host)
		} else {
			store.Hosts[index] = host
		}
		if err := writeHosts(store); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
	}
	if r.Method == "DELETE" {
		id := r.URL.Query().Get("id")
		if id == store.Active {
			http.Error(w, "Connect to another host before removing this profile", 409)
			return
		}
		for i, host := range store.Hosts {
			if host.ID == id {
				store.Hosts = append(store.Hosts[:i], store.Hosts[i+1:]...)
				break
			}
		}
		if err := writeHosts(store); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
	}
	for i := range store.Hosts {
		store.Hosts[i].HasPassword = store.Hosts[i].Password != ""
		store.Hosts[i].Password = ""
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(store)
}
func (c *desktopControl) connectHost(w http.ResponseWriter, r *http.Request) {
	if !c.apiReady(w, r) {
		return
	}
	if !c.rdp.TryLock() {
		http.Error(w, "A connection is already starting", 409)
		return
	}
	defer c.rdp.Unlock()
	hostsMu.Lock()
	store, err := readHosts()
	found := false
	for _, host := range store.Hosts {
		if host.ID == r.PathValue("id") {
			store.Active = host.ID
			found = true
		}
	}
	if err == nil && found {
		err = writeHosts(store)
	}
	hostsMu.Unlock()
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	if !found {
		http.Error(w, "Host profile was removed", 404)
		return
	}
	ctx, cancel := context.WithTimeout(c.feed.ctx, 45*time.Second)
	defer cancel()
	if err := c.feed.direct.reconnect(ctx, false); err != nil {
		http.Error(w, err.Error(), 502)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// Bound the work to one private IPv4 subnet and at most 254 addresses.
func (c *desktopControl) scanHosts(w http.ResponseWriter, r *http.Request) {
	if !c.apiReady(w, r) {
		return
	}
	prefix, err := netip.ParsePrefix(r.URL.Query().Get("subnet"))
	if err != nil || !prefix.Addr().Is4() || prefix.Bits() < 24 || !prefix.Masked().Addr().IsPrivate() {
		http.Error(w, "Enter a private IPv4 subnet of /24 or smaller, such as 192.168.1.0/24", 400)
		return
	}
	protocol := r.URL.Query().Get("protocol")
	if protocol != "" && protocol != "rdp" && protocol != "vnc" {
		http.Error(w, "Unknown desktop protocol", 400)
		return
	}
	port := "3389"
	if protocol == "vnc" {
		port = "22"
	}
	prefix = prefix.Masked()
	ctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
	defer cancel()
	var mu sync.Mutex
	found := []string{}
	var workers sync.WaitGroup
	slots := make(chan struct{}, 64)
	for address := prefix.Addr().Next(); prefix.Contains(address) && prefix.Contains(address.Next()); address = address.Next() {
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			break
		}
		if ctx.Err() != nil {
			break
		}
		workers.Add(1)
		go func(address netip.Addr) {
			defer workers.Done()
			defer func() { <-slots }()
			dialer := net.Dialer{Timeout: 650 * time.Millisecond}
			connection, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(address.String(), port))
			if err != nil {
				return
			}
			defer connection.Close()
			connection.SetDeadline(time.Now().Add(650 * time.Millisecond))
			if protocol == "vnc" {
				// A loopback VNC listener is reachable only after SSH login.
				var banner [4]byte
				if _, err := io.ReadFull(connection, banner[:]); err != nil || string(banner[:]) != "SSH-" {
					return
				}
			} else {
				// An X.224 connection request confirms the listener speaks RDP.
				if _, err = connection.Write([]byte{3, 0, 0, 19, 14, 224, 0, 0, 0, 0, 0, 1, 0, 8, 0, 3, 0, 0, 0}); err != nil {
					return
				}
				response := make([]byte, 11)
				if _, err = io.ReadFull(connection, response); err != nil || response[0] != 3 || response[5] != 0xd0 {
					return
				}
			}
			mu.Lock()
			found = append(found, address.String())
			mu.Unlock()
		}(address)
	}
	workers.Wait()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(found)
}
