// Package brain reads and writes the owner's Obsidian-style Markdown vault (the "brain") with
// rules other vault tools can share, so they can write the same notes concurrently: a per-file
// flock in a shared lock directory (config brain_lock_dir) keyed by the lock name below, atomic
// temp-file + rename, no writes into 09_Archive/ or _brain/state/, and no write while an iCloud
// conflict copy of the note exists.
package brain

import (
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"baton/internal/config"
)

// Errors returned by vault operations. Callers test them with errors.Is.
var (
	ErrArchive        = errors.New("brain: 09_Archive is read-only")
	ErrConflictCopy   = errors.New("brain: iCloud conflict copy exists; ask the owner to resolve it first")
	ErrOutsideVault   = errors.New("brain: path escapes the vault")
	ErrReadOnly       = errors.New("brain: read-only area")
	ErrExists         = errors.New("brain: note already exists")
	ErrInvalid        = errors.New("brain: invalid argument")
	ErrBadFrontmatter = errors.New("brain: frontmatter is not simple YAML; ask the owner to fix it in Obsidian first")
	// ErrNoVault: the vault folder does not exist. Baton never creates a vault root (a wrong or unmounted
	// vault_path would otherwise grow a second, empty brain); only folders below an existing root.
	ErrNoVault = errors.New("brain: the vault folder does not exist; check vault_path")
)

const (
	archiveDir = "09_Archive"
	stateDir   = "_brain/state"
	client     = "baton"
)

// Vault is the Obsidian vault at Root. LockDir holds the flock files shared with the brain MCP server.
type Vault struct {
	Root, LockDir string

	now func() time.Time // nil = time.Now; tests pin the clock
}

// Open returns the vault at root with the shared lock dir (config brain_lock_dir).
func Open(root, lockDir string) Vault {
	return Vault{Root: config.Expand(root), LockDir: config.Expand(lockDir)}
}

func (v Vault) clock() time.Time {
	if v.now != nil {
		return v.now()
	}
	return time.Now()
}

func (v Vault) today() string { return v.clock().Format(time.DateOnly) }

// notePath mirrors the brain's note_path: trims and adds ".md" when missing.
func notePath(rel string) (string, error) {
	rel = strings.TrimSpace(rel)
	if rel == "" {
		return "", fmt.Errorf("%w: path is required", ErrInvalid)
	}
	if !strings.HasSuffix(rel, ".md") {
		rel += ".md"
	}
	return rel, nil
}

// resolve maps a vault-relative path to an absolute path with symlinks resolved (like Python's
// Path.resolve(strict=False)) and returns it with its resolved vault-relative form. Absolute paths,
// any ".." component and symlinks leading outside the vault are refused.
func (v Vault) resolve(rel string) (abs, clean string, err error) {
	if strings.ContainsRune(rel, 0) {
		return "", "", fmt.Errorf("%w: NUL in path", ErrInvalid)
	}
	rel = strings.TrimSpace(rel)
	if rel == "" {
		return "", "", fmt.Errorf("%w: empty path", ErrInvalid)
	}
	slash := filepath.ToSlash(rel)
	if filepath.IsAbs(rel) || strings.HasPrefix(slash, "/") {
		return "", "", fmt.Errorf("%w: %s (absolute paths are not accepted)", ErrOutsideVault, rel)
	}
	for _, c := range strings.Split(slash, "/") {
		if c == ".." {
			return "", "", fmt.Errorf("%w: %s", ErrOutsideVault, rel)
		}
	}
	lex := path.Clean(slash)
	if lex == "." {
		return "", "", fmt.Errorf("%w: %s", ErrInvalid, rel)
	}
	root, err := filepath.EvalSymlinks(v.Root)
	if err != nil {
		return "", "", fmt.Errorf("brain: vault not found: %w", err)
	}
	if root, err = filepath.Abs(root); err != nil {
		return "", "", err
	}
	abs = realPath(filepath.Join(root, filepath.FromSlash(lex)))
	r, err := filepath.Rel(root, abs)
	if err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) || filepath.IsAbs(r) {
		return "", "", fmt.Errorf("%w: %s", ErrOutsideVault, rel)
	}
	return abs, filepath.ToSlash(r), nil
}

// File returns the file of a vault-relative path under Root as configured (symlinks not
// resolved), cleaned the way the vault cleans it; it refuses what resolve refuses. For telling
// a reader where a note lives, e.g. an agent that reads the vault without the brain MCP.
func (v Vault) File(rel string) (string, error) {
	if _, _, err := v.resolve(rel); err != nil {
		return "", err
	}
	return filepath.Join(v.Root, filepath.FromSlash(path.Clean(filepath.ToSlash(strings.TrimSpace(rel))))), nil
}

