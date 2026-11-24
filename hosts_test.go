package main

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSavedHostCredentialsAndSelection(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("WINCONTROL_RDP_CONFIG", filepath.Join(dir, "rdp.conf"))
	t.Setenv("XDG_CONFIG_HOME", dir)
	c := &desktopControl{token: "test", feed: &videoFeed{direct: &directSession{}}}
	request := func(method, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "/api/hosts", strings.NewReader(body))
		r.Header.Set("X-WinControl-Control", "test")
		w := httptest.NewRecorder()
		c.savedHosts(w, r)
		return w
	}
	response := request("POST", `{"name":"Office","host":"192.168.1.10","user":"tester","password":"private-secret"}`)
	if response.Code != 200 || strings.Contains(response.Body.String(), "private-secret") {
		t.Fatalf("unsafe response %d %s", response.Code, response.Body.String())
	}
	var public hostStore
	if err := json.Unmarshal(response.Body.Bytes(), &public); err != nil {
		t.Fatal(err)
	}
	host := public.Hosts[0]
	if !host.HasPassword || host.Password != "" {
		t.Fatal("missing password metadata")
	}
	host.Name = "Updated"
	data, _ := json.Marshal(host)
	if w := request("POST", string(data)); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	store, err := readHosts()
	if err != nil || store.Hosts[0].Password != "private-secret" {
		t.Fatal("password was lost", err)
	}
	info, err := os.Stat(filepath.Join(dir, "hosts.json"))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("credentials file permissions", err)
	}
	store.Active = host.ID
	if err := writeHosts(store); err != nil {
		t.Fatal(err)
	}
	config := rdpConfig{host: "old"}
	if err := applyActiveHost(&config); err != nil || config.host != host.Host || config.password != "private-secret" {
		t.Fatal("active profile not applied", err)
	}
	r := httptest.NewRequest("GET", "/api/hosts", nil)
	w := httptest.NewRecorder()
	c.savedHosts(w, r)
	if w.Code != 403 {
		t.Fatal("profiles must require authentication")
	}
}

func TestScanRejectsInvalidRanges(t *testing.T) {
	c := &desktopControl{token: "test", feed: &videoFeed{direct: &directSession{}}}
	for _, subnet := range []string{"8.8.8.0/24", "192.168.0.0/16", "invalid", "::1/128"} {
		r := httptest.NewRequest("GET", "/api/hosts/scan?subnet="+subnet, nil)
		r.Header.Set("X-WinControl-Control", "test")
		w := httptest.NewRecorder()
		c.scanHosts(w, r)
		if w.Code != 400 {
			t.Fatalf("%s returned %d", subnet, w.Code)
		}
	}
}
