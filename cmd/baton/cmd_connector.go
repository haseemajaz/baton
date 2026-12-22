package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"time"

	"baton/internal/config"
	"baton/internal/connectors"
	"baton/internal/credentials"
)

func init() {
	register("connector", "connectors: list [--json] | set <name> (secret on stdin) | config <name> key=value... | test <name>", cmdConnector)
}

// maxSecretBytes bounds a secret read from stdin.
const maxSecretBytes = 64 << 10

// connectorIO is what the connector command needs from its surroundings, so
// tests run without a terminal, the real keychain or the network.
type connectorIO struct {
	stdin io.Reader
	// tty reports whether stdin is an interactive terminal.
	tty func() bool
	// readHidden reads one line from the terminal with echo off.
	readHidden func(prompt string) (string, error)
	creds      func(config.Config) credentials.Store
	exec       connectors.Exec
	reg        func(*connectors.Registry) // test hook
	// goos and euid identify the platform and effective user ("" and nil
	// = this process's).
	goos string
	euid func() int
}

func (c connectorIO) rootOnLinux() bool {
	goos, euid := c.goos, c.euid
	if goos == "" {
		goos = runtime.GOOS
	}
	if euid == nil {
		euid = os.Geteuid
	}
	return goos == "linux" && euid() == 0
}

func realConnectorIO() connectorIO {
	return connectorIO{
		stdin:      os.Stdin,
		tty:        func() bool { fi, err := os.Stdin.Stat(); return err == nil && fi.Mode()&os.ModeCharDevice != 0 },
		readHidden: readHiddenTTY,
		creds:      credentials.Default,
	}
}

var connectorDeps = realConnectorIO

func cmdConnector(args []string, out io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: baton connector list [--json] | set <name> | config <name> key=value... | test <name>")
		return 2
	}
	deps := connectorDeps()
	switch args[0] {
	case "list":
		return connectorList(args[1:], out, deps)
	case "set":
		return connectorSet(args[1:], out, deps)
	case "config":
		return connectorConfig(args[1:], out, deps)
	case "test":
		return connectorTest(args[1:], out, deps)
	}
	fmt.Fprintf(os.Stderr, "baton connector: unknown subcommand %q\n", args[0])
	return 2
}

func (c connectorIO) registry(e *env) *connectors.Registry {
	r := &connectors.Registry{DB: e.db, Creds: c.creds(e.cfg), Exec: c.exec, Defaults: connectors.DefaultsFromConfig(e.cfg),
		NoAccess: e.cfg.Role == config.RoleServer && e.cfg.Server.IdentityMode() == config.IdentityPasskey}
	if c.reg != nil {
		c.reg(r)
	}
	return r
}

func connectorList(args []string, out io.Writer, c connectorIO) int {
	fs := flag.NewFlagSet("connector list", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "JSON output")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	e, err := openEnv()
	if err != nil {
		return fail(err)
	}
	defer e.close()
	list := c.registry(e).List()
	if *asJSON {
		b, _ := json.MarshalIndent(map[string]any{"connectors": list}, "", "  ")
		fmt.Fprintln(out, string(b))
		return 0
	}
	for _, s := range list {
		secret := "-"
		if s.SetCommand != "" {
			secret = "not set"
			if s.SecretSet {
				secret = "set"
			}
		}
		checked := "never"
		if s.CheckedAt != nil {
			checked = s.CheckedAt.Local().Format("2006-01-02 15:04")
		}
		fmt.Fprintf(out, "%-18s %-8s secret %-8s checked %-16s %s\n", s.Name, s.Status, secret, checked, s.Detail)
	}
	return 0
}

