package credentials

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
)

// errRemoved marks a credential that was removed on purpose (a tombstone
// file): readers stop there and do not fall back to an older copy.
var errRemoved = fmt.Errorf("%w (removed)", ErrNotFound)

// remover is a Store that can delete a credential and say where it was.
type remover interface {
	remove(name string) (string, error)
}

// Remove deletes a credential and returns where it was removed from, for
// the user to see. Removing a credential that is not set is not an error.
func Remove(s Store, name string) (string, error) {
	if err := ValidName(name); err != nil {
		return "", err
	}
	if r, ok := s.(remover); ok {
		return r.remove(name)
	}
	return "", fmt.Errorf("credential %s: this store cannot remove credentials", name)
}

func (s *Memory) remove(name string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, name)
	return "memory", nil
}

// remove deletes the file. A symlink or other non-regular file is refused,
// as Set refuses it.
func (s *fileStore) remove(name string) (string, error) {
	p, err := s.path(name)
	if err != nil {
		return "", err
	}
	fi, err := os.Lstat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return s.describe(name), nil
	}
	if err != nil {
		return "", fmt.Errorf("credential %s: %w", name, err)
	}
	if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("credential %s: %s is not a regular file; remove it by hand", name, p)
	}
	if err := os.Remove(p); err != nil {
		return "", fmt.Errorf("credential %s: %w", name, err)
	}
	return s.describe(name), nil
}

// tombstone empties the file instead of deleting it (mode 0600). Server
// role: systemd's LoadCredential= refuses to start a unit whose credential
// file is missing, and the start-time copy in $CREDENTIALS_DIRECTORY would
// otherwise still be read; an empty file reads as removed everywhere.
func (s *fileStore) tombstone(name string) (string, error) {
	if err := s.Set(name, ""); err != nil {
		return "", err
	}
	return s.describe(name) + ", emptied", nil
}

func (l *layered) remove(name string) (string, error) {
	if l.tombstones {
		if fsw, ok := l.write.(*fileStore); ok {
			return fsw.tombstone(name)
		}
	}
	var where []string
	for _, s := range []Store{l.write, l.fallbackWrite} {
		r, ok := s.(remover)
		if !ok {
			continue
		}
		w, err := r.remove(name)
		if err != nil {
			return "", err
		}
		where = append(where, w)
	}
	if len(where) == 0 {
		return "", fmt.Errorf("credential %s: this store cannot remove credentials", name)
	}
	if l.writeName != "" {
		return l.writeName, nil
	}
	return where[0], nil
}
