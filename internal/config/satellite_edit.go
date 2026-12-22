package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/BurntSushi/toml"
)

// Ways PlanSatellite brings a config file to the satellite role.
const (
	SatelliteCreate = "create" // no file yet: write a new one
	SatelliteKeep   = "keep"   // already a satellite of this server
	SatelliteEdit   = "edit"   // no role and no [satellite]: add both
)

// ErrSatelliteConfig means the file must be edited by hand; the error text
// holds the lines to put in it.
var ErrSatelliteConfig = errors.New("config file needs a manual edit")

// SatellitePlan is what `baton satellite join --code` does to the config
// file. It is decided before the pairing code is used, so a refusal keeps
// the code valid.
type SatellitePlan struct {
	Path      string
	Action    string
	ServerURL string
	// Device is the configured device name (keep only).
	Device string
}

// PlanSatellite decides how to make the config file at path a satellite of
// serverURL: create it when missing, keep it when it already is one, add
// role and [satellite] when it has neither, and refuse otherwise with the
// exact lines to write (ErrSatelliteConfig).
func PlanSatellite(path, serverURL string) (SatellitePlan, error) {
	serverURL = strings.TrimRight(strings.TrimSpace(serverURL), "/")
	p := SatellitePlan{Path: path, ServerURL: serverURL}
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		p.Action = SatelliteCreate
		return p, nil
	}
	if err != nil {
		return p, fmt.Errorf("config %s: %w", path, err)
	}
	var f struct {
		Role      string       `toml:"role"`
		Satellite SatelliteCfg `toml:"satellite"`
	}
	md, err := toml.Decode(string(b), &f)
	if err != nil {
		return p, fmt.Errorf("config %s: %w", path, err)
	}
	hasRole, hasSat := md.IsDefined("role"), md.IsDefined("satellite")
	switch {
	case !hasRole && !hasSat:
		p.Action = SatelliteEdit
		return p, nil
	case f.Role == RoleSatellite && strings.TrimRight(f.Satellite.ServerURL, "/") == serverURL && f.Satellite.Device != "":
		p.Action, p.Device = SatelliteKeep, f.Satellite.Device
		return p, nil
	}
	return p, fmt.Errorf("%w: %s already sets role or [satellite]; make it say (role at the top, before any [table]):\n%s",
		ErrSatelliteConfig, path, satelliteLines(serverURL, "<the device name you gave in Add device>"))
}

// Apply writes the plan with the device name the server returned and says
// what changed. Keep changes nothing.
func (p SatellitePlan) Apply(device string) (string, error) {
	switch p.Action {
	case SatelliteKeep:
		return "config " + p.Path + " already names this server; unchanged", nil
	case SatelliteCreate:
		body := satelliteLines(p.ServerURL, device) + "\n"
		if err := os.MkdirAll(filepath.Dir(p.Path), 0o700); err != nil {
			return "", fmt.Errorf("config: %w", err)
		}
		if err := writeAtomic(p.Path, []byte(body), 0o600); err != nil {
			return "", err
		}
		return "created " + p.Path + " (role satellite, server " + p.ServerURL + ", device " + device + ")", nil
	case SatelliteEdit:
		b, err := os.ReadFile(p.Path)
		if err != nil {
			return "", fmt.Errorf("config %s: %w", p.Path, err)
		}
		fi, err := os.Stat(p.Path)
		if err != nil {
			return "", fmt.Errorf("config %s: %w", p.Path, err)
		}
		rest := string(b)
		if rest != "" && !strings.HasSuffix(rest, "\n") {
			rest += "\n"
		}
		body := "role = \"satellite\"\n" + rest + "\n[satellite]\nserver_url = " + tomlString(p.ServerURL) + "\ndevice = " + tomlString(device) + "\n"
		if _, err := toml.Decode(body, &struct{}{}); err != nil {
			return "", fmt.Errorf("config %s: the edited file would not parse (%w); add the lines by hand:\n%s", p.Path, err, satelliteLines(p.ServerURL, device))
		}
		if err := writeAtomic(p.Path, []byte(body), fi.Mode().Perm()); err != nil {
			return "", err
		}
		return "edited " + p.Path + ": added role = \"satellite\" at the top and a [satellite] table (server " + p.ServerURL + ", device " + device + ")", nil
	}
	return "", fmt.Errorf("config: unknown plan %q", p.Action)
}

func satelliteLines(serverURL, device string) string {
	return "role = \"satellite\"\n\n[satellite]\nserver_url = " + tomlString(serverURL) + "\ndevice = " + tomlString(device)
}

// tomlString quotes s as a TOML basic string (device names and URLs hold no
// control characters; backslash and quote are escaped).
func tomlString(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

func writeAtomic(path string, b []byte, mode fs.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".config-*.toml")
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	tn := tmp.Name()
	fail := func(err error) error {
		_ = tmp.Close()
		_ = os.Remove(tn)
		return fmt.Errorf("config: %w", err)
	}
	if err := tmp.Chmod(mode); err != nil {
		return fail(err)
	}
	if _, err := tmp.Write(b); err != nil {
		return fail(err)
	}
	if err := tmp.Sync(); err != nil {
		return fail(err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tn)
		return fmt.Errorf("config: %w", err)
	}
	if err := os.Rename(tn, path); err != nil {
		_ = os.Remove(tn)
		return fmt.Errorf("config: %w", err)
	}
	return nil
}
