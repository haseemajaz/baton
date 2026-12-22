//go:build !darwin

package credentials

import "errors"

// ErrNoKeychain is returned by every operation of the Keychain store off macOS.
var ErrNoKeychain = errors.New("macOS keychain not available on this platform")

type noKeychain struct{}

// Keychain returns a Store whose every operation fails: there is no Keychain
// off macOS. Default falls back to files.
func Keychain(string) Store { return noKeychain{} }

func (noKeychain) Get(string) (string, error) { return "", ErrNoKeychain }
func (noKeychain) Set(string, string) error   { return ErrNoKeychain }
func (noKeychain) Has(string) bool            { return false }