func connectorSet(args []string, out io.Writer, c connectorIO) int {
	if len(args) != 1 {
		fmt.Fprintln(os.Stderr, "usage: baton connector set <name>   (the secret is read from stdin)")
		return 2
	}
	credName, err := connectors.SecretFor(args[0])
	if err != nil {
		return fail(err)
	}
	secret, err := readSecret(c, "Secret for "+args[0]+" (input hidden): ")
	if err != nil {
		return fail(err)
	}
	e, err := openEnv()
	if err != nil {
		return fail(err)
	}
	defer e.close()
	if c.rootOnLinux() && e.cfg.Role != config.RoleServer {
		return fail(errors.New("refusing to store a secret as root outside the server role: it would land in root's own " +
			"plaintext files, which Baton never reads; run it as user baton (sudo -u baton -H baton connector set ...)"))
	}
	where, err := credentials.SetWhere(c.creds(e.cfg), credName, secret)
	if err != nil {
		return fail(err)
	}
	// Never print the value, only that and where it is stored.
	fmt.Fprintf(out, "%s stored in %s (%d bytes). Verify with: baton connector test %s\n", credName, where, len(secret), args[0])
	return 0
}

// readSecret reads a secret from stdin: the whole pipe, or one hidden line
// from a terminal. It refuses a terminal whose echo cannot be turned off.
func readSecret(c connectorIO, prompt string) (string, error) {
	var s string
	if c.tty != nil && c.tty() {
		v, err := c.readHidden(prompt)
		if err != nil {
			return "", fmt.Errorf("stdin is a terminal and echo cannot be turned off (%w); pipe the secret instead, e.g. pbpaste | baton connector set <name>", err)
		}
		s = v
	} else {
		b, err := io.ReadAll(io.LimitReader(c.stdin, maxSecretBytes+1))
		if err != nil {
			return "", fmt.Errorf("read stdin: %w", err)
		}
		if len(b) > maxSecretBytes {
			return "", errors.New("secret is larger than 64 KiB")
		}
		s = string(b)
	}
	s = strings.TrimRight(s, "\r\n")
	if strings.TrimSpace(s) == "" {
		return "", errors.New("empty secret")
	}
	return s, nil
}

// readHiddenTTY reads one line from the terminal with echo off, using stty
// (golang.org/x/term is not a dependency). The terminal state is restored.
func readHiddenTTY(prompt string) (string, error) {
	sttyRun := func(args ...string) ([]byte, error) {
		cmd := exec.Command("stty", args...)
		cmd.Stdin = os.Stdin
		return cmd.Output()
	}
	saved, err := sttyRun("-g")
	if err != nil {
		return "", errors.New("stty -g failed")
	}
	if _, err := sttyRun("-echo"); err != nil {
		return "", errors.New("stty -echo failed")
	}
	defer func() {
		_, _ = sttyRun(strings.TrimSpace(string(saved)))
		fmt.Fprintln(os.Stderr)
	}()
	fmt.Fprint(os.Stderr, prompt)
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && line == "" {
		return "", err
	}
	return line, nil
}

func connectorConfig(args []string, out io.Writer, c connectorIO) int {
	if len(args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: baton connector config <name> key=value...   (empty value removes the key)")
		return 2
	}
	cfg := map[string]string{}
	for _, kv := range args[1:] {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			fmt.Fprintf(os.Stderr, "baton connector config: %q is not key=value\n", kv)
			return 2
		}
		cfg[k] = v
	}
	e, err := openEnv()
	if err != nil {
		return fail(err)
	}
	defer e.close()
	r := c.registry(e)
	if err := r.ConfigureAs(args[0], cfg, "the CLI (baton connector config)"); err != nil {
		return fail(err)
	}
	s, err := r.Get(args[0])
	if err != nil {
		return fail(err)
	}
	for _, k := range slices.Sorted(maps.Keys(s.Config)) {
		fmt.Fprintf(out, "%s %s=%s\n", args[0], k, s.Config[k])
	}
	return 0
}

func connectorTest(args []string, out io.Writer, c connectorIO) int {
	if len(args) != 1 {
		fmt.Fprintln(os.Stderr, "usage: baton connector test <name>")
		return 2
	}
	e, err := openEnv()
	if err != nil {
		return fail(err)
	}
	defer e.close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	s := c.registry(e).Test(ctx, args[0])
	fmt.Fprintf(out, "%s: %s %s\n", s.Name, s.Status, s.Detail)
	if s.Status != connectors.StatusOK {
		return 1
	}
	return 0
}
