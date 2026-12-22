package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPlanSatellite(t *testing.T) {
	const url = "https://baton.example.com"
	for _, tc := range []struct {
		name, body string // body "" = no file
		want       string // action, or "" for a refusal
	}{
		{"no file", "", SatelliteCreate},
		{"no role, no table", "port = 7500\n", SatelliteEdit},
		{"already this server", "role = \"satellite\"\n[satellite]\nserver_url = \"https://baton.example.com/\"\ndevice = \"mac\"\n", SatelliteKeep},
		{"local role", "role = \"local\"\n", ""},
		{"other server", "role = \"satellite\"\n[satellite]\nserver_url = \"https://other.example.com\"\ndevice = \"mac\"\n", ""},
		{"table without role", "[satellite]\nheadless = true\n", ""},
		{"satellite without device", "role = \"satellite\"\n[satellite]\nserver_url = \"https://baton.example.com\"\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "config.toml")
			if tc.body != "" {
				if err := os.WriteFile(p, []byte(tc.body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			plan, err := PlanSatellite(p, url)
			if tc.want == "" {
				if !errors.Is(err, ErrSatelliteConfig) || !strings.Contains(err.Error(), `server_url = "https://baton.example.com"`) ||
					!strings.Contains(err.Error(), `role = "satellite"`) {
					t.Fatalf("err = %v, want a refusal with the lines", err)
				}
				return
			}
			if err != nil || plan.Action != tc.want {
				t.Fatalf("plan = %+v, %v; want %s", plan, err, tc.want)
			}
			if _, err := plan.Apply(`my "mac"`); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(p)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Role != RoleSatellite || strings.TrimRight(cfg.Satellite.ServerURL, "/") != url {
				t.Fatalf("config after apply = %+v", cfg)
			}
			if tc.want != SatelliteKeep && cfg.Satellite.Device != `my "mac"` {
				t.Fatalf("device = %q", cfg.Satellite.Device)
			}
			if tc.want == SatelliteEdit && cfg.Port != 7500 {
				t.Fatalf("edit lost the old settings: %+v", cfg)
			}
		})
	}
}