// writable resolves rel and refuses the archive and the brain's state dir. Both the path as given
// and the symlink-resolved path are checked; the comparison is case-insensitive because APFS is.
func (v Vault) writable(rel string) (string, error) {
	if err := guard(path.Clean(filepath.ToSlash(strings.TrimSpace(rel)))); err != nil {
		return "", err
	}
	abs, clean, err := v.resolve(rel)
	if err != nil {
		return "", err
	}
	if err := guard(clean); err != nil {
		return "", err
	}
	return abs, nil
}

func guard(rel string) error {
	r := strings.ToLower(strings.TrimPrefix(rel, "./"))
	first, _, _ := strings.Cut(r, "/")
	if first == strings.ToLower(archiveDir) {
		return fmt.Errorf("%w: %s", ErrArchive, rel)
	}
	if st := strings.ToLower(stateDir); r == st || strings.HasPrefix(r, st+"/") {
		return fmt.Errorf("%w: %s", ErrReadOnly, rel)
	}
	return nil
}

// realPath resolves symlinks in the longest existing prefix of p and appends the rest, like
// Python's Path.resolve(strict=False). p must be absolute.
func realPath(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	dir := filepath.Dir(p)
	if dir == p {
		return p
	}
	return filepath.Join(realPath(dir), filepath.Base(p))
}

// casefold approximates Python's str.casefold for lock names. Go's standard library has no full
// Unicode case folding (golang.org/x/text is not an approved dependency), so this is
// strings.ToLower plus the foldings where casefold differs from lower in practice for file names
// (ß/ẞ -> ss, final sigma). For ASCII and Czech paths, which is what the vault holds, it is identical.
func casefold(s string) string {
	s = strings.ToLower(s)
	if strings.ContainsAny(s, "ßς") {
		s = strings.NewReplacer("ß", "ss", "ς", "σ").Replace(s)
	}
	return s
}

// lockName is the brain's lock_name: sha1 hex of the case-folded resolved absolute path + ".lock".
func lockName(resolved string) string {
	sum := sha1.Sum([]byte(casefold(resolved)))
	return hex.EncodeToString(sum[:]) + ".lock"
}

// locked runs fn while holding the brain's exclusive flock for the resolved path abs.
func (v Vault) locked(abs string, fn func() error) error {
	if v.LockDir == "" {
		return fmt.Errorf("%w: no lock dir", ErrInvalid)
	}
	if fi, err := os.Stat(v.Root); err != nil || !fi.IsDir() {
		return fmt.Errorf("%w: %s", ErrNoVault, v.Root)
	}
	if err := os.MkdirAll(v.LockDir, 0o755); err != nil {
		return err
	}
	unlock, err := lockFile(filepath.Join(v.LockDir, lockName(abs)))
	if err != nil {
		return fmt.Errorf("brain: lock %s: %w", abs, err)
	}
	defer unlock()
	return fn()
}

// conflictCopies lists conflict copies of abs next to it: iCloud's "<stem> <digits><ext>" and
// Syncthing's "<stem>.sync-conflict-<date>-<time>[-<id>]<ext>". The name match is
// case-insensitive (stricter than the brain's exact match; APFS is case-insensitive).
func conflictCopies(abs string) ([]string, error) {
	entries, err := os.ReadDir(filepath.Dir(abs))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	base := filepath.Base(abs)
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	var out []string
	for _, e := range entries {
		if isConflictName(e.Name(), stem, ext) || isSyncthingConflictOf(e.Name(), stem, ext) {
			out = append(out, e.Name())
		}
	}
	return out, nil
}

func isConflictName(name, stem, ext string) bool {
	if len(name) < len(stem)+len(ext)+2 || !strings.EqualFold(name[:len(stem)], stem) || name[len(stem)] != ' ' {
		return false
	}
	rest := name[len(stem)+1:]
	if !strings.EqualFold(rest[len(rest)-len(ext):], ext) {
		return false
	}
	digits := rest[:len(rest)-len(ext)]
	for _, c := range digits {
		if c < '0' || c > '9' {
			return false
		}
	}
	return digits != ""
}

// isSyncthingConflictOf reports whether name is a Syncthing conflict file of
// stem+ext: "<stem>.sync-conflict-<8 digits>-<6 digits>[-<id>]<ext>".
func isSyncthingConflictOf(name, stem, ext string) bool {
	const marker = ".sync-conflict-"
	if len(name) <= len(stem)+len(marker)+len(ext) || !strings.EqualFold(name[:len(stem)], stem) ||
		!strings.EqualFold(name[len(name)-len(ext):], ext) {
		return false
	}
	return syncthingConflictRE.MatchString(name[:len(name)-len(ext)]+".md") &&
		strings.EqualFold(name[len(stem):len(stem)+len(marker)], marker)
}

