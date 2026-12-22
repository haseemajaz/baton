package dispatch

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// bundleFixture is Baton's repo (main with two commits) and an agent clone
// of it, as the runner makes one.
type bundleFixture struct {
	t                *testing.T
	repo, clone, out string
	parent, start    string
}

func newBundleFixture(t *testing.T) *bundleFixture {
	t.Helper()
	dir := t.TempDir()
	b := &bundleFixture{t: t, repo: filepath.Join(dir, "repo"), clone: filepath.Join(dir, "clone"), out: filepath.Join(dir, "out")}
	if err := os.MkdirAll(b.out, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "init", "-q", "-b", "main", b.repo)
	for _, n := range []string{"a", "b"} {
		if err := os.WriteFile(filepath.Join(b.repo, n), []byte(n+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		git(t, b.repo, "add", "-A")
		git(t, b.repo, "commit", "-q", "-m", n)
	}
	b.start = git(t, b.repo, "rev-parse", "HEAD")
	b.parent = git(t, b.repo, "rev-parse", "HEAD~1")
	git(t, dir, "clone", "-q", "--no-hardlinks", b.repo, b.clone)
	return b
}

// commitOn creates branch at base in the clone with one new commit and
// returns its sha.
func (b *bundleFixture) commitOn(branch, base string) string {
	b.t.Helper()
	git(b.t, b.clone, "checkout", "-q", "-B", branch, base)
	if err := os.WriteFile(filepath.Join(b.clone, "work-"+strings.ReplaceAll(branch, "/", "-")), []byte(base+"\n"), 0o644); err != nil {
		b.t.Fatal(err)
	}
	git(b.t, b.clone, "add", "-A")
	git(b.t, b.clone, "commit", "-q", "-m", "agent work")
	return git(b.t, b.clone, "rev-parse", "HEAD")
}

func (b *bundleFixture) bundle(name string, revs ...string) string {
	b.t.Helper()
	p := filepath.Join(b.out, name+".bundle")
	git(b.t, b.clone, append([]string{"bundle", "create", "-q", p}, revs...)...)
	return p
}

func (b *bundleFixture) refs() string {
	b.t.Helper()
	return git(b.t, b.repo, "for-each-ref", "--format=%(refname) %(objectname)")
}

func TestImportBundle(t *testing.T) {
	ctx := context.Background()
	const branch = "baton/T-1-thing"
	b := newBundleFixture(t)
	head := b.commitOn(branch, b.start)
	before := b.refs()
	got, err := ImportBundle(ctx, nil, b.repo, b.bundle("ok", "refs/heads/"+branch, "^"+b.start), branch, b.start, "r-1-aaaaaa")
	if err != nil || got != head {
		t.Fatalf("import = %s, %v", got, err)
	}
	if git(t, b.repo, "rev-parse", "refs/heads/"+branch) != head {
		t.Fatal("branch not set to the bundle's head")
	}
	if after := b.refs(); after != "refs/heads/"+branch+" "+head+"\n"+before {
		t.Fatalf("refs after import:\n%s\nbefore:\n%s", after, before)
	}

	// A rerun on the same branch fast-forwards it.
	head2 := b.commitOn(branch, head)
	if got, err := ImportBundle(ctx, nil, b.repo, b.bundle("again", "refs/heads/"+branch, "^"+head), branch, head, "r-2-aaaaaa"); err != nil || got != head2 {
		t.Fatalf("rerun import = %s, %v", got, err)
	}
}

func TestImportBundleRefuses(t *testing.T) {
	ctx := context.Background()
	const branch = "baton/T-1-thing"
	for _, tc := range []struct {
		name, want string
		make       func(b *bundleFixture) (bundle, start string)
	}{
		{"another ref besides the branch", "only refs/heads/" + branch, func(b *bundleFixture) (string, string) {
			b.commitOn(branch, b.start)
			git(b.t, b.clone, "commit", "-q", "--allow-empty", "-m", "sneaky main")
			git(b.t, b.clone, "branch", "-f", "main", "HEAD")
			return b.bundle("two", "refs/heads/"+branch, "refs/heads/main", "^"+b.start), b.start
		}},
		{"only another ref", "only refs/heads/" + branch, func(b *bundleFixture) (string, string) {
			b.commitOn("baton/other", b.start)
			return b.bundle("other", "refs/heads/baton/other", "^"+b.start), b.start
		}},
		{"a tag", "only refs/heads/" + branch, func(b *bundleFixture) (string, string) {
			b.commitOn(branch, b.start)
			git(b.t, b.clone, "tag", "v1")
			return b.bundle("tag", "refs/heads/"+branch, "refs/tags/v1", "^"+b.start), b.start
		}},
		{"branch not a descendant of the base", "not a descendant", func(b *bundleFixture) (string, string) {
			b.commitOn(branch, b.parent) // history rewritten below the start
			return b.bundle("rewritten", "refs/heads/"+branch, "^"+b.parent), b.start
		}},
		{"a symlink instead of a file", "not a regular file", func(b *bundleFixture) (string, string) {
			b.commitOn(branch, b.start)
			p := b.bundle("real", "refs/heads/"+branch, "^"+b.start)
			link := filepath.Join(b.out, "link.bundle")
			if err := os.Symlink(p, link); err != nil {
				b.t.Fatal(err)
			}
			return link, b.start
		}},
		{"not a bundle", "bundle", func(b *bundleFixture) (string, string) {
			p := filepath.Join(b.out, "junk.bundle")
			if err := os.WriteFile(p, []byte("junk\n"), 0o644); err != nil {
				b.t.Fatal(err)
			}
			return p, b.start
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newBundleFixture(t)
			before := b.refs()
			bundle, start := tc.make(b)
			_, err := ImportBundle(ctx, nil, b.repo, bundle, branch, start, "r-1-aaaaaa")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			if after := b.refs(); after != before {
				t.Fatalf("refs changed by a refused import:\n%s\nbefore:\n%s", after, before)
			}
		})
	}

	t.Run("branch moved in Baton's repo meanwhile", func(t *testing.T) {
		b := newBundleFixture(t)
		git(t, b.repo, "branch", branch, b.parent) // exists, but not at the start
		before := b.refs()
		b.commitOn(branch, b.start)
		_, err := ImportBundle(ctx, nil, b.repo, b.bundle("moved", "refs/heads/"+branch, "^"+b.start), branch, b.start, "r-1-aaaaaa")
		if err == nil || !strings.Contains(err.Error(), "moved") {
			t.Fatalf("err = %v", err)
		}
		if after := b.refs(); after != before {
			t.Fatalf("refs changed:\n%s", after)
		}
	})
}

// badCommitOn creates branch at base in the clone with one commit git's fsck
// refuses (committer without an email) and returns its sha.
func (b *bundleFixture) badCommitOn(branch, base string) string {
	b.t.Helper()
	tree := git(b.t, b.clone, "rev-parse", base+"^{tree}")
	body := fmt.Sprintf("tree %s\nparent %s\nauthor Agent <a@example.invalid> 1700000000 +0000\ncommitter Agent 1700000000 +0000\n\nbad\n", tree, base)
	cmd := exec.Command("git", "-C", b.clone, "hash-object", "-t", "commit", "--literally", "-w", "--stdin")
	cmd.Stdin = strings.NewReader(body)
	out, err := cmd.Output()
	if err != nil {
		b.t.Fatalf("hash-object: %v", err)
	}
	sha := strings.TrimSpace(string(out))
	git(b.t, b.clone, "update-ref", "refs/heads/"+branch, sha)
	return sha
}

func TestImportBundleRefusesUnsafeFiles(t *testing.T) {
	ctx := context.Background()
	const branch = "baton/T-1-thing"
	for _, tc := range []struct {
		name, want string
		max        int64
		make       func(b *bundleFixture) string
	}{
		{"a FIFO", "not a regular file", maxBundleSize, func(b *bundleFixture) string {
			p := filepath.Join(b.out, "fifo.bundle")
			if err := syscall.Mkfifo(p, 0o600); err != nil {
				b.t.Fatal(err)
			}
			return p
		}},
		{"a directory", "not a regular file", maxBundleSize, func(b *bundleFixture) string {
			p := filepath.Join(b.out, "dir.bundle")
			if err := os.Mkdir(p, 0o700); err != nil {
				b.t.Fatal(err)
			}
			return p
		}},
		{"a symlink to a valid bundle", "not a regular file", maxBundleSize, func(b *bundleFixture) string {
			b.commitOn(branch, b.start)
			p := b.bundle("real", "refs/heads/"+branch, "^"+b.start)
			link := filepath.Join(b.out, "swapped.bundle")
			if err := os.Symlink(p, link); err != nil {
				b.t.Fatal(err)
			}
			return link
		}},
		{"larger than the cap", "too large", 64, func(b *bundleFixture) string {
			b.commitOn(branch, b.start)
			return b.bundle("big", "refs/heads/"+branch, "^"+b.start)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newBundleFixture(t)
			before := b.refs()
			p := tc.make(b)
			done := make(chan error, 1)
			go func() {
				_, err := importBundle(ctx, nil, b.repo, p, branch, b.start, "r-1-aaaaaa", importOpts{maxSize: tc.max})
				done <- err
			}()
			select {
			case err := <-done:
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("err = %v, want %q", err, tc.want)
				}
			case <-time.After(20 * time.Second):
				t.Fatal("import blocked on the file")
			}
			if after := b.refs(); after != before {
				t.Fatalf("refs changed:\n%s", after)
			}
		})
	}
}

func TestImportBundleRefusesMalformedObjects(t *testing.T) {
	ctx := context.Background()
	const branch = "baton/T-1-thing"
	for _, explicit := range []bool{false, true} {
		t.Run(fmt.Sprintf("explicit fsck %v", explicit), func(t *testing.T) {
			if !explicit && !GitChecksBundles(ctx) {
				t.Skip("this git does not check a fetched bundle; Baton then always runs its own check, the other case")
			}
			b := newBundleFixture(t)
			before := b.refs()
			bad := b.badCommitOn(branch, b.start)
			p := b.bundle("bad", "refs/heads/"+branch, "^"+b.start)
			_, err := importBundle(ctx, nil, b.repo, p, branch, b.start, "r-1-aaaaaa",
				importOpts{maxSize: maxBundleSize, explicitFsck: func(context.Context) bool { return explicit }})
			if err == nil || !strings.Contains(err.Error(), "missingEmail") {
				t.Fatalf("err = %v, want an fsck refusal", err)
			}
			if after := b.refs(); after != before {
				t.Fatalf("refs changed:\n%s", after)
			}
			if exec.Command("git", "-C", b.repo, "cat-file", "-e", bad).Run() == nil {
				t.Fatal("the malformed commit reached Baton's object store")
			}
		})
	}
	t.Run("explicit fsck passes a good bundle", func(t *testing.T) {
		b := newBundleFixture(t)
		head := b.commitOn(branch, b.start)
		p := b.bundle("good", "refs/heads/"+branch, "^"+b.start)
		got, err := importBundle(ctx, nil, b.repo, p, branch, b.start, "r-1-aaaaaa",
			importOpts{maxSize: maxBundleSize, explicitFsck: func(context.Context) bool { return true }})
		if err != nil || got != head {
			t.Fatalf("import = %s, %v", got, err)
		}
	})
}

func TestImportBundleReadsAPrivateCopy(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	const branch = "baton/T-1-thing"
	b := newBundleFixture(t)
	head := b.commitOn(branch, b.start)
	p := b.bundle("ok", "refs/heads/"+branch, "^"+b.start)
	if got, err := ImportBundle(context.Background(), nil, b.repo, p, branch, b.start, "r-1-aaaaaa"); err != nil || got != head {
		t.Fatalf("import = %s, %v", got, err)
	}
	if ents, _ := os.ReadDir(tmp); len(ents) != 0 {
		t.Fatalf("the private copy was left behind: %v", ents)
	}
}

func TestGitVersionAtLeast(t *testing.T) {
	for _, tc := range []struct {
		out  string
		want bool
	}{
		{"git version 2.53.0", true}, {"git version 2.46.0", true}, {"git version 2.54.0 (Apple Git-157)", true},
		{"git version 3.0.1", true}, {"git version 2.45.2", false}, {"git version 2.43.0", false}, {"junk", false},
	} {
		if got := gitVersionAtLeast(tc.out, 2, 46); got != tc.want {
			t.Errorf("%q: got %v", tc.out, got)
		}
	}
}
