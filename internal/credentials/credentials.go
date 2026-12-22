// Package credentials stores Baton's secrets outside SQLite: files in a
// systemd credentials directory on the VM, the macOS Keychain on the Mac.
// Values never appear in argv, logs or the database.
package credentials

import (
	"errors"
	"fmt"
	"regexp"
	"sync"
)

// ErrNotFound is returned by Get when a credential is not set.
var ErrNotFound = errors.New("credential not set")

var nameRe = regexp.MustCompile(`^[a-z0-9-]+$`)

// ValidName reports an error for a credential name outside [a-z0-9-]+.
func ValidName(name string) error {
	if !nameRe.MatchString(name) {
		return fmt.Errorf("credential name %q: use lowercase letters, digits and dashes", name)
	}
	return nil
}

// Store reads and writes named secrets.
type Store interface {
	Get(name string) (string, error)
	Set(name, value string) error
	Has(name string) bool
}

// Memory is an in-memory Store for tests.
type Memory struct {
	mu sync.Mutex
	m  map[string]string
}

// NewMemory returns an empty in-memory store.
func NewMemory() *Memory { return &Memory{m: map[string]string{}} }

// Get returns the value or ErrNotFound.
func (s *Memory) Get(name string) (string, error) {
	if err := ValidName(name); err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.m[name]
	if !ok {
		return "", ErrNotFound
	}
	return v, nil
}

// Set stores the value.
func (s *Memory) Set(name, value string) error {
	if err := ValidName(name); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m[name] = value
	return nil
}

// Has reports whether the credential is set.
func (s *Memory) Has(name string) bool { _, err := s.Get(name); return err == nil }

// describer is a Store that can name where it keeps a credential.
type describer interface{ describe(name string) string }

// whereSetter is a Store that may write to one of several places.
type whereSetter interface {
	setWhere(name, value string) (string, error)
}

// SetWhere stores value and returns where it landed, for the user to see
// (for example "macOS Keychain (service baton)" or a file path). A write
// that fell back to a plaintext file says so and why.
func SetWhere(s Store, name, value string) (string, error) {
	if w, ok := s.(whereSetter); ok {
		return w.setWhere(name, value)
	}
	if err := s.Set(name, value); err != nil {
		return "", err
	}
	return describe(s, name), nil
}

func describe(s Store, name string) string {
	if d, ok := s.(describer); ok {
		return d.describe(name)
	}
	return "the credential store"
}

func (*Memory) describe(string) string { return "memory" }
