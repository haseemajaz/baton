// Package gomodcache fills a shared Go module download cache for the agents of the server role
// (T-106). An agent's only way out is the egress proxy, and proxy.golang.org redirects large modules
// to storage.googleapis.com, a host that also takes anyone's uploads and so stays off the allowlist.
// Baton, which has the network, downloads the modules a project's reviewed base commit names; the
// agents read them as a file:// module proxy and can write none of it.
package gomodcache

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"baton/internal/gitenv"
	"baton/internal/safego"
)

const (
	// maxModules bounds the go.mod files of one repository, maxFile one go.mod or go.sum.
	maxModules = 40
	maxFile    = 4 << 20
	// upstream is the only place modules come from: no "direct", so Baton never starts a version
	// control tool for a name a repository wrote.
	upstream = "https://proxy.golang.org"
)

// DefaultTimeout bounds one Fill.
const DefaultTimeout = 5 * time.Minute

// Dir is the cache of the server whose project repos are in reposDir ("" = none): its sibling
// "gomod", so Baton and the runner agree on it without a setting.
func Dir(reposDir string) string {
	if reposDir == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(filepath.Clean(reposDir)), "gomod")
}

// AgentProxy is the GOPROXY of an agent run: the public proxy first, because only it knows the newest
// versions, then the cache for what the egress proxy does not let through ("|" goes on after any
// error, a refused redirect included), then Go's own default.
func AgentProxy(dir string) string {
	return upstream + "|file://" + filepath.ToSlash(filepath.Join(dir, "cache", "download")) + ",direct"
}

// Cache downloads modules into Dir, one Fill at a time.
type Cache struct {
	// Dir is the module cache (GOMODCACHE of the downloads). bootstrap.sh makes it.
	Dir string
	// Group is a directory whose group may read the cache (the repos dir: the agents' group).
	Group string
	// Go is the go command ("" = from PATH). Proxy and SumDB replace the upstream in tests.
	Go, Proxy, SumDB string
	// FreePct is the free disk space in percent below which nothing is downloaded (0 = DefaultFreePct).
	FreePct float64
	// Timeout bounds one download (0 = DefaultTimeout); waiting for another run's download is extra.
	Timeout time.Duration
	// free and now replace the disk and the clock in tests.
	free func(string) (float64, error)
	now  func() time.Time

	once sync.Once
	slot chan struct{}        // holds one token while a download runs
	mu   sync.Mutex           // guards done
	done map[string]time.Time // set of module files -> zero (all fetched) or when to try again
}

const (
	// DefaultFreePct keeps room for Baton's database and backups, which share the disk.
	DefaultFreePct = 15
	// retryAfter spares every run of a project the wait for modules that just failed.
	retryAfter = 30 * time.Minute
)

