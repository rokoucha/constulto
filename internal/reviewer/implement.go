package reviewer

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/rokoucha/constulto/internal/config"
)

func SupportsImplementation(adapter string) bool {
	return adapter == "opencode" || adapter == "codex"
}

// Implement drives one agent in a workspace supplied by the caller. The
// completion text is advisory. The caller collects changes from Git.
func Implement(ctx context.Context, agent config.Agent, dir string, prompt []byte) (answer string, stdout, stderr []byte, err error) {
	if ctx.Err() != nil {
		return "", nil, nil, ctx.Err()
	}
	switch agent.Adapter {
	case "opencode":
		stdout, stderr, err = invokeOpenCode(ctx, agent, dir, prompt, true)
		if err == nil {
			answer, _, err = openCodeAnswer(stdout)
		}
	case "codex":
		cmd := codexCommand(agent, dir, "", prompt)
		cmd.Env = implementationEnv(cmd.Env)
		stdout, stderr, err = runCommand(ctx, cmd)
		if err == nil {
			answer, _, err = codexAnswer(stdout, agent.Model)
		} else if ctx.Err() == nil {
			err = classifyFailure(stdout, stderr, err)
		}
	default:
		err = fmt.Errorf("adapter %q does not support implementation", agent.Adapter)
	}
	return
}

// Git environment overrides can redirect a command to its parent's index or
// working tree even when the child starts in a different directory.
func implementationEnv(env []string) []string {
	return slices.DeleteFunc(env, func(value string) bool {
		return strings.HasPrefix(value, "GIT_") || strings.HasPrefix(value, "OLDPWD=")
	})
}
