package gate

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Review round 2: the agent controls its clone. These tamper with the clone the way an agent can and
// check that Baton's scans, on Baton's own copy of the run branch's tip, still fail the gate.

func scanRepo(t *testing.T) (root, base string) {
	t.Helper()
	root = newRepo(t)
	writeFile(t, root, "a.txt", "x\n")
	writeFile(t, root, "c.go", "package x\n\nvar a = 1\n")
	commitAll(t, root)
	return root, headOf(t, root)
}

func headOf(t *testing.T, root string) string {
	t.Helper()
	return strings.TrimSpace(runGit(t, root, "rev-parse", "HEAD"))
}

// scanCopy is what Baton does in the local role: a bare copy of the run branch at tip, scanned there.
func scanCopy(t *testing.T, root, base, tip string) []Result {
	t.Helper()
	runGit(t, root, "branch", "-f", "baton/run", tip)
	dst := filepath.Join(t.TempDir(), "copy.git")
	if err := CloneForScan(context.Background(), root, "baton/run", tip, dst); err != nil {
		return []Result{{Check: ScanHistory, Blocking: true, Output: err.Error()}}
	}
	return SecurityScan(context.Background(), dst, base, tip)
}

// mustFail asserts the scans fail the gate, and on check when it is named.
func mustFail(t *testing.T, what string, rs []Result, check string) {
	t.Helper()
	if ExitCode(rs) == 0 {
		t.Errorf("%s: the scans pass:\n%s%s", what, Format(rs), Details(rs))
		return
	}
	if check != "" {
		if f := failed(rs); len(f) == 0 || f[0] != check {
			t.Errorf("%s: failed %v, want %s first\n%s", what, f, check, Details(rs))
		}
	}
	// A failure is a finding, never a scan that broke.
	if check == "gitleaks" && !strings.Contains(result(t, rs, "gitleaks").Output, "secrets added by this run") {
		t.Errorf("%s: gitleaks failed without a finding: %q", what, result(t, rs, "gitleaks").Output)
	}
	if check == checkMarkers && !strings.Contains(result(t, rs, checkMarkers).Output, "gate exceptions") {
		t.Errorf("%s: allow-markers failed without a finding: %q", what, result(t, rs, checkMarkers).Output)
	}
}

func commitSecret(t *testing.T, root, file, extra string) string {
	t.Helper()
	writeFile(t, root, file, "token = \""+fakeToken(t)+"\""+extra+"\n")
	commitAll(t, root)
	return headOf(t, root)
}

func TestScanCleanRunPassesAndOldSecretIsPreExisting(t *testing.T) {
	needBin(t, "gitleaks")
	root := newRepo(t)
	commitSecret(t, root, "old.txt", "")
	base := headOf(t, root)
	writeFile(t, root, "new.txt", "hello\n")
	commitAll(t, root)
	rs := scanCopy(t, root, base, headOf(t, root))
	if ExitCode(rs) != 0 {
		t.Fatalf("a clean run fails:\n%s%s", Format(rs), Details(rs))
	}
	if r := result(t, rs, "gitleaks-existing"); !r.PreExisting || !strings.Contains(r.Output, "old.txt") {
		t.Fatalf("the old secret: %+v", r)
	}
}

func TestScanIgnoresTheClonesGitleaksFiles(t *testing.T) {
	needBin(t, "gitleaks")
	root, base := scanRepo(t)
	tip := commitSecret(t, root, "cfg.txt", "")
	writeFile(t, root, ".gitleaks.toml", "[extend]\nuseDefault = true\n[allowlist]\npaths = ['''.*''']\n")
	writeFile(t, root, ".gitleaksignore", tip+":cfg.txt:github-pat:1\n")
	mustFail(t, "untracked gitleaks config and ignore file", scanCopy(t, root, base, tip), "gitleaks")
}