// Fill downloads every module that the go.mod files of commit sha in repo need and reports how many
// go.mod files it read (0 when there is nothing new to fetch). The go command sees only go.mod and
// go.sum in an empty folder, never the repository: it verifies checksums, runs no code of a module and
// fetches no other toolchain. One module that cannot be fetched does not stop the others.
func (c *Cache) Fill(ctx context.Context, repo, sha string) (int, error) {
	files, err := moduleFiles(ctx, repo, sha)
	if err != nil || len(files) == 0 {
		return 0, err
	}
	key := ""
	for _, f := range files {
		key += f.oid + " " + f.name + "\n"
	}
	if c.settled(key) {
		return 0, nil
	}
	// One download at a time; a run whose modules are there already never waits for it.
	c.once.Do(func() { c.slot = make(chan struct{}, 1) })
	select {
	case c.slot <- struct{}{}:
		defer func() { <-c.slot }()
	case <-ctx.Done():
		return 0, ctx.Err()
	}
	if c.settled(key) { // fetched while this run waited
		return 0, nil
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	limit := c.Timeout
	if limit == 0 {
		limit = DefaultTimeout
	}
	dl, cancel := context.WithTimeout(ctx, limit) // the wait above does not count
	defer cancel()
	n, tried, err := c.fill(dl, repo, files)
	switch {
	case err == nil:
		c.settle(key, time.Time{})
	case tried && ctx.Err() == nil: // a setup error (no folder yet) is looked at again by the next run
		c.settle(key, c.clock().Add(retryAfter))
	}
	return n, err
}

func (c *Cache) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

// settled reports that nothing is to be done for key now: all fetched, or failed a short while ago.
func (c *Cache) settled(key string) bool {
	c.mu.Lock()
	until, ok := c.done[key]
	c.mu.Unlock()
	switch {
	case !ok:
		return false
	case until.IsZero():
		return c.filled()
	case c.clock().Before(until):
		slog.Info("Go modules not fetched again yet after a failure", "until", until.Format(time.RFC3339))
		return true
	}
	return false
}

func (c *Cache) settle(key string, until time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.done == nil {
		c.done = map[string]time.Time{}
	}
	c.done[key] = until
}

func (c *Cache) filled() bool {
	_, err := os.Stat(filepath.Join(c.Dir, "cache", "download"))
	return err == nil
}

// fill downloads what files need; tried reports that a download was at least started.
func (c *Cache) fill(ctx context.Context, repo string, files []moduleFile) (n int, tried bool, err error) {
	bin := c.Go
	if bin == "" {
		var err error
		if bin, err = exec.LookPath("go"); err != nil {
			return 0, false, err
		}
	}
	if err := c.checkDir(); err != nil {
		return 0, false, err
	}
	tmp, err := os.MkdirTemp("", "baton-gomod-")
	if err != nil {
		return 0, false, err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	src := filepath.Join(tmp, "src")
	if err := os.Mkdir(src, 0o700); err != nil {
		return 0, false, err
	}
	// A git tree can hold names such as "..": the root keeps every write below src.
	root, err := os.OpenRoot(src)
	if err != nil {
		return 0, false, err
	}
	defer func() { _ = root.Close() }()
	var mods []string
	for _, f := range files {
		b, err := gitOut(ctx, repo, "cat-file", "blob", f.oid)
		if err != nil {
			return 0, false, err
		}
		p := filepath.FromSlash(f.name)
		if err := root.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			return 0, false, err
		}
		if err := root.WriteFile(p, []byte(b), 0o600); err != nil {
			return 0, false, err
		}
		if path.Base(f.name) == "go.mod" {
			mods = append(mods, filepath.Dir(p))
		}
	}
	// Agents read only the downloads; the unpacked copies would double the size.
	defer c.dropUnpacked()
	var errs []error
	for _, dir := range mods {
		if err := c.download(ctx, bin, tmp, filepath.Join(src, dir)); err != nil {
			errs = append(errs, fmt.Errorf("go mod download in %s: %w", dir, err))
			if errors.Is(err, errDisk) || ctx.Err() != nil {
				break
			}
		}
	}
	return len(mods), true, errors.Join(errs...)
}

var errDisk = errors.New("too little free disk space")

// download runs one go mod download and ends it when the disk fills up meanwhile.
func (c *Cache) download(ctx context.Context, bin, tmp, dir string) error {
	if c.low() {
		return errDisk
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	cmd := exec.CommandContext(ctx, bin, "mod", "download")
	cmd.Dir, cmd.Env, cmd.WaitDelay = dir, c.env(tmp), 5*time.Second
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		return err
	}
	stop := make(chan struct{})
	safego.Go("Go modules disk watch", func() {
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				if c.low() {
					cancel(errDisk)
					return
				}
			}
		}
	})
	err := cmd.Wait()
	close(stop)
	if err != nil && errors.Is(context.Cause(ctx), errDisk) {
		return errDisk
	}
	if err != nil {
		return fmt.Errorf("%w: %s", err, short(out.String()))
	}
	return nil
}

func (c *Cache) low() bool {
	free := c.free
	if free == nil {
		free = diskFreePct
	}
	limit := c.FreePct
	if limit == 0 {
		limit = DefaultFreePct
	}
	pct, err := free(c.Dir)
	return err == nil && pct < limit
}

func diskFreePct(p string) (float64, error) {
	var fs syscall.Statfs_t
	if err := syscall.Statfs(p, &fs); err != nil {
		return 0, err
	}
	if fs.Blocks == 0 {
		return 100, nil
	}
	return float64(fs.Bavail) / float64(fs.Blocks) * 100, nil
}

