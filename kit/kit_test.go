// Package kit holds the files baton installs into Claude Code and Codex.
// The tests keep those files consistent with the rules in the spec.
package kit

import (
	"bufio"
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"

	"baton/internal/config"
)

// frontmatter returns the key: value pairs between the leading "---" lines.
func frontmatter(t *testing.T, path string) map[string]string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	sc := bufio.NewScanner(bytes.NewReader(b))
	if !sc.Scan() || sc.Text() != "---" {
		t.Fatalf("%s: missing opening ---", path)
	}
	fm := map[string]string{}
	for sc.Scan() {
		line := sc.Text()
		if line == "---" {
			return fm
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			t.Fatalf("%s: bad frontmatter line %q", path, line)
		}
		if strings.Contains(v, " #") {
			t.Errorf("%s: %q would be cut by a YAML comment at \" #\"", path, line)
		}
		fm[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	t.Fatalf("%s: missing closing ---", path)
	return nil
}

func words(t *testing.T, path string) int {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return len(strings.Fields(string(b)))
}

func TestSkillsHaveFrontmatter(t *testing.T) {
	// optional skills belong to an installation (the owner's brain) and are left out of the public export.
	tests := []struct {
		name     string
		maxWords int // 0 = no limit (standards skills load on demand)
		optional bool
	}{
		{"backlog", 425, false}, // was 400; the dependency syntax line needs ~22 words
		{"verify", 400, false},
		{"review", 400, false},
		{"brain-sync", 400, true},
		{"standards-core", 0, false},
		{"standards-go", 0, false},
		{"standards-python", 0, false},
	}
	dirs, err := filepath.Glob(filepath.Join("skills", "*", "SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}
	// Besides these, an installation may keep workspace skills
	// standards-<profile> (loaded for projects of that root profile), and the owner may approve
	// skills learned from runs (learned-*, T-78).
	known := map[string]bool{}
	for _, tc := range tests {
		known[tc.name] = true
	}
	for _, d := range dirs {
		name := filepath.Base(filepath.Dir(d))
		if !known[name] {
			maxWords := 0
			switch {
			case strings.HasPrefix(name, "learned-"):
				maxWords = 400
			case !strings.HasPrefix(name, "standards-"):
				t.Errorf("unexpected skill %s", name)
			}
			tests = append(tests, struct {
				name     string
				maxWords int
				optional bool
			}{name, maxWords, false})
		}
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join("skills", tc.name, "SKILL.md")
			if _, err := os.Stat(path); tc.optional && os.IsNotExist(err) {
				t.Skipf("optional skill %s is not part of this tree", tc.name)
			}
			fm := frontmatter(t, path)
			if fm["name"] != tc.name {
				t.Errorf("name = %q, want %q", fm["name"], tc.name)
			}
			if !strings.HasPrefix(fm["description"], "Use ") {
				t.Errorf("description must say when to use the skill, got %q", fm["description"])
			}
			if n := words(t, path); tc.maxWords > 0 && n >= tc.maxWords {
				t.Errorf("%d words, want under %d", n, tc.maxWords)
			}
		})
	}
}

func TestWorkflowUnder200Words(t *testing.T) {
	path := "workflow.md"
	if n := words(t, path); n >= 200 {
		t.Errorf("workflow.md has %d words, want under 200", n)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"BACKLOG.md", "backlog_list", "backlog_add", "backlog_update", "decision_propose",
		"check_run", "project_info", "cost_summary", "baton list", "baton add", "baton move",
		"baton check", "standards-core", "standards-<profile>", "never answer",
	} {
		if !strings.Contains(string(b), want) {
			t.Errorf("workflow.md does not mention %q", want)
		}
	}
}

func TestAgentsModelsMatchConfig(t *testing.T) {
	m := config.Default().Models
	tests := []struct {
		file      string
		model     string
		wantTools bool
	}{
		{"explorer.md", m.Explorer, true},
		{"reviewer.md", m.Reviewer, true},
		{"reviewer-deep.md", m.ReviewerDeep, true},
		{"implementer-small.md", m.ImplementerSmall, false}, // no tools line = all tools
	}
	files, err := filepath.Glob(filepath.Join("claude", "agents", "*.md"))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != len(tests) {
		t.Errorf("found %d Claude agents, want %d: %v", len(files), len(tests), files)
	}
	for _, tc := range tests {
		t.Run(tc.file, func(t *testing.T) {
			fm := frontmatter(t, filepath.Join("claude", "agents", tc.file))
			if want := strings.TrimSuffix(tc.file, ".md"); fm["name"] != want {
				t.Errorf("name = %q, want %q", fm["name"], want)
			}
			if fm["description"] == "" {
				t.Error("empty description")
			}
			if fm["model"] != tc.model {
				t.Errorf("model = %q, config default is %q", fm["model"], tc.model)
			}
			if _, ok := fm["tools"]; ok != tc.wantTools {
				t.Errorf("tools present = %v, want %v", ok, tc.wantTools)
			}
		})
	}
}

func TestCodexAgentsParse(t *testing.T) {
	type agent struct {
		Name                  string   `toml:"name"`
		Description           string   `toml:"description"`
		NicknameCandidates    []string `toml:"nickname_candidates"`
		Model                 string   `toml:"model"`
		ModelReasoningEffort  string   `toml:"model_reasoning_effort"`
		DeveloperInstructions string   `toml:"developer_instructions"`
	}
	tests := []struct {
		file, model, effort string
	}{
		{"baton-reviewer.toml", "gpt-5.6-luna", "high"},
		{"baton-reviewer-deep.toml", "gpt-5.6-sol", "high"},
	}
	for _, tc := range tests {
		t.Run(tc.file, func(t *testing.T) {
			var a agent
			md, err := toml.DecodeFile(filepath.Join("codex", "agents", tc.file), &a)
			if err != nil {
				t.Fatalf("decode: %v", err)
			}
			if u := md.Undecoded(); len(u) > 0 {
				t.Errorf("unknown keys: %v", u)
			}
			if want := strings.TrimSuffix(tc.file, ".toml"); a.Name != want {
				t.Errorf("name = %q, want %q", a.Name, want)
			}
			if a.Model != tc.model || a.ModelReasoningEffort != tc.effort {
				t.Errorf("model = %q/%q, want %q/%q", a.Model, a.ModelReasoningEffort, tc.model, tc.effort)
			}
			if a.Description == "" || strings.TrimSpace(a.DeveloperInstructions) == "" {
				t.Error("empty description or developer_instructions")
			}
		})
	}
}

// The public export ships public/kit/workflow.md instead of workflow.md: the same text without the line
// that names the owner's brain-sync skill (a personal skill the export leaves out).
func TestPublicWorkflowDiffersOnlyByTheBrainSyncLine(t *testing.T) {
	pub, err := os.ReadFile(filepath.Join("..", "public", "kit", "workflow.md"))
	if os.IsNotExist(err) {
		t.Skip("no public/ overlay in this tree (the public export)")
	}
	if err != nil {
		t.Fatal(err)
	}
	full, err := os.ReadFile("workflow.md")
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	for _, l := range strings.Split(string(full), "\n") {
		if !strings.Contains(l, "brain-sync") {
			want = append(want, l)
		}
	}
	if strings.Join(want, "\n") != string(pub) {
		t.Error("public/kit/workflow.md is not kit/workflow.md without the brain-sync line")
	}
	if strings.Contains(string(pub), "brain-sync") {
		t.Error("public workflow still names brain-sync")
	}
}
