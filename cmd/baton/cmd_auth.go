package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"baton/internal/auth"
	"baton/internal/config"
	"baton/internal/credentials"
)

const authUsage = "usage: baton auth enroll | status | reset-totp | sessions [--revoke-all]"

func init() {
	register("auth", "server login: baton auth enroll | status | reset-totp | sessions [--revoke-all]", cmdAuth)
}

// authCreds opens the credentials store holding the TOTP secret and the
// recovery pepper: the role's store (files on the VM). Tests replace it.
var authCreds = func(cfg config.Config) (credentials.Store, error) { return credentials.Default(cfg), nil }

func cmdAuth(args []string, out io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, authUsage)
		return 2
	}
	switch args[0] {
	case "enroll", "status", "reset-totp", "sessions":
	default:
		fmt.Fprintln(os.Stderr, authUsage)
		return 2
	}
	e, err := openEnv()
	if err != nil {
		return fail(err)
	}
	defer e.close()
	st := &auth.Store{DB: e.db, PublicHost: e.cfg.Server.PublicHost}
	creds, credErr := authCreds(e.cfg)
	if credErr == nil {
		st.Creds = creds
	}
	switch args[0] {
	case "enroll":
		if e.cfg.Role != config.RoleServer {
			return fail(fmt.Errorf("auth enroll runs on the server (role = %q in config.toml), this is role %q", config.RoleServer, e.cfg.Role))
		}
		if credErr != nil {
			return fail(credErr)
		}
		// serve cannot write /etc/baton/credentials (ProtectSystem=strict),
		// so the secrets it needs are created here, outside the sandbox.
		created, err := st.InitSecrets()
		if err != nil {
			return fail(err)
		}
		if len(created) > 0 {
			fmt.Fprintf(out, "Created %s in %s.\n", strings.Join(created, " and "), e.cfg.Server.CredentialsDir)
		}
		u, err := st.BeginEnroll()
		if err != nil {
			return fail(err)
		}
		fmt.Fprintln(out, "Open this link in the browser that should get the passkey.")
		fmt.Fprintln(out, "It works once and expires in 10 minutes:")
		fmt.Fprintln(out, u)
		return 0
	case "status":
		return authStatus(st, credErr, out)
	case "reset-totp":
		if e.cfg.Role == config.RoleServer && e.cfg.Server.IdentityMode() == config.IdentityPasskey {
			return fail(errors.New("auth reset-totp: without Cloudflare Access (server.identity = \"passkey\") an authenticator code does not sign in; use a passkey, or `baton auth enroll` to add one"))
		}
		if credErr != nil {
			return fail(credErr)
		}
		secret, err := st.ResetTOTP()
		if err != nil {
			return fail(err)
		}
		fmt.Fprintln(out, "New TOTP secret (the old one stops working now). Add it to your authenticator app:")
		fmt.Fprintln(out, secret)
		fmt.Fprintln(out, auth.TOTPURI(secret, e.cfg.Server.AllowedEmail, "Baton"))
		return 0
	case "sessions":
		if len(args) > 1 && args[1] == "--revoke-all" {
			n, err := st.RevokeAll()
			if err != nil {
				return fail(err)
			}
			fmt.Fprintf(out, "revoked %d sessions\n", n)
			return 0
		}
		ss, err := st.Sessions()
		if err != nil {
			return fail(err)
		}
		if len(ss) == 0 {
			fmt.Fprintln(out, "no active sessions")
			return 0
		}
		for _, s := range ss {
			fmt.Fprintf(out, "%s  last seen %s  %s\n", s.Created.Local().Format(time.DateTime), s.LastSeen.Local().Format(time.DateTime), s.Agent)
		}
		return 0
	}
	return 2
}

func authStatus(st *auth.Store, credErr error, out io.Writer) int {
	ps, err := st.Passkeys()
	if err != nil {
		return fail(err)
	}
	fmt.Fprintf(out, "passkeys: %d\n", len(ps))
	for _, p := range ps {
		used := "never used"
		if !p.LastUsed.IsZero() {
			used = "last used " + p.LastUsed.Local().Format(time.DateTime)
		}
		fmt.Fprintf(out, "  %s  added %s, %s\n", p.Name, p.Created.Local().Format(time.DateTime), used)
	}
	switch {
	case credErr != nil:
		fmt.Fprintf(out, "totp: unknown (%v)\n", credErr)
	case st.HasTOTP():
		fmt.Fprintln(out, "totp: set")
	default:
		fmt.Fprintln(out, "totp: not set")
	}
	n, err := st.RecoveryLeft()
	if err != nil {
		return fail(err)
	}
	fmt.Fprintf(out, "recovery codes left: %d\n", n)
	ss, err := st.Sessions()
	if err != nil {
		return fail(err)
	}
	fmt.Fprintf(out, "sessions: %d\n", len(ss))
	if until, locked := st.Locked(); locked {
		fmt.Fprintf(out, "login: locked until %s\n", until.Local().Format(time.DateTime))
	} else {
		fmt.Fprintln(out, "login: open")
	}
	return 0
}
