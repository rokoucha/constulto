package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/rokoucha/constulto/internal/config"
	"github.com/rokoucha/constulto/internal/gitstate"
	"github.com/rokoucha/constulto/internal/reviewer"
	"github.com/rokoucha/constulto/internal/runstore"
)

type implementCommand struct {
	Agent    string   `required:"" help:"実装を委譲するエージェント名。"`
	Brief    string   `required:"" type:"path" help:"実装指示書。"`
	Config   string   `type:"path" help:"ユーザー設定ファイル。"`
	Includes []string `name:"include" help:"追加する非ignoredの未追跡ファイル（リポジトリ相対パス）。"`
	Timeout  int      `help:"タイムアウト秒数。"`
	DryRun   bool     `help:"エージェントを起動せず対象を表示します。"`
	JSON     bool     `help:"JSONで表示します。"`
}

type implementationResult struct {
	Status  string `json:"status"`
	Records string `json:"records"`
	Patch   string `json:"patch,omitempty"`
	Answer  string `json:"answer,omitempty"`
	Error   string `json:"error,omitempty"`
}

func (a App) implement(ctx context.Context, args implementCommand) int {
	if args.Timeout < 0 || args.Timeout > 86400 {
		return a.implementError(2, errors.New("--timeout must be between 1 and 86400 seconds"))
	}
	loaded, root, err := a.load(args.Config)
	if err != nil {
		return a.implementError(2, err)
	}
	agent, ok := loaded.Config.Agents[args.Agent]
	if !ok {
		return a.implementError(2, fmt.Errorf("agent %q is not configured", args.Agent))
	}
	if !reviewer.SupportsImplementation(agent.Adapter) {
		return a.implementError(2, fmt.Errorf("adapter %q does not support implementation", agent.Adapter))
	}
	brief, err := os.ReadFile(args.Brief)
	if err != nil {
		return a.implementError(2, fmt.Errorf("read brief: %w", err))
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return a.implementError(2, err)
	}
	files, err := gitstate.DelegationFiles(root, args.Includes, loaded.Exclude)
	if err != nil {
		return a.implementError(2, err)
	}
	seconds := args.Timeout
	if seconds == 0 {
		seconds = loaded.Config.Defaults.TimeoutSeconds
	}
	plan := struct {
		Agent          string   `json:"agent"`
		Adapter        string   `json:"adapter"`
		Command        string   `json:"command"`
		Model          string   `json:"model,omitempty"`
		Root           string   `json:"root"`
		Files          []string `json:"files"`
		ConfigSources  []string `json:"configSources"`
		TimeoutSeconds int      `json:"timeoutSeconds"`
	}{args.Agent, agent.Adapter, agent.Command, agent.Model, root, files, loaded.Sources, seconds}
	if args.DryRun {
		if args.JSON {
			if err := json.NewEncoder(a.Stdout).Encode(plan); err != nil {
				return a.implementError(1, err)
			}
		} else {
			fmt.Fprintf(a.Stdout, "agent: %s (%s)\ncommand: %s\nmodel: %s\nroot: %s\nconfig: %v\ntimeout: %ds\nworkspace files (tracked paths and explicit includes):\n", plan.Agent, plan.Adapter, plan.Command, plan.Model, root, plan.ConfigSources, seconds)
			for _, name := range files {
				fmt.Fprintf(a.Stdout, "  %q\n", name)
			}
		}
		return 0
	}

	workspace, err := gitstate.NewDelegationWorkspace(root, files)
	if err != nil {
		return a.implementError(1, err)
	}
	defer workspace.Close()
	store, err := runstore.Default()
	if err != nil {
		return a.implementError(1, err)
	}
	records := filepath.Join(filepath.Dir(store.Root), "implementations")
	if err := os.MkdirAll(records, 0700); err != nil {
		return a.implementError(1, err)
	}
	dir, err := os.MkdirTemp(records, "run-")
	if err != nil {
		return a.implementError(1, err)
	}
	fmt.Fprintf(a.Stderr, "records: %s\n", dir)
	planJSON, err := json.MarshalIndent(plan, "", "  ")
	if err != nil {
		return a.implementError(1, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "plan.json"), planJSON, 0600); err != nil {
		return a.implementError(1, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "brief.md"), brief, 0600); err != nil {
		return a.implementError(1, err)
	}
	prompt := []byte("Implement the following brief in the current Git workspace. Inspect the code, make the changes, and run relevant checks when possible. Work only in this workspace. Do not commit, push, deploy, or delegate. Report what changed, checks run and their outcomes, and anything still incomplete.\n\n")
	runCtx, cancel := context.WithTimeout(ctx, time.Duration(seconds)*time.Second)
	defer cancel()
	return a.runImplementation(runCtx, args.JSON, dir, workspace, agent, append(prompt, brief...), loaded.Exclude)
}

func (a App) runImplementation(ctx context.Context, jsonOut bool, dir string, workspace *gitstate.Workspace, agent config.Agent, prompt []byte, excludes []string) int {
	answer, stdout, stderr, runErr := reviewer.Implement(ctx, agent, workspace.Dir, prompt)
	patch, patchErr := workspace.ImplementationPatch(excludes)

	result := implementationResult{Status: "completed", Records: dir, Answer: answer}
	err := errors.Join(runErr, patchErr)
	for _, log := range []struct {
		name string
		data []byte
	}{{"stdout.log", stdout}, {"stderr.log", stderr}} {
		if len(log.data) != 0 {
			err = errors.Join(err, os.WriteFile(filepath.Join(dir, log.name), log.data, 0600))
		}
	}
	if len(patch) > 0 {
		name := "changes.patch"
		if err != nil {
			name = "partial.patch"
		}
		path := filepath.Join(dir, name)
		if writeErr := os.WriteFile(path, patch, 0600); writeErr != nil {
			err = errors.Join(err, writeErr)
		} else {
			result.Patch = path
		}
	}
	exit := 0
	switch {
	case errors.Is(runErr, context.Canceled):
		result.Status, exit = "cancelled", 130
	case errors.Is(runErr, context.DeadlineExceeded):
		result.Status, exit = "timeout", 1
	case err != nil:
		result.Status, exit = "failed", 1
	case len(patch) == 0:
		result.Status = "no-changes"
	}
	if err != nil {
		result.Error = err.Error()
	}
	data, marshalErr := json.MarshalIndent(result, "", "  ")
	if marshalErr != nil {
		return a.implementError(1, marshalErr)
	}
	if err := os.WriteFile(filepath.Join(dir, "result.json"), data, 0600); err != nil {
		return a.implementError(1, err)
	}
	if jsonOut {
		fmt.Fprintln(a.Stdout, string(data))
	} else {
		fmt.Fprintf(a.Stdout, "status: %s\n", result.Status)
		if result.Patch != "" {
			fmt.Fprintf(a.Stdout, "patch: %s\n", result.Patch)
		}
		if answer != "" {
			fmt.Fprintln(a.Stdout, answer)
		}
		if err != nil {
			fmt.Fprintln(a.Stderr, err)
		}
	}
	return exit
}

func (a App) implementError(code int, err error) int {
	fmt.Fprintln(a.Stderr, err)
	return code
}