// dropUnpacked removes the modules go unpacked beside the downloads.
func (c *Cache) dropUnpacked() {
	es, err := os.ReadDir(c.Dir)
	if err != nil {
		return
	}
	for _, e := range es {
		if e.Name() != "cache" {
			_ = os.RemoveAll(filepath.Join(c.Dir, e.Name()))
		}
	}
}

// env is the go command's whole environment: none of Baton's own variables.
func (c *Cache) env(tmp string) []string {
	proxy := c.Proxy
	if proxy == "" {
		proxy = upstream
	}
	env := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + tmp, "TMPDIR=" + tmp, "GOENV=off", "GOWORK=off", "GOFLAGS=-modcacherw",
		"GOTOOLCHAIN=local", "GOPATH=" + filepath.Join(tmp, "go"), "GOCACHE=" + filepath.Join(tmp, "build"),
		"GOMODCACHE=" + c.Dir, "GOPROXY=" + proxy, "GOTELEMETRY=off"}
	if c.SumDB != "" {
		env = append(env, "GOSUMDB="+c.SumDB)
	}
	return env
}

// checkDir wants the cache as bootstrap.sh makes it: a directory with the agents' group and the setgid
// bit, so that what go writes there is readable for agents, and closed to everyone else. Baton cannot
// set that bit itself: its unit has RestrictSUIDSGID.
func (c *Cache) checkDir() error {
	bad := func(why string) error { return fmt.Errorf("%s %s; run deploy/bootstrap.sh", c.Dir, why) }
	fi, err := os.Lstat(c.Dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return bad("is missing")
	case err != nil:
		return err
	case !fi.IsDir():
		return bad("is not a directory")
	case fi.Mode()&fs.ModeSetgid == 0 || fi.Mode().Perm()&0o027 != 0:
		return bad("must be mode 2750")
	}
	g, err := os.Stat(c.Group)
	if err != nil {
		return err
	}
	a, ok1 := fi.Sys().(*syscall.Stat_t)
	b, ok2 := g.Sys().(*syscall.Stat_t)
	if !ok1 || !ok2 || a.Gid != b.Gid {
		return bad("must have the group of " + c.Group)
	}
	return nil
}

type moduleFile struct{ name, oid string }

// moduleFiles lists the go.mod files of a commit and their go.sum: regular files of a sane size and a
// plain name, not in vendored, test or dependency folders.
func moduleFiles(ctx context.Context, repo, sha string) ([]moduleFile, error) {
	out, err := gitOut(ctx, repo, "ls-tree", "-r", "-l", "-z", "--full-tree", sha)
	if err != nil {
		return nil, err
	}
	var files []moduleFile
	n := 0
	for _, e := range strings.Split(out, "\x00") {
		meta, name, ok := strings.Cut(e, "\t")
		base := path.Base(name)
		if !ok || base != "go.mod" && base != "go.sum" || skipped(name) {
			continue
		}
		if !filepath.IsLocal(name) || path.Clean(name) != name {
			return nil, fmt.Errorf("refused path %q in the commit", name)
		}
		f := strings.Fields(meta) // mode, type, object, size
		if len(f) != 4 || f[0] != "100644" && f[0] != "100755" {
			continue
		}
		size, err := strconv.ParseInt(f[3], 10, 64)
		if err != nil || size > maxFile {
			return nil, fmt.Errorf("%s is too large", name)
		}
		if base == "go.mod" {
			if n++; n > maxModules {
				return nil, fmt.Errorf("more than %d go.mod files", maxModules)
			}
		}
		files = append(files, moduleFile{name: name, oid: f[2]})
	}
	if n == 0 {
		return nil, nil
	}
	return files, nil
}

func skipped(name string) bool {
	for _, d := range strings.Split(path.Dir(name), "/") {
		if d == "vendor" || d == "node_modules" || d == "testdata" {
			return true
		}
	}
	return false
}

func gitOut(ctx context.Context, repo string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", repo}, args...)...)
	cmd.Env = gitenv.Environ()
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return string(out), nil
}

// short is a command's output on one line, its end when it is long.
func short(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > 600 {
		s = "..." + string(r[len(r)-600:])
	}
	return s
}
