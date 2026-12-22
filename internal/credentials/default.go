package credentials

import (
	"errors"
	"os"
	"path/filepath"

	"baton/internal/config"
)

// Service is the Keychain service name Baton's secrets are stored under.
const Service = "baton"

// layered reads from the first store that has the name and writes to write;
// a failed write falls back to fallbackWrite when it is set.
type layered struct {
	read          []Store
	write         Store
	fallbackWrite Store
	// writeName names write for SetWhere ("" = ask the store).
	writeName string
	// tombstones makes Remove empty the write file instead of deleting it
	// (server role, see fileStore.tombstone).
	tombstones bool
}

func (l *layered) Get(name string) (string, error) {
	if err := ValidName(name); err != nil {
		return "", err
	}
	var firstErr error
	for _, s := range l.read {
		v, err := s.Get(name)
		if err == nil {
			return v, nil
		}
		if errors.Is(err, errRemoved) {
			break // removed on purpose: an older copy must not come back
		}
		if !errors.Is(err, ErrNotFound) && firstErr == nil {
			firstErr = err
		}
	}
	if firstErr != nil {
		return "", firstErr
	}
	return "", ErrNotFound
}

func (l *layered) Set(name, value string) error {
	err := l.write.Set(name, value)
	if err != nil && l.fallbackWrite != nil && ValidName(name) == nil {
		return l.fallbackWrite.Set(name, value)
	}
	return err
}

func (l *layered) Has(name string) bool { _, err := l.Get(name); return err == nil }

func (l *layered) setWhere(name, value string) (string, error) {
	err := l.write.Set(name, value)
	if err == nil {
		if l.writeName != "" {
			return l.writeName, nil
		}
		return describe(l.write, name), nil
	}
	if l.fallbackWrite == nil || ValidName(name) != nil {
		return "", err
	}
	if ferr := l.fallbackWrite.Set(name, value); ferr != nil {
		return "", ferr
	}
	return describe(l.fallbackWrite, name) + ", plaintext: the macOS Keychain refused the write (" + err.Error() + ")", nil
}

// Default returns the store for this process.
//
// Server role: files. Reads look in cfg.Server.CredentialsDir
// (/etc/baton/credentials) first, so a value set with `baton connector set`
// or `baton auth reset-totp` takes effect at once, and then in
// $CREDENTIALS_DIRECTORY when set (a systemd LoadCredential copy; the
// shipped units no longer use it). Writes go to cfg.Server.CredentialsDir.
//
// Otherwise: the macOS Keychain (service "baton"), falling back to files in
// ~/.config/baton/credentials when the Keychain is unavailable or refuses.
func Default(cfg config.Config) Store {
	return defaultWith(cfg, Keychain(Service), os.Getenv("CREDENTIALS_DIRECTORY"))
}

func defaultWith(cfg config.Config, kc Store, systemdDir string) Store {
	if cfg.Role == config.RoleServer {
		dir := cfg.Server.CredentialsDir
		if dir == "" {
			dir = "/etc/baton/credentials"
		}
		main := File(dir)
		l := &layered{read: []Store{main}, write: main, tombstones: true}
		if systemdDir != "" && systemdDir != dir {
			l.read = []Store{main, File(systemdDir)}
		}
		return l
	}
	file := File(filepath.Join(config.Dir(), "credentials"))
	return &layered{read: []Store{kc, file}, write: kc, fallbackWrite: file, writeName: "macOS Keychain (service " + Service + ")"}
}
