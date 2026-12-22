package autopilot

import (
	"context"
	"os"
	"regexp"
	"strings"

	"baton/internal/dispatch"
)

// ciDirs are the places a forge keeps workflow files; ciFiles are single-file pipelines that run on
// every push to a branch unless they say otherwise.
//
// Presence alone counts for the pipelines that are not triggered per file (Drone, Jenkins, CircleCI,
// Bitbucket, Travis, Buildkite): they are treated as push pipelines.
var (
	ciDirs  = []string{".forgejo/workflows", ".github/workflows", ".gitea/workflows", ".woodpecker", ".buildkite"}
	ciFiles = []string{".gitlab-ci.yml", ".woodpecker.yml", ".woodpecker.yaml", ".drone.yml", "Jenkinsfile",
		".circleci/config.yml", "bitbucket-pipelines.yml", ".travis.yml"}
)

var (
	onKeyRE    = regexp.MustCompile(`(?m)^["']?on["']?\s*:(.*)$`)
	pushWordRE = regexp.MustCompile(`(?i)\bpush\b`)
)

// PushCI lists the pipeline files on the base branch that run when something is pushed to it: a
// merge Baton pushes there would start them, and a pipeline that deploys makes the merge a deploy.
// It looks at the branch as it is on Baton's main tree (what the merge is made on). A workflow file
// whose `on:` names no push (only pull_request, workflow_dispatch, schedule and the like) is left out;
// a file that cannot be read or has no `on:` counts, and so does a branch that cannot be listed (the
// result then names the branch itself), so doubt makes the line a production line.
//
// This is a heuristic on the repository's files. It cannot see a webhook that Forgejo, another server
// or a service sends on every push (an external deploy hook), so a project without a file here is not
// proven free of deploys.
func PushCI(ctx context.Context, repo, base string) []string {
	if base == "" {
		return nil
	}
	env, err := dispatch.PushGuardEnv(ctx, os.Environ(), repo)
	if err != nil {
		return []string{"(pipelines could not be checked: " + err.Error() + ")"}
	}
	ref := "refs/heads/" + base
	out, err := dispatch.GitRaw(ctx, env, repo, "ls-tree", "-r", "-z", "--name-only", ref)
	if err != nil {
		return []string{"(pipelines of " + base + " could not be listed: " + err.Error() + ")"}
	}
	var found []string
	for _, name := range strings.Split(out, "\x00") {
		if name == "" || !isCIFile(name) {
			continue
		}
		body, err := dispatch.GitRaw(ctx, env, repo, "show", ref+":"+name)
		if err != nil || pushTriggered(name, body) {
			found = append(found, name)
		}
	}
	return found
}

func isCIFile(name string) bool {
	for _, f := range ciFiles {
		if name == f {
			return true
		}
	}
	if strings.HasPrefix(name, ".buildkite/") {
		return true // pipeline definitions and the scripts they run: presence is enough
	}
	for _, d := range ciDirs {
		if strings.HasPrefix(name, d+"/") && (strings.HasSuffix(name, ".yml") || strings.HasSuffix(name, ".yaml")) {
			return true
		}
	}
	return false
}

// pushTriggered reports whether the pipeline file runs on a push. GitHub, Forgejo and Gitea workflows
// name their triggers under `on:`; the others (GitLab, Woodpecker) run on every push.
func pushTriggered(name, body string) bool {
	if !strings.Contains(name, "/workflows/") {
		return true
	}
	loc := onKeyRE.FindStringSubmatchIndex(body)
	if loc == nil {
		return true
	}
	// the inline value, then the indented lines that follow, up to the next top-level key
	section := stripComment(body[loc[2]:loc[3]])
	for _, line := range strings.Split(body[loc[1]:], "\n") {
		if line == "" || strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue // a comment (at any indentation) is not a trigger and does not end the block
		}
		if line[0] != ' ' && line[0] != '\t' && line[0] != '-' {
			break
		}
		section += "\n" + stripComment(line)
	}
	return pushWordRE.MatchString(section)
}

// stripComment drops a trailing YAML comment (" # ..."), so a word in a comment is no trigger.
func stripComment(line string) string {
	if i := strings.Index(line, " #"); i >= 0 {
		return line[:i]
	}
	return line
}