// writeAtomic replaces abs with data via a temp file in the same dir + rename. It refuses (writing
// nothing) when an iCloud conflict copy exists. Callers doing read-modify-write hold v.locked(abs).
func writeAtomic(abs string, data []byte) (err error) {
	copies, err := conflictCopies(abs)
	if err != nil {
		return err
	}
	if len(copies) > 0 {
		return fmt.Errorf("%w: %s (next to %s)", ErrConflictCopy, strings.Join(copies, ", "), filepath.Base(abs))
	}
	mode := fs.FileMode(0o644)
	if st, err := os.Stat(abs); err == nil {
		mode = st.Mode().Perm()
	}
	dir := filepath.Dir(abs)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, "."+filepath.Base(abs)+".*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() {
		if err != nil {
			_ = os.Remove(tmp)
		}
	}()
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmp, mode)
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp, abs)
}

// Frontmatter handling. The brain round-trips frontmatter through PyYAML; baton has no YAML library,
// so it edits the block as text: only the top-level `updated:` key is replaced or appended, other
// keys keep their order and formatting.

var fmRE = regexp.MustCompile(`(?s)\A---\n(.*?)\n---\n?`)

// frontmatter returns the inner block's byte range [start,end) and the body start, or ok=false.
func frontmatter(text string) (start, end, body int, ok bool) {
	m := fmRE.FindStringSubmatchIndex(text)
	if m == nil {
		return 0, 0, 0, false
	}
	return m[2], m[3], m[1], true
}

var (
	fmKeyRE     = regexp.MustCompile(`^(?:[^\s:#'"\-?][^:]*|"[^"]*"|'[^']*')[ \t]*:(?:[ \t]|$)`)
	fmUpdatedRE = regexp.MustCompile(`^updated[ \t]*:`)
)

// checkFrontmatter refuses blocks that are not a plain key/value mapping (the brain refuses
// unparsable frontmatter on writes; this is a conservative line-level approximation).
func checkFrontmatter(inner string) error {
	for _, line := range strings.Split(inner, "\n") {
		t := strings.TrimRight(line, " \t\r")
		switch {
		case t == "", strings.HasPrefix(t, "#"), t[0] == ' ' || t[0] == '\t', strings.HasPrefix(t, "- "), t == "-":
		case fmKeyRE.MatchString(t):
		default:
			return fmt.Errorf("%w: line %q", ErrBadFrontmatter, line)
		}
	}
	return nil
}

// setUpdated sets `updated: date` in the inner frontmatter text, replacing the existing top-level
// key (and any indented continuation lines) or appending it as the last key.
func setUpdated(inner, date string) string {
	lines := strings.Split(inner, "\n")
	for i, line := range lines {
		if !fmUpdatedRE.MatchString(line) {
			continue
		}
		j := i + 1
		for j < len(lines) && lines[j] != "" && (lines[j][0] == ' ' || lines[j][0] == '\t') {
			j++
		}
		out := append(lines[:i:i], "updated: "+date)
		return strings.Join(append(out, lines[j:]...), "\n")
	}
	return inner + "\nupdated: " + date
}

// fmValue returns the scalar value of a top-level key, unquoted and without a trailing comment.
func fmValue(inner, key string) string {
	for _, line := range strings.Split(inner, "\n") {
		k, val, ok := strings.Cut(line, ":")
		if !ok || strings.TrimSpace(k) != key || k != strings.TrimLeft(k, " \t") {
			continue
		}
		val = strings.TrimSpace(val)
		if len(val) >= 2 && (val[0] == '\'' || val[0] == '"') {
			if i := strings.IndexByte(val[1:], val[0]); i >= 0 {
				return val[1 : i+1]
			}
		}
		if i := strings.Index(val, " #"); i >= 0 {
			val = strings.TrimSpace(val[:i])
		}
		return val
	}
	return ""
}

var (
	yamlPlainRE  = regexp.MustCompile(`^[\p{L}\p{N}][\p{L}\p{N} _.,()/&+'-]*$`)
	yamlSpecials = map[string]bool{"true": true, "false": true, "yes": true, "no": true, "on": true, "off": true,
		"y": true, "n": true, "null": true, "~": true}
	dateLikeRE = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}`)
)

// yamlScalar renders s as a YAML scalar: plain when that is unambiguous, otherwise single-quoted.
// flow=true is for values inside a flow sequence (`[a, b]`), where commas need quoting.
func yamlScalar(s string, flow bool) string {
	plain := yamlPlainRE.MatchString(s) && !strings.HasSuffix(s, " ") &&
		!yamlSpecials[strings.ToLower(s)] && !dateLikeRE.MatchString(s) && !looksNumeric(s) &&
		(!flow || !strings.Contains(s, ","))
	if plain {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

var numericRE = regexp.MustCompile(`^[-+]?(?:[0-9][0-9_]*(?:\.[0-9_]*)?(?:[eE][-+]?[0-9]+)?|0x[0-9a-fA-F_]+|0o[0-7_]+)$`)

func looksNumeric(s string) bool { return numericRE.MatchString(s) }

// oneLine collapses whitespace like the brain's one_line.
func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }
