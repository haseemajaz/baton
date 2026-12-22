//go:build darwin

package credentials

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// notFoundExit is the exit code `security` uses for "item could not be found".
const notFoundExit = 44

// Runner runs a command with stdin and returns its stdout. An error that has
// an ExitCode() int method (such as *exec.ExitError) is inspected for the
// "not found" exit code.
type Runner func(ctx context.Context, stdin, name string, args ...string) ([]byte, error)

type keychain struct {
	service string
	run     Runner
}

// Keychain returns a Store backed by the macOS login keychain through the
// security tool (generic passwords, service as given).
//
// Writes run `security -i` and send the add-generic-password command on its
// stdin, so the value never appears in argv (visible to ps). A value with a
// control character (including a newline) is refused: the interactive parser
// is line based.
func Keychain(service string) Store { return KeychainWith(service, runSecurity) }

// KeychainWith is Keychain with an injected command runner (tests).
func KeychainWith(service string, run Runner) Store { return &keychain{service: service, run: run} }

func runSecurity(ctx context.Context, stdin, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var out bytes.Buffer
	cmd.Stdout = &out
	err := cmd.Run()
	return out.Bytes(), err
}

type exitCoder interface{ ExitCode() int }

func notFound(err error) bool {
	var ec exitCoder
	return errors.As(err, &ec) && ec.ExitCode() == notFoundExit
}

// Get reads the password, or returns ErrNotFound.
func (k *keychain) Get(name string) (string, error) {
	if err := ValidName(name); err != nil {
		return "", err
	}
	out, err := k.run(context.Background(), "", "security", "find-generic-password", "-s", k.service, "-a", name, "-w")
	if err != nil {
		if notFound(err) {
			return "", ErrNotFound
		}
		return "", fmt.Errorf("keychain read %s: %w", name, err)
	}
	return strings.TrimSuffix(string(out), "\n"), nil
}

// Set writes the password (updating an existing item) and reads it back.
func (k *keychain) Set(name, value string) error {
	if err := ValidName(name); err != nil {
		return err
	}
	for _, r := range value {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("keychain write %s: value has a control character or newline; the keychain store takes single-line values", name)
		}
	}
	cmd := fmt.Sprintf("add-generic-password -U -s %s -a %s -w %s\n", quoteArg(k.service), quoteArg(name), quoteArg(value))
	if _, err := k.run(context.Background(), cmd, "security", "-i"); err != nil {
		// err is the exit status only: the command (and the value) is never echoed.
		return fmt.Errorf("keychain write %s: %w", name, err)
	}
	got, err := k.Get(name)
	if err != nil || got != value {
		return fmt.Errorf("keychain write %s: not stored (check Keychain access)", name)
	}
	return nil
}

// Has reports whether the credential is set.
func (k *keychain) Has(name string) bool { _, err := k.Get(name); return err == nil }

// quoteArg double-quotes s for the security(1) interactive parser.
func quoteArg(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return `"` + s + `"`
}

func (k *keychain) describe(string) string { return "macOS Keychain (service " + k.service + ")" }

// remove deletes the item; an item that is not there is not an error.
func (k *keychain) remove(name string) (string, error) {
	if err := ValidName(name); err != nil {
		return "", err
	}
	if _, err := k.run(context.Background(), "", "security", "delete-generic-password", "-s", k.service, "-a", name); err != nil && !notFound(err) {
		return "", fmt.Errorf("keychain delete %s: %w", name, err)
	}
	return k.describe(name), nil
}