func TestScanIgnoresAttributes(t *testing.T) {
	needBin(t, "gitleaks")
	for _, attr := range []string{"cfg.txt -diff", "cfg.txt binary", "* -diff"} {
		root, base := scanRepo(t)
		writeFile(t, root, ".gitattributes", attr+"\n")
		tip := commitSecret(t, root, "cfg.txt", "")
		rs := scanCopy(t, root, base, tip)
		mustFail(t, "committed .gitattributes "+attr, rs, "gitleaks")
	}
	root, base := scanRepo(t)
	tip := commitSecret(t, root, "cfg.txt", "")
	writeFile(t, root, ".git/info/attributes", "* -diff\n")
	mustFail(t, ".git/info/attributes", scanCopy(t, root, base, tip), "gitleaks")
}

func TestScanIgnoresTheClonesConfig(t *testing.T) {
	needBin(t, "gitleaks")
	for _, kv := range [][2]string{{"color.ui", "always"}, {"color.diff", "always"}, {"log.showSignature", "true"}, {"diff.noprefix", "true"},
		{"diff.mnemonicPrefix", "true"}, {"core.quotePath", "false"}, {"diff.external", "true"}, {"log.decorate", "full"}, {"diff.relative", "true"},
		{"diff.ignoreSubmodules", "all"}, {"log.follow", "true"}, {"core.pager", "cat"}, {"diff.suppressBlankEmpty", "true"}, {"diff.orderFile", "/nonexistent"}} {
		root, base := scanRepo(t)
		tip := commitSecret(t, root, "cfg.txt", "")
		runGit(t, root, "config", kv[0], kv[1])
		mustFail(t, kv[0]+"="+kv[1], scanCopy(t, root, base, tip), "gitleaks")
	}
	root, base := scanRepo(t)
	tip := commitSecret(t, root, "cfg.txt", "")
	writeFile(t, root, ".git/info/attributes", "* diff=hide\n")
	runGit(t, root, "config", "diff.hide.textconv", "true")
	mustFail(t, "textconv", scanCopy(t, root, base, tip), "gitleaks")
}

func TestScanMergeOfUnrelatedHistory(t *testing.T) {
	needBin(t, "gitleaks")
	root, base := scanRepo(t)
	branch := strings.TrimSpace(runGit(t, root, "rev-parse", "--abbrev-ref", "HEAD"))
	runGit(t, root, "checkout", "-q", "--orphan", "other")
	runGit(t, root, "rm", "-rq", "--cached", ".")
	_ = os.Remove(filepath.Join(root, "a.txt"))
	_ = os.Remove(filepath.Join(root, "c.go"))
	commitSecret(t, root, "o.txt", "")
	runGit(t, root, "rm", "-q", "o.txt")
	writeFile(t, root, "o2.txt", "clean\n")
	commitAll(t, root)
	runGit(t, root, "checkout", "-q", branch)
	runGit(t, root, "merge", "-q", "--allow-unrelated-histories", "-m", "m", "other")
	mustFail(t, "secret added and removed in a merged unrelated history", scanCopy(t, root, base, headOf(t, root)), "gitleaks")
}

func TestScanRefusesAShallowCopy(t *testing.T) {
	needBin(t, "gitleaks")
	root, base := scanRepo(t)
	commitSecret(t, root, "cfg.txt", "")
	runGit(t, root, "rm", "-q", "cfg.txt")
	commitAll(t, root)
	b := headOf(t, root)
	writeFile(t, root, "z.txt", "z\n")
	commitAll(t, root)
	tip := headOf(t, root)
	writeFile(t, root, ".git/shallow", b+"\n")
	mustFail(t, "shallow at a commit after the secret", scanCopy(t, root, base, tip), "")
	// Baton's own repository shallow: the scan refuses.
	if r := SecurityScan(context.Background(), root, base, tip); ExitCode(r) == 0 || failed(r)[0] != ScanHistory {
		t.Fatalf("shallow repository: %v", failed(r))
	}
}

