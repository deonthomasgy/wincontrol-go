package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strings"
	"text/tabwriter"
)

var sessionKey = regexp.MustCompile("^[0-9a-f]{32}$")

// Pin once per invocation. A size check, an input, a wait loop and the
// resulting screenshot must all hit the same live desktop.
func (s *serviceClient) pin(id string) error {
	if !sessionKey.MatchString(id) {
		return errors.New("invalid desktop session ID")
	}
	s.base.Path = "/s/" + id
	return nil
}

func (s *serviceClient) liveDesktops(ctx context.Context) ([]desktopInfo, error) {
	data, _, err := s.do(ctx, http.MethodGet, "/api/sessions", nil)
	if err != nil {
		return nil, err
	}
	var items []desktopInfo
	err = json.Unmarshal(data, &items)
	return items, err
}

// IDs are authoritative, even after close. Never reinterpret an old ID
// as a profile's display name.
func selectDesktop(items []desktopInfo, target string) (desktopInfo, error) {
	var match desktopInfo
	for _, item := range items {
		if sessionKey.MatchString(target) {
			if item.ID == target {
				return item, nil
			}
		} else if item.Name == target {
			if match.ID != "" {
				return desktopInfo{}, fmt.Errorf("multiple desktops named %q, use the ID from wincontrol sessions", target)
			}
			match = item
		}
	}
	if match.ID == "" {
		return desktopInfo{}, fmt.Errorf("no open desktop %q (see wincontrol sessions)", target)
	}
	return match, nil
}

func (s *serviceClient) target(ctx context.Context, target string) error {
	items, err := s.liveDesktops(ctx)
	if err != nil {
		return err
	}
	desktop, err := selectDesktop(items, target)
	if err != nil {
		return err
	}
	return s.pin(desktop.ID)
}

func (s *serviceClient) savedProfiles(ctx context.Context) (hostStore, error) {
	data, _, err := s.do(ctx, http.MethodGet, "/api/hosts", nil)
	if err != nil {
		return hostStore{}, err
	}
	var store hostStore
	err = json.Unmarshal(data, &store)
	return store, err
}

func selectProfile(store hostStore, target string) (string, error) {
	id := ""
	for _, h := range store.Hosts {
		if sessionKey.MatchString(target) {
			if h.ID == target {
				return h.ID, nil
			}
		} else if h.Name == target {
			if id != "" {
				return "", fmt.Errorf("multiple profiles named %q, use the ID from wincontrol hosts", target)
			}
			id = h.ID
		}
	}
	if target == configuredDesktop && id == "" {
		return configuredDesktop, nil
	}
	if !sessionKey.MatchString(id) {
		return "", fmt.Errorf("no saved host %q (see wincontrol hosts)", target)
	}
	return id, nil
}

func (s *serviceClient) openDesktop(ctx context.Context, target string) (desktopInfo, error) {
	store, err := s.savedProfiles(ctx)
	if err != nil {
		return desktopInfo{}, err
	}
	profile, err := selectProfile(store, target)
	if err != nil {
		return desktopInfo{}, err
	}
	data, _, err := s.do(ctx, http.MethodPost, "/api/hosts/"+profile+"/connect", nil)
	if err != nil {
		return desktopInfo{}, err
	}
	var item desktopInfo
	if err = json.Unmarshal(data, &item); err != nil {
		return desktopInfo{}, err
	}
	if item.Profile != profile {
		return desktopInfo{}, errors.New("unexpected desktop profile")
	}
	return item, s.pin(item.ID)
}

func (s *serviceClient) manage(ctx context.Context, action string, args []string) error {
	switch action {
	case "sessions", "hosts":
		outputJSON := len(args) == 1 && args[0] == "--json"
		if len(args) > 0 && !outputJSON {
			return fmt.Errorf("usage: wincontrol %s [--json]", action)
		}
		out := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
		if action == "sessions" {
			items, err := s.liveDesktops(ctx)
			if err != nil {
				return err
			}
			if outputJSON {
				return json.NewEncoder(os.Stdout).Encode(items)
			}
			fmt.Fprintln(out, "SESSION ID\tNAME\tPROTOCOL\tSTATE\tDEFAULT")
			for _, d := range items {
				state := "connecting"
				if d.Connected {
					state = "connected"
				} else if d.Waiting {
					state = "waiting"
				}
				fmt.Fprintf(out, "%s\t%s\t%s\t%s\t%t\n", d.ID, d.Name, strings.ToUpper(d.Protocol), state, d.Default)
			}
		} else {
			store, err := s.savedProfiles(ctx)
			if err != nil {
				return err
			}
			if outputJSON {
				return json.NewEncoder(os.Stdout).Encode(store)
			}
			fmt.Fprintln(out, "HOST ID\tNAME\tPROTOCOL\tSTARTUP")
			for _, host := range store.Hosts {
				protocol := "RDP"
				if host.Protocol == "vnc" {
					protocol = "VNC"
				}
				fmt.Fprintf(out, "%s\t%s\t%s\t%t\n", host.ID, host.Name, protocol, host.ID == store.Active)
			}
		}
		return out.Flush()
	case "connect", "disconnect":
		if len(args) != 1 || strings.TrimSpace(args[0]) == "" {
			return fmt.Errorf("usage: wincontrol %s NAME_OR_ID", action)
		}
		if action == "connect" {
			item, err := s.openDesktop(ctx, args[0])
			if err != nil {
				return err
			}
			fmt.Printf("%s  %s\n", item.ID, item.Name)
			line, err := s.describe(ctx)
			if err == nil {
				fmt.Println(line)
			}
			return err
		}
		items, err := s.liveDesktops(ctx)
		if err != nil {
			return err
		}
		d, err := selectDesktop(items, args[0])
		if err != nil {
			return err
		}
		if !sessionKey.MatchString(d.ID) {
			return errors.New("invalid desktop session ID")
		}
		_, _, err = s.do(ctx, http.MethodDelete, "/api/sessions/"+d.ID, nil)
		if err == nil {
			fmt.Println("Disconnected", d.Name)
		}
		return err
	}
	return errors.New("unknown session command")
}
