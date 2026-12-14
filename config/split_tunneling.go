package config

import (
	"fmt"
	"strings"
	"unicode"
)

type SplitTunnelingConfig struct {
	// Mode is off, include (only the selected apps), or exclude (all other apps).
	Mode string `json:"mode" enums:"off,include,exclude"`
	// Apps holds Android package names. Turning the filter off keeps the selection.
	Apps []string `json:"apps"`
}

// normalizeApps keeps the first occurrence of each package in selection order.
func (s *SplitTunnelingConfig) normalizeApps() {
	apps := make([]string, 0, len(s.Apps))
	seen := make(map[string]bool)
	for _, app := range s.Apps {
		app = strings.TrimSpace(app)
		if app == "" || seen[app] {
			continue
		}
		seen[app] = true
		apps = append(apps, app)
	}
	s.Apps = apps
}

func (s SplitTunnelingConfig) validate() error {
	switch s.Mode {
	case "off", "exclude", "include":
	default:
		return fmt.Errorf("vpn.splitTunneling: unknown mode %q", s.Mode)
	}
	if len(s.Apps) > 500 {
		return fmt.Errorf("vpn.splitTunneling: at most 500 apps are allowed")
	}
	hasApp := false
	for _, app := range s.Apps {
		app = strings.TrimSpace(app)
		if app == "" {
			continue
		}
		hasApp = true
		if strings.ContainsFunc(app, unicode.IsSpace) {
			return fmt.Errorf("vpn.splitTunneling: package name %q contains whitespace", app)
		}
	}
	if s.Mode == "include" && !hasApp {
		return fmt.Errorf("vpn.splitTunneling: include requires at least one app")
	}
	return nil
}

// SetSplitTunneling stores the selection for the Android host to apply to its TUN.
func (c *Config) SetSplitTunneling(settings SplitTunnelingConfig) error {
	if err := settings.validate(); err != nil {
		return err
	}
	settings.normalizeApps()
	c.Lock()
	c.VPNConfig.SplitTunneling = &settings
	c.Unlock()
	c.Save()
	return nil
}
