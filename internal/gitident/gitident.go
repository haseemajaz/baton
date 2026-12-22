// Package gitident resolves the identity Baton commits with in a project repo.
//
// Baton makes merge commits, bookkeeping commits and the runner's agent
// commits itself. On the server there is no global git config, so git would
// try to guess an identity from the host name and fail or, worse, author
// commits as "baton@host.(none)". The identity is therefore resolved here, in
// one place, and passed to every git invocation as `-c user.name=...
// -c user.email=...` (never written to the repo config).
package gitident

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"baton/internal/config"
	"baton/internal/gitenv"
)

// ErrNoIdentity means neither the repo nor the config names an identity.
var ErrNoIdentity = errors.New("gitident: no git identity")

// configTimeout bounds one `git config` read.
const configTimeout = 5 * time.Second

// Identity is the author and committer of a commit.
type Identity struct{ Name, Email string }

// Args returns the `-c` options that give a git command this identity.
func (i Identity) Args() []string {
	return []string{"-c", "user.name=" + i.Name, "-c", "user.email=" + i.Email}
}

// Matches reports whether the project path belongs to the project called match (a name from a
// [[git.name_rule]]). Decided per path component, without case:
//   - a component equal to match (a directory of that name), or
//   - the owner of a server clone: the last component is "owner@name" and the owner is match
//     (/srv/baton/repos/acme@api), or
//   - the repo name (last component, without "owner@") is match or starts with match and a
//     separator - or _ or . (acme-licensing, acme_landing).
//
// A bare prefix is not enough: AcmeArchive-notes and /srv/x/Acme2 do not match "acme".
func Matches(match, path string) bool {
	match = strings.ToLower(strings.TrimSpace(match))
	if match == "" {
		return false
	}
	comps := strings.FieldsFunc(filepath.ToSlash(path), func(r rune) bool { return r == '/' })
	for _, c := range comps {
		if strings.ToLower(c) == match {
			return true
		}
	}
	if len(comps) == 0 {
		return false
	}
	name := strings.ToLower(comps[len(comps)-1])
	if owner, repo, ok := strings.Cut(name, "@"); ok {
		if owner == match {
			return true
		}
		name = repo
	}
	rest, ok := strings.CutPrefix(name, match)
	return ok && (rest == "" || strings.ContainsRune("-_.", rune(rest[0])))
}

// Resolve returns the identity for commits in the repo at dir: the repo's
// effective user.name and user.email when both are set, otherwise cfg's
// default. The first [[git.name_rule]] that matches the repo forces the name. When no identity
// can be resolved the error names the config keys; git never auto-detects.
func Resolve(ctx context.Context, cfg config.GitCfg, dir string) (Identity, error) {
	return ResolveWith(ctx, cfg, dir, repoConfig)
}

// ResolveWith is Resolve with a custom reader of the repo's effective config
// (tests); get returns "" for an unset key.
func ResolveWith(ctx context.Context, cfg config.GitCfg, dir string, get func(ctx context.Context, dir, key string) (string, error)) (Identity, error) {
	name, err := get(ctx, dir, "user.name")
	if err != nil {
		return Identity{}, err
	}
	email, err := get(ctx, dir, "user.email")
	if err != nil {
		return Identity{}, err
	}
	// Only the repo's config files and cfg are consulted. git itself lets the
	// GIT_AUTHOR_*, GIT_COMMITTER_* and EMAIL environment variables override
	// the -c options this identity is passed as; Baton's environment has none
	// of them on the server, and they are not read here.
	id := Identity{Name: strings.TrimSpace(name), Email: strings.TrimSpace(email)}
	if id.Name == "" || id.Email == "" {
		id = Identity{Name: strings.TrimSpace(cfg.Name), Email: strings.TrimSpace(cfg.Email)}
	}
	for _, r := range cfg.NameRules {
		if Matches(r.Match, dir) {
			id.Name = strings.TrimSpace(r.Name)
			break
		}
	}
	if id.Name == "" || id.Email == "" {
		return Identity{}, fmt.Errorf("%w for %s: set user.name and user.email in the repo, or [git] name and email in the Baton config", ErrNoIdentity, dir)
	}
	return id, nil
}

// repoConfig reads the effective value of key in the repo at dir.
func repoConfig(ctx context.Context, dir, key string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, configTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "config", "--get", key)
	cmd.Env = gitenv.Environ()
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && ee.ExitCode() == 1 && ctx.Err() == nil {
			return "", nil // unset
		}
		return "", fmt.Errorf("gitident: read %s in %s: %w", key, dir, err)
	}
	return strings.TrimSpace(string(out)), nil
}
