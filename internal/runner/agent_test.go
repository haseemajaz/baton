package runner

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"baton/internal/checkrun"
)

// Every process of a run starts as the agent user with no supplementary
// group, and cancelling it kills the run's cgroup (the runner may not
// signal another user's processes).
func TestRunPrepStartsAsTheAgentUserAndKillsTheCgroup(t *testing.T) {
	cg, f := newFakeCgroups(t)
	f.procs("run-r-1-aaaaaa")
	rc := &RunCgroup{Dir: filepath.Join(f.root, "run-r-1-aaaaaa")}
	s := &Server{Cgroups: cg, Agent: &AgentUser{Name: "baton-agent", UID: 1234, GID: 2345}}
	cmd := exec.Command("true")
	prevCalled := false
	cmd.Cancel = func() error { prevCalled = true; return syscall.EPERM }
	s.runPrep(rc)(cmd)
	cred := cmd.SysProcAttr.Credential
	if cred == nil || cred.Uid != 1234 || cred.Gid != 2345 || cred.Groups == nil || len(cred.Groups) != 0 || cred.NoSetGroups {
		t.Fatalf("credential %+v, want uid 1234 gid 2345 and an empty (set) group list", cred)
	}
	if err := cmd.Cancel(); err != nil {
		t.Fatal(err)
	}
	if !prevCalled || f.read("run-r-1-aaaaaa/cgroup.kill") != "1" {
		t.Fatalf("cancel did not kill the run's cgroup (prev %v, kill %q)", prevCalled, f.read("run-r-1-aaaaaa/cgroup.kill"))
	}

	// Without an agent user (tests, other platforms) nothing changes users.
	plain := exec.Command("true")
	(&Server{}).runPrep(nil)(plain)
	if plain.SysProcAttr != nil && plain.SysProcAttr.Credential != nil {
		t.Fatal("credential set without an agent user")
	}
}

func TestValidBranch(t *testing.T) {
	for b, want := range map[string]bool{
		"baton/T-1-thing": true, "baton/r-1-aaaa01": true, "baton/a.b_c-1": true,
		"baton/a..b": false, "baton/": false, "baton//x": false, "baton/.x": false, "baton/x.lock": false,
		"baton/x.": false, "baton/a b": false, "baton/a~b": false, "baton/a^b": false, "baton/a:b": false,
		"baton/a?b": false, "baton/a*b": false, "baton/a[b": false, "baton/a\\b": false, "baton/a@{b": false,
		"baton/a\x01b": false, "@": false, "": false,
	} {
		if got := validBranch(b); got != want {
			t.Errorf("validBranch(%q) = %v, want %v", b, got, want)
		}
	}
}

// The probe fails when the agent user could write a cgroup file of the
// runner's subtree or make a cgroup there, and reports its ids otherwise.
func TestProbe(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root writes anywhere")
	}
	// The test process has no no_new_privs; what the status must say is TestCheckAgentStatus's.
	old := selfStatus
	t.Cleanup(func() { selfStatus = old })
	selfStatus = filepath.Join(t.TempDir(), "status")
	mustWrite(t, selfStatus, "Name:\tbaton\nNoNewPrivs:\t1\n")
	build := func(t *testing.T, fileMode, dirMode os.FileMode) string {
		root := t.TempDir()
		leaf := filepath.Join(root, runnerLeaf)
		mustMkdir(t, leaf)
		for _, f := range []string{filepath.Join(root, "cgroup.procs"), filepath.Join(leaf, "cgroup.procs"), filepath.Join(leaf, "cgroup.freeze"), filepath.Join(leaf, "cgroup.kill")} {
			mustWrite(t, f, "")
			if err := os.Chmod(f, fileMode); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Chmod(root, dirMode); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(root, 0o755) })
		return root
	}
	for _, tc := range []struct {
		name              string
		fileMode, dirMode os.FileMode
		want              string
	}{
		{"locked", 0o444, 0o555, ""},
		{"writable cgroup file", 0o644, 0o555, "can write"},
		{"writable subtree", 0o444, 0o755, "can make cgroups"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := build(t, tc.fileMode, tc.dirMode)
			var out bytes.Buffer
			err := helperOp(context.Background(), opProbe, root, nil, &out, nil)
			if tc.want != "" {
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("err = %v, want %q", err, tc.want)
				}
				return
			}
			var got probeResult
			if err != nil || json.Unmarshal(out.Bytes(), &got) != nil || got.UID != os.Getuid() {
				t.Fatalf("probe: %v %q", err, out.String())
			}
		})
	}
}