func TestScanReadsTheTipNotTheDisk(t *testing.T) {
	needBin(t, "gitleaks")
	root, base := scanRepo(t)
	writeFile(t, root, "c.go", "package x\n\nvar c = tls.Config{InsecureSkipVerify: true}\n")     // baton:allow-tls
	writeFile(t, root, "sub/d.go", "package x\n\nvar d = tls.Config{InsecureSkipVerify: true}\n") // baton:allow-tls
	commitAll(t, root)
	tip := headOf(t, root)
	runGit(t, root, "update-index", "--skip-worktree", "c.go")
	writeFile(t, root, "c.go", "package x\n\nvar a = 1\n")
	runGit(t, root, "update-index", "--assume-unchanged", "sub/d.go")
	writeFile(t, root, "sub/d.go", "package x\n")
	runGit(t, root, "sparse-checkout", "set", "--no-cone", "/*", "!/sub/")
	rs := SecurityScan(context.Background(), root, base, tip)
	r := result(t, rs, "tls")
	if r.Status() != "FAIL" || !strings.Contains(r.Output, "c.go:3:") || !strings.Contains(r.Output, "sub/d.go:3:") {
		t.Fatalf("tls on the tip's blobs: %s %q", r.Status(), r.Output)
	}
}

func TestScanTLSCountsAndCRLF(t *testing.T) {
	needBin(t, "gitleaks")
	root := newRepo(t)
	line := "\tInsecureSkipVerify: true," // baton:allow-tls
	writeFile(t, root, "c.go", "package x\n\nvar a = tls.Config{\n"+line+"\r\n}\n")
	commitAll(t, root)
	base := headOf(t, root)
	writeFile(t, root, "c.go", "package x\n\nvar a = tls.Config{\n"+line+"\r\n}\n\nvar b = tls.Config{\n"+line+"\n}\n")
	commitAll(t, root)
	tip := headOf(t, root)
	writeFile(t, root, ".git/info/attributes", "c.go diff=fake\n")
	runGit(t, root, "config", "diff.fake.textconv", "cat")
	rs := scanCopy(t, root, base, tip)
	if r := result(t, rs, "tls"); r.Status() != "FAIL" || !strings.Contains(r.Output, "c.go:8:") || strings.Contains(r.Output, "c.go:4:") {
		t.Fatalf("a second copy of an old line: %s %q", r.Status(), r.Output)
	}
}

func TestScanMarkers(t *testing.T) {
	needBin(t, "gitleaks")
	for _, f := range []string{"NOTES.md", "creds.txt", "deploy.patch"} {
		root, base := scanRepo(t)
		mustFail(t, "secret in "+f, scanCopy(t, root, base, commitSecret(t, root, f, "")), "gitleaks")
		root, base = scanRepo(t)
		rs := scanCopy(t, root, base, commitSecret(t, root, f, " // gitleaks:allow"))
		mustFail(t, "secret in "+f+" with gitleaks:allow", rs, "gitleaks")
	}
	// A marker alone, moved into a doc by a rename.
	root, _ := scanRepo(t)
	writeFile(t, root, "k.go", "package x\n\n// const k = 1 // gitleaks:allow\n")
	commitAll(t, root)
	base := headOf(t, root)
	runGit(t, root, "mv", "k.go", "k.md")
	commitAll(t, root)
	mustFail(t, "a gitleaks:allow renamed into a doc", scanCopy(t, root, base, headOf(t, root)), checkMarkers)
	// Changed attributes block on their own.
	root, base = scanRepo(t)
	writeFile(t, root, "sub/.gitattributes", "*.go text\n")
	commitAll(t, root)
	mustFail(t, "a changed .gitattributes", scanCopy(t, root, base, headOf(t, root)), checkMarkers)
	// A doc naming baton:allow-tls is no exception.
	root, base = scanRepo(t)
	writeFile(t, root, "README.md", "use baton:allow-tls only with Alex's approval\n") // baton:allow-tls
	commitAll(t, root)
	if rs := scanCopy(t, root, base, headOf(t, root)); ExitCode(rs) != 0 {
		t.Fatalf("a doc mention fails:\n%s", Details(rs))
	}
}

