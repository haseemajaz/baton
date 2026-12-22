package agents

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
)

// SubagentModelEnv is the Claude Code variable that sets the model for
// subagents whose definition names none (general-purpose and the like).
// Precedence in Claude Code: the model passed in the Agent call, then the
// agent definition's model:, then this variable, then the main model. Agents
// with model: in their frontmatter (explorer haiku, reviewer-deep opus) keep it.
const SubagentModelEnv = "CLAUDE_CODE_SUBAGENT_MODEL"

// subagentMarkerEnv records that baton set SubagentModelEnv, so uninstall
// removes only a value baton put there.
const subagentMarkerEnv = "BATON_SET_SUBAGENT_MODEL"

// InstallSubagentModel sets env.CLAUDE_CODE_SUBAGENT_MODEL in the settings
// file to model, unless the owner set the variable himself (then nothing changes).
func InstallSubagentModel(settingsPath, model, backupDir string) (bool, error) {
	return editSettings(settingsPath, backupDir, func(root *jval) (bool, error) {
		env, err := root.objField("env")
		if err != nil {
			return false, err
		}
		cur, ours := env.get(SubagentModelEnv), env.get(subagentMarkerEnv) != nil
		if cur != nil && !ours {
			return false, nil
		}
		if cur != nil && cur.str() == model {
			return false, nil
		}
		env.set(SubagentModelEnv, str(model))
		env.set(subagentMarkerEnv, str("1"))
		return true, nil
	})
}

// UninstallSubagentModel removes the variable and its marker when baton set
// them; an env object left empty is deleted.
func UninstallSubagentModel(settingsPath, backupDir string) (bool, error) {
	return editSettings(settingsPath, backupDir, func(root *jval) (bool, error) {
		env := root.get("env")
		if env == nil || env.kind != '{' || env.get(subagentMarkerEnv) == nil {
			return false, nil
		}
		for _, k := range []string{SubagentModelEnv, subagentMarkerEnv} {
			if i := env.index(k); i >= 0 {
				env.del(i)
			}
		}
		if len(env.keys) == 0 {
			root.del(root.index("env"))
		}
		return true, nil
	})
}

// SubagentModel returns the configured subagent model ("" when unset) and
// whether baton set it. A missing settings file means unset.
func SubagentModel(settingsPath string) (model string, byBaton bool, err error) {
	b, err := os.ReadFile(settingsPath)
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read %s: %w", settingsPath, err)
	}
	root, err := parseJSON(b)
	if err != nil {
		return "", false, fmt.Errorf("%s: %w", settingsPath, err)
	}
	env := root.get("env")
	if env == nil || env.kind != '{' {
		return "", false, nil
	}
	return env.get(SubagentModelEnv).str(), env.get(subagentMarkerEnv) != nil, nil
}