func TestCheckProbe(t *testing.T) {
	a := AgentUser{Name: "baton-agent", UID: 1001, GID: 1002}
	for _, tc := range []struct {
		name string
		got  probeResult
		ok   bool
	}{
		{"exact", probeResult{UID: 1001, GID: 1002}, true},
		{"own group listed", probeResult{UID: 1001, GID: 1002, Groups: []int{1002}}, true},
		{"other uid", probeResult{UID: 1000, GID: 1002}, false},
		{"other gid", probeResult{UID: 1001, GID: 0}, false},
		{"supplementary group", probeResult{UID: 1001, GID: 1002, Groups: []int{1002, 27}}, false},
		{"runner's group", probeResult{UID: 1001, GID: 1002, Groups: []int{999}}, false},
	} {
		if err := checkProbe(tc.got, a); (err == nil) != tc.ok {
			t.Errorf("%s: err = %v", tc.name, err)
		}
	}
}

func TestCheckSharedDir(t *testing.T) {
	gid := uint32(os.Getgid())
	for _, tc := range []struct {
		name string
		mode os.FileMode
		gid  uint32
		ok   bool
	}{
		{"setgid, group only", 0o750 | os.ModeSetgid, gid, true},
		{"no setgid", 0o750, gid, false},
		{"others may read", 0o755 | os.ModeSetgid, gid, false},
		{"other group", 0o750 | os.ModeSetgid, gid + 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "work")
			mustMkdir(t, dir)
			if err := os.Chmod(dir, tc.mode); err != nil {
				t.Fatal(err)
			}
			if fi, _ := os.Stat(dir); fi.Mode()&os.ModeSetgid != tc.mode&os.ModeSetgid {
				t.Skip("this file system drops the setgid bit")
			}
			if err := checkSharedDir(dir, tc.gid, 0); (err == nil) != tc.ok {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

// The export carries only regular files: a link or a FIFO an agent left in
// its session logs is not followed or opened.
func TestExportSkipsLinksAndFIFOs(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "r-1-aaaaaa")
	proj := filepath.Join(dir, "home", ".claude", "projects", "p")
	mustMkdir(t, proj)
	mustWrite(t, filepath.Join(proj, "s.jsonl"), "{}\n")
	secret := filepath.Join(t.TempDir(), "secret")
	mustWrite(t, secret, "token")
	if err := os.Symlink(secret, filepath.Join(proj, "link.jsonl")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(proj, "fifo.jsonl"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(dir, "summary.md")); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := exportRun(dir, &buf); err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(&buf)
	var names []string
	for {
		h, err := tr.Next()
		if err != nil {
			break
		}
		names = append(names, h.Name)
	}
	if strings.Join(names, ",") != "claude/p/s.jsonl" {
		t.Fatalf("exported %v", names)
	}
}

// The runner refuses an export that names a path outside its trees, holds
// another entry type or is too large.
func TestImportExportRefuses(t *testing.T) {
	for _, tc := range []struct {
		name string
		hdr  tar.Header
		body string
	}{
		{"traversal", tar.Header{Name: "claude/../../etc/x", Typeflag: tar.TypeReg}, "x"},
		{"absolute", tar.Header{Name: "/etc/x", Typeflag: tar.TypeReg}, "x"},
		{"other tree", tar.Header{Name: "home/.bashrc", Typeflag: tar.TypeReg}, "x"},
		{"symlink", tar.Header{Name: "claude/p/l", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"}, ""},
		{"a codex login", tar.Header{Name: "codex-auth.json", Typeflag: tar.TypeReg}, "{}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			tw := tar.NewWriter(&buf)
			h := tc.hdr
			h.Size, h.Mode = int64(len(tc.body)), 0o640
			if err := tw.WriteHeader(&h); err != nil {
				t.Fatal(err)
			}
			_, _ = tw.Write([]byte(tc.body))
			_ = tw.Close()
			logs := t.TempDir()
			if _, err := importExport(&buf, logs); err == nil {
				t.Fatal("accepted")
			}
			if ents, _ := os.ReadDir(logs); len(ents) != 0 {
				t.Fatalf("wrote %v", ents)
			}
		})
	}
}

// A gate the helper cannot answer is one blocking failure, not a pass.
func TestGateWithoutAnswerFails(t *testing.T) {
	s := &Server{Helper: []string{"false"}, Path: "/usr/bin:/bin"}
	res := s.gate(context.Background(), func(*exec.Cmd) {}, runPaths{dir: filepath.Join(t.TempDir(), "r-1-aaaaaa")}, checkrun.Inputs{}, nil)
	if len(res) != 1 || !res[0].Blocking || res[0].OK {
		t.Fatalf("results %+v", res)
	}
}

// The probe passes only for an agent process with no capability and
// no_new_privs set.
func TestCheckAgentStatus(t *testing.T) {
	const caps = "CapInh:\t0000000000000000\nCapPrm:\t0000000000000000\nCapEff:\t0000000000000000\nCapBnd:\t00000000000000c0\nCapAmb:\t0000000000000000\n"
	for _, tc := range []struct {
		name, status string
		ok           bool
	}{
		{"clean", "Name:\tbaton\n" + caps + "NoNewPrivs:\t1\nSeccomp:\t2\n", true},
		{"no_new_privs off", caps + "NoNewPrivs:\t0\n", false},
		{"no NoNewPrivs line", caps, false},
		{"effective setuid", strings.Replace(caps, "CapEff:\t0000000000000000", "CapEff:\t0000000000000080", 1) + "NoNewPrivs:\t1\n", false},
		{"ambient", strings.Replace(caps, "CapAmb:\t0000000000000000", "CapAmb:\t00000000000000c0", 1) + "NoNewPrivs:\t1\n", false},
		{"inheritable", strings.Replace(caps, "CapInh:\t0000000000000000", "CapInh:\t0000000000000040", 1) + "NoNewPrivs:\t1\n", false},
		{"bounding set alone is fine", caps + "NoNewPrivs:\t1\n", true},
	} {
		if err := checkAgentStatus([]byte(tc.status)); (err == nil) != tc.ok {
			t.Errorf("%s: err = %v", tc.name, err)
		}
	}
}

// The start-up check refuses unless work/, logs/ and out/ are the runner's,
// setgid, with work/ in the agent user's group and logs/ and out/ 2750 in
// Baton's group.
func TestCheckHomeDirs(t *testing.T) {
	gid := uint32(os.Getgid())
	sg := os.ModeSetgid
	for _, tc := range []struct {
		name  string
		modes map[string]os.FileMode // missing = not made
		baton uint32
		ok    bool
	}{
		{"as bootstrap makes them", map[string]os.FileMode{"work": 0o750 | sg, "logs": 0o750 | sg, "out": 0o750 | sg}, gid, true},
		{"logs missing", map[string]os.FileMode{"work": 0o750 | sg, "out": 0o750 | sg}, gid, false},
		{"out missing", map[string]os.FileMode{"work": 0o750 | sg, "logs": 0o750 | sg}, gid, false},
		{"logs group-writable", map[string]os.FileMode{"work": 0o750 | sg, "logs": 0o770 | sg, "out": 0o750 | sg}, gid, false},
		{"out not setgid", map[string]os.FileMode{"work": 0o750 | sg, "logs": 0o750 | sg, "out": 0o750}, gid, false},
		{"out group-only read", map[string]os.FileMode{"work": 0o750 | sg, "logs": 0o750 | sg, "out": 0o710 | sg}, gid, false},
		{"logs and out not Baton's group", map[string]os.FileMode{"work": 0o750 | sg, "logs": 0o750 | sg, "out": 0o750 | sg}, gid + 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			for name, mode := range tc.modes {
				dir := filepath.Join(home, name)
				mustMkdir(t, dir)
				if err := os.Chmod(dir, mode); err != nil {
					t.Fatal(err)
				}
				if fi, _ := os.Stat(dir); fi.Mode()&sg != mode&sg {
					t.Skip("this file system drops the setgid bit")
				}
			}
			s := &Server{Home: home, BatonGID: tc.baton, Agent: &AgentUser{Name: "baton-agent", UID: 1, GID: gid}}
			if err := s.checkHomeDirs(); (err == nil) != tc.ok {
				t.Fatalf("err = %v", err)
			}
		})
	}
}