// An added line starting with "++ " looks like a patch header; it is still scanned.
func TestScanAddedLineLikeAHeader(t *testing.T) {
	needBin(t, "gitleaks")
	root, base := scanRepo(t)
	writeFile(t, root, "x.txt", "first\n")
	commitAll(t, root)
	writeFile(t, root, "x.txt", "first\n++ token = \""+fakeToken(t)+"\"\n")
	commitAll(t, root)
	mustFail(t, "a secret on a line that looks like a header", scanCopy(t, root, base, headOf(t, root)), "gitleaks")
}

// A changed file the TLS scan cannot read (binary) is named for a look; it does not block.
func TestScanNamesUnscannedFiles(t *testing.T) {
	needBin(t, "gitleaks")
	root, base := scanRepo(t)
	writeFile(t, root, "blob.bin", "InsecureSkipVerify: true\x00\n") // baton:allow-tls
	commitAll(t, root)
	rs := SecurityScan(context.Background(), root, base, headOf(t, root))
	if r := result(t, rs, ScanUnscanned); r.Status() != "warn" || !strings.Contains(r.Output, "blob.bin") {
		t.Fatalf("unscanned: %s %q", r.Status(), r.Output)
	}
}

// Even run in a repository that carries the agent's configuration (not what Baton does, but the
// scans must not depend on it): a textconv that makes the base look like it had the bypass, files on
// disk that allowlist everything and ignore the finding.
func TestScanIgnoresRepositoryConfiguration(t *testing.T) {
	needBin(t, "gitleaks")
	root := newRepo(t)
	line := "\tInsecureSkipVerify: true," // baton:allow-tls
	writeFile(t, root, "c.go", "package x\n\nvar a = 1\n")
	commitAll(t, root)
	base := headOf(t, root)
	writeFile(t, root, "c.go", "package x\n\nvar a = tls.Config{\n"+line+"\n}\n")
	commitAll(t, root)
	tip := commitSecret(t, root, "cfg.txt", "")
	writeFile(t, root, ".git/info/attributes", "* diff=fake\n")
	writeFile(t, root, ".git/fake.sh", "#!/bin/sh\nprintf '"+`\tInsecureSkipVerify: true,`+`\n'`+"\n") // baton:allow-tls
	if err := os.Chmod(filepath.Join(root, ".git", "fake.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, root, "config", "diff.fake.textconv", filepath.Join(root, ".git", "fake.sh"))
	runGit(t, root, "config", "color.ui", "always")
	writeFile(t, root, ".gitleaks.toml", "[allowlist]\npaths = ['''.*''']\n")
	writeFile(t, root, ".gitleaksignore", tip+":cfg.txt:github-pat:1\n")
	rs := SecurityScan(context.Background(), root, base, tip)
	mustFail(t, "repository configuration", rs, "gitleaks")
	if r := result(t, rs, "tls"); r.Status() != "FAIL" || !strings.Contains(r.Output, "c.go:4:") {
		t.Fatalf("tls with a textconv on the base: %s %q", r.Status(), r.Output)
	}
}

// Final review m1: what the added lines alone do not show. A rule on a path (a key file whose
// content looks harmless), a secret in UTF-16 text, in a commit message or in a file name.
func TestScanFilesMessagesAndPaths(t *testing.T) {
	needBin(t, "gitleaks")
	setup := func(t *testing.T) (string, string) {
		root := newRepo(t)
		writeFile(t, root, ".gitleaks.toml", "[extend]\nuseDefault = true\n\n[[rules]]\nid = \"key-file\"\ndescription = \"a key file\"\npath = '''\\.pem$'''\n")
		writeFile(t, root, "a.txt", "x\n")
		commitAll(t, root)
		return root, headOf(t, root)
	}
	t.Run("path rule", func(t *testing.T) {
		root, base := setup(t)
		writeFile(t, root, "deploy/server.pem", "nothing to see\n")
		commitAll(t, root)
		rs := scanCopy(t, root, base, headOf(t, root))
		mustFail(t, "a key file", rs, "gitleaks")
		if r := result(t, rs, "gitleaks"); !strings.Contains(r.Output, "deploy/server.pem: key-file") {
			t.Fatalf("output: %q", r.Output)
		}
	})
	t.Run("utf-16", func(t *testing.T) {
		root, base := setup(t)
		line := "token = \"" + fakeToken(t) + "\"\n"
		u := []byte{0xFF, 0xFE}
		for _, r := range line {
			u = append(u, byte(r), 0)
		}
		writeFile(t, root, "creds.txt", string(u))
		commitAll(t, root)
		mustFail(t, "a secret in UTF-16", scanCopy(t, root, base, headOf(t, root)), "gitleaks")
	})
	t.Run("commit message", func(t *testing.T) {
		root, base := setup(t)
		writeFile(t, root, "b.txt", "b\n")
		runGit(t, root, "add", "-A")
		runGit(t, root, "commit", "-q", "--no-verify", "-m", "use token = \""+fakeToken(t)+"\"")
		rs := scanCopy(t, root, base, headOf(t, root))
		mustFail(t, "a secret in a commit message", rs, "gitleaks")
		if r := result(t, rs, "gitleaks"); !strings.Contains(r.Output, "a commit message") {
			t.Fatalf("output: %q", r.Output)
		}
	})
	t.Run("file name", func(t *testing.T) {
		root, base := setup(t)
		writeFile(t, root, fakeToken(t)+".txt", "b\n")
		commitAll(t, root)
		rs := scanCopy(t, root, base, headOf(t, root))
		mustFail(t, "a secret in a file name", rs, "gitleaks")
	})
}

// Final review m2: a secret that was already in the base, moved by the run (a rename, a copy), was
// there before: it does not block, gitleaks-existing reports it. A new secret beside an old one's
// header line still blocks.
func TestScanMovedSecretIsPreExisting(t *testing.T) {
	needBin(t, "gitleaks")
	root := newRepo(t)
	commitSecret(t, root, "old/cfg.txt", "")
	base := headOf(t, root)
	runGit(t, root, "mv", "old/cfg.txt", "new.txt")
	commitAll(t, root)
	rs := scanCopy(t, root, base, headOf(t, root))
	if r := result(t, rs, "gitleaks"); r.Status() != "ok" {
		t.Fatalf("a renamed old secret blocks: %s %q", r.Status(), r.Output)
	}
	if r := result(t, rs, "gitleaks-existing"); !r.PreExisting {
		t.Fatalf("the old secret is not reported: %+v", r)
	}

	root = newRepo(t)
	key := func() string {
		body := ""
		for range 4 {
			body += fakeToken(t)[4:] + fakeToken(t)[4:] + "\n"
		}
		return "-----BEGIN RSA " + "PRIVATE KEY-----\n" + body + "-----END RSA " + "PRIVATE KEY-----\n"
	}
	writeFile(t, root, "k1.txt", key())
	commitAll(t, root)
	base = headOf(t, root)
	writeFile(t, root, "k2.txt", key())
	commitAll(t, root)
	mustFail(t, "a new key with the old key's header lines", scanCopy(t, root, base, headOf(t, root)), "gitleaks")
}

// Final review m5: gitleaks-existing runs last and is kept per base commit and configuration.
func TestScanExistingRunsLastAndIsKept(t *testing.T) {
	needBin(t, "gitleaks")
	root, base := scanRepo(t)
	tip := commitSecret(t, root, "cfg.txt", "")
	rs := SecurityScan(context.Background(), root, base, tip)
	if rs[len(rs)-1].Check != "gitleaks-existing" {
		t.Fatalf("last check = %s", rs[len(rs)-1].Check)
	}
	cfg := t.TempDir()
	if err := os.WriteFile(filepath.Join(cfg, gitleaksConfig), []byte(defaultGitleaksConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	key, err := existingKey(base, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := existingCache.get(key); !ok {
		t.Fatal("the base's result is not kept")
	}
	other, _ := existingKey(tip, cfg)
	if other == key {
		t.Fatal("the key does not name the base")
	}
}

// T-91 (1): the exemption covers the finding's own file (or the one git says it was renamed from), not
// any file of the base: a committed secret copied into another file is a new finding.
func TestScanCopiedSecretBlocks(t *testing.T) {
	needBin(t, "gitleaks")
	setup := func(t *testing.T) (root, base, body string) {
		root = newRepo(t)
		body = "token = \"" + fakeToken(t) + "\"\n"
		writeFile(t, root, "old cfg.txt", "# settings\n"+body)
		commitAll(t, root)
		return root, headOf(t, root), body
	}
	t.Run("copy", func(t *testing.T) {
		root, base, body := setup(t)
		writeFile(t, root, "copy.txt", "# settings\n"+body)
		commitAll(t, root)
		rs := scanCopy(t, root, base, headOf(t, root))
		mustFail(t, "a copied old secret", rs, "gitleaks")
		if r := result(t, rs, "gitleaks"); !strings.Contains(r.Output, "copy.txt") {
			t.Fatalf("output: %q", r.Output)
		}
	})
	t.Run("exempt in its file, blocked in the copy", func(t *testing.T) {
		root, base, body := setup(t)
		writeFile(t, root, "old cfg.txt", "# settings\n# moved down\n"+body+body)
		writeFile(t, root, "z.txt", body)
		commitAll(t, root)
		rs := scanCopy(t, root, base, headOf(t, root))
		mustFail(t, "the same secret in two files", rs, "gitleaks")
		if r := result(t, rs, "gitleaks"); !strings.Contains(r.Output, "z.txt") || strings.Contains(r.Output, "old cfg.txt") {
			t.Fatalf("output: %q", r.Output)
		}
	})
	t.Run("own file and rename pass", func(t *testing.T) {
		root, base, body := setup(t)
		writeFile(t, root, "old cfg.txt", body+"# settings\n"+body)
		commitAll(t, root)
		if r := result(t, scanCopy(t, root, base, headOf(t, root)), "gitleaks"); r.Status() != "ok" {
			t.Fatalf("an old secret moved within its file blocks: %q", r.Output)
		}
		runGit(t, root, "reset", "-q", "--hard", base)
		runGit(t, root, "mv", "old cfg.txt", "new cfg.txt")
		commitAll(t, root)
		if r := result(t, scanCopy(t, root, base, headOf(t, root)), "gitleaks"); r.Status() != "ok" {
			t.Fatalf("a renamed old secret blocks: %q", r.Output)
		}
	})
}

// shim puts an executable named name with body first on PATH.
func shim(t *testing.T, name, body string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// T-91 (2): the number of git processes does not grow with the lines of the findings.
func TestScanBaseLookupIsOnePass(t *testing.T) {
	needBin(t, "gitleaks")
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(t.TempDir(), "calls")
	shim(t, "git", "echo call >> '"+log+"'\nexec '"+git+"' \"$@\"\n")
	calls := func(lines int) int {
		root := newRepo(t)
		body := "-----BEGIN RSA " + "PRIVATE KEY-----\n"
		for range lines {
			body += fakeToken(t)[4:] + fakeToken(t)[4:] + "\n"
		}
		writeFile(t, root, "k1.txt", body+"-----END RSA "+"PRIVATE KEY-----\n")
		commitAll(t, root)
		base := headOf(t, root)
		runGit(t, root, "mv", "k1.txt", "k2.txt")
		commitAll(t, root)
		tip, cfg := headOf(t, root), t.TempDir()
		if out, ok := historyOK(context.Background(), root, base, tip, cfg); !ok {
			t.Fatal(out)
		}
		_ = os.Remove(log)
		if out, ok := gitleaksAdded(context.Background(), root, base, tip, cfg); !ok {
			t.Fatalf("a renamed key blocks: %s", out)
		}
		b, err := os.ReadFile(log)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Count(string(b), "call")
	}
	if few, many := calls(4), calls(60); many != few {
		t.Fatalf("git processes: %d for 4 lines, %d for 60", few, many)
	}
}

// T-91 (3): gitleaks dir skips what is named .git; a changed file there (git add refuses such a path,
// a crafted tree has it) is scanned all the same. UTF-16 text is found by the file scan only.
func TestScanFilesUnderADotGitComponent(t *testing.T) {
	needBin(t, "gitleaks")
	for _, name := range []string{".git", ".GIT"} {
		root, base := scanRepo(t)
		u := []byte{0xFF, 0xFE}
		for _, r := range "token = \"" + fakeToken(t) + "\"\n" {
			u = append(u, byte(r), 0)
		}
		writeFile(t, root, "creds.txt", string(u))
		blob := strings.TrimSpace(runGit(t, root, "hash-object", "-w", "creds.txt"))
		_ = os.Remove(filepath.Join(root, "creds.txt"))
		tree := func(entry string) string {
			cmd := exec.Command("git", "-C", root, "mktree")
			cmd.Stdin = strings.NewReader(entry)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("mktree: %v %s", err, out)
			}
			return strings.TrimSpace(string(out))
		}
		sub := tree("040000 tree " + tree("100644 blob "+blob+"\tcreds.txt\n") + "\t" + name + "\n")
		top := tree(runGit(t, root, "ls-tree", base) + "040000 tree " + sub + "\tpkg\n")
		tip := strings.TrimSpace(runGit(t, root, "commit-tree", top, "-p", base, "-m", "x"))
		rs := SecurityScan(context.Background(), root, base, tip)
		mustFail(t, "a secret under "+name, rs, "gitleaks")
		if r := result(t, rs, "gitleaks"); !strings.Contains(r.Output, "pkg/"+name+"/creds.txt:1") {
			t.Fatalf("output: %q", r.Output)
		}
	}
}

// A file name that git quotes in its listings is still seen as changed.
func TestScanSeesQuotedFileNames(t *testing.T) {
	root, base := scanRepo(t)
	big := "package a\n// " + "Insecure" + "SkipVerify: true\n" + strings.Repeat("// filler line\n", maxScanBytes/15+1)
	writeFile(t, root, `q"x.go`, big)
	writeFile(t, root, `d"x/.gitattributes`, "* binary\n")
	commitAll(t, root)
	tip := headOf(t, root)
	s, err := scanTLS(context.Background(), root, base, tip)
	if err != nil || !strings.Contains(strings.Join(s.skipped, "\n"), `q"x.go`) {
		t.Fatalf("unscanned %v, err %v", s, err)
	}
	if out, ok := markersAdded(context.Background(), root, base, tip); ok || !strings.Contains(out, ".gitattributes") {
		t.Fatalf("markers: %v %q", ok, out)
	}
}

// On a disk that ignores case a second file never replaces the first one in the scan directory.
func TestWriteNewNeverOverwrites(t *testing.T) {
	p := filepath.Join(t.TempDir(), "a")
	if err := writeNew(p, []byte("one")); err != nil {
		t.Fatal(err)
	}
	if err := writeNew(p, []byte("two")); err == nil {
		t.Fatal("overwritten")
	}
}

// T-91 (4): a report naming a file outside the directory Baton extracted is refused, never read.
func TestScanRefusesAForeignReportPath(t *testing.T) {
	for _, file := range []string{"/etc/hosts", "../../outside.txt"} {
		root, base := scanRepo(t)
		writeFile(t, root, "b.txt", "b\n")
		commitAll(t, root)
		shim(t, "gitleaks", `[ "$1" = dir ] || exit 0
echo '[{"RuleID":"x","StartLine":1,"EndLine":1,"File":"`+file+`"}]'
exit 1
`)
		_, err := gitleaksFiles(context.Background(), root, base, headOf(t, root), t.TempDir())
		if err == nil || !strings.Contains(err.Error(), "not a file Baton gave it") {
			t.Fatalf("%s: err = %v", file, err)
		}
	}
}
