package reviewer

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"

	"github.com/rokoucha/constulto/assets"
	"github.com/rokoucha/constulto/internal/config"
	"github.com/rokoucha/constulto/internal/runstore"
)

const openCodeAgent = "constulto-reviewer"

var openCodeVersionPattern = regexp.MustCompile(`(?m)^(?:opencode v?)?(1\.(?:18|19)|2\.4)\.[0-9]+\r?$`)

func probeOpenCode(ctx context.Context, command string) Probe {
	probe, _ := probeOpenCodeInvocation(ctx, command)
	return probe
}

func probeOpenCodeInvocation(ctx context.Context, command string) (Probe, bool) {
	version, err := exec.CommandContext(ctx, command, "--version").CombinedOutput()
	versionText := strings.TrimSpace(string(version))
	probe := Probe{Version: versionText}
	if err != nil {
		probe.Error = versionText + ": " + err.Error()
		return probe, false
	}
	match := openCodeVersionPattern.FindStringSubmatch(versionText)
	if match == nil {
		probe.Error = "unsupported OpenCode version; constulto requires 1.18.x, 1.19.x, or 2.4.x"
		return probe, false
	}
	standalone := match[1] == "2.4"
	flags := []string{"--format", "--agent", "--model"}
	if standalone {
		flags = append(flags, "--standalone")
	} else {
		flags = append(flags, "--pure", "--dir")
	}
	help, err := exec.CommandContext(ctx, command, "run", "--help").CombinedOutput()
	if err != nil {
		probe.Error = err.Error()
		return probe, false
	}
	for _, flag := range flags {
		if !bytes.Contains(help, []byte(flag)) {
			probe.Error = "required capability missing: " + flag
			return probe, false
		}
	}
	probe.Supported = true
	return probe, standalone
}

func runOpenCode(ctx context.Context, agent config.Agent, workingDir string, prompt []byte) (*runstore.Review, Metadata, []byte, []byte, error) {
	stdout, stderr, runErr := invokeOpenCode(ctx, agent, workingDir, prompt, false)
	if runErr != nil {
		return nil, Metadata{}, stdout, stderr, runErr
	}
	review, metadata, err := parseOpenCode(stdout)
	if err != nil {
		return nil, metadata, stdout, stderr, err
	}
	metadata.Model = "unknown"
	return review, metadata, stdout, stderr, nil
}

func invokeOpenCode(ctx context.Context, agent config.Agent, workingDir string, prompt []byte, implement bool) ([]byte, []byte, error) {
	probe, standalone := probeOpenCodeInvocation(ctx, agent.Command)
	if implement && ctx.Err() != nil {
		return nil, nil, ctx.Err()
	}
	if !probe.Supported {
		return nil, nil, fmt.Errorf("OpenCode: %s", probe.Error)
	}
	configDir, err := os.MkdirTemp("", "constulto-opencode-config-")
	if err != nil {
		return nil, nil, err
	}
	defer os.RemoveAll(configDir)
	_ = os.Chmod(configDir, 0700)
	workspace := workingDir
	name := openCodeAgent
	if implement {
		name = "constulto-implementer"
	} else {
		workspace, err = openCodeWorkspace(configDir, workingDir)
		if err != nil {
			return nil, nil, err
		}
	}
	content, permissions, err := openCodeConfig(agent.Model, standalone, implement, name)
	if err != nil {
		return nil, nil, err
	}
	args := []string{"run", "--format", "json", "--agent", name}
	if standalone {
		args = append(args, "--standalone")
	} else {
		args = append(args, "--pure", "--dir", workspace)
	}
	if agent.Model != "" {
		args = append(args, "--model", agent.Model)
	}
	cmd := exec.Command(agent.Command, args...)
	// Keep configuration discovery away from the untrusted repository. --dir
	// still gives the reviewer read/search access to the intended workspace.
	cmd.Dir = configDir
	if standalone {
		// OpenCode 2 resolves the review directory from the process cwd.
		cmd.Dir = workspace
	}
	var input bytes.Buffer
	input.Write(prompt)
	if !implement {
		schema, err := assets.FS.ReadFile("schema/review-result.json")
		if err != nil {
			return nil, nil, err
		}
		input.Reset()
		input.Write(bytes.ReplaceAll(prompt, []byte(workingDir), []byte(workspace)))
		input.WriteString("\n\nReturn only one JSON object matching this schema exactly. Do not use Markdown fences or add prose.\n<output-schema>\n")
		input.Write(schema)
		input.WriteString("\n</output-schema>\n")
	}
	cmd.Stdin = &input
	cmd.Env = replaceEnv(cmd.Environ(), map[string]string{
		"CONSTULTO_DEPTH":                     "1",
		"XDG_CONFIG_HOME":                     configDir,
		"OPENCODE_CONFIG":                     "",
		"OPENCODE_CONFIG_DIR":                 configDir,
		"OPENCODE_CONFIG_CONTENT":             string(content),
		"OPENCODE_PERMISSION":                 string(permissions),
		"OPENCODE_AUTO_SHARE":                 "false",
		"OPENCODE_DISABLE_DEFAULT_PLUGINS":    "true",
		"OPENCODE_DISABLE_EXTERNAL_SKILLS":    "true",
		"OPENCODE_DISABLE_PROJECT_CONFIG":     "true",
		"OPENCODE_CONFIG_PROJECT_DISABLE":     "true",
		"OPENCODE_DISABLE_CLAUDE_CODE":        "true",
		"OPENCODE_DISABLE_CLAUDE_CODE_PROMPT": "true",
		"OPENCODE_DISABLE_CLAUDE_CODE_SKILLS": "true",
		"OPENCODE_ENABLE_EXA":                 "false",
		"OPENCODE_ENABLE_PARALLEL":            "false",
		"OPENCODE_PURE":                       "true",
	})
	if implement {
		cmd.Env = implementationEnv(cmd.Env)
	}
	stdout, stderr, runErr := runCommand(ctx, cmd)
	if runErr != nil && ctx.Err() == nil {
		runErr = classifyFailure(stdout, stderr, runErr)
	}
	return stdout, stderr, runErr
}

func openCodeWorkspace(configDir, workingDir string) (string, error) {
	workspace := filepath.Join(configDir, "workspace")
	if err := os.Mkdir(workspace, 0700); err != nil {
		return "", err
	}
	entries, err := os.ReadDir(workingDir)
	if err != nil {
		return "", err
	}
	excluded := map[string]bool{
		"opencode.json": true, "opencode.jsonc": true, ".opencode": true, ".git": true,
		"AGENTS.md": true, "CLAUDE.md": true, "CONTEXT.md": true,
		".claude": true, ".agents": true,
	}
	for _, entry := range entries {
		if excluded[entry.Name()] {
			continue
		}
		if err := os.Symlink(filepath.Join(workingDir, entry.Name()), filepath.Join(workspace, entry.Name())); err != nil {
			return "", fmt.Errorf("create isolated OpenCode workspace: %w", err)
		}
	}
	return workspace, nil
}

func openCodeConfig(model string, standalone, implement bool, name string) ([]byte, []byte, error) {
	read := map[string]string{"*": "allow", "*.env": "deny", "*.env.*": "deny", "*.env.example": "allow"}
	permission := map[string]any{
		"*": "deny", "read": read, "glob": "allow", "grep": "allow", "list": "allow",
		"edit": "deny", "bash": "deny", "task": "deny", "external_directory": "deny",
		"webfetch": "deny", "websearch": "deny", "skill": "deny", "lsp": "deny",
		"question": "deny", "todowrite": "deny",
	}
	reviewerAgent := map[string]any{
		"description": "Read-only independent reviewer", "mode": "primary", "permission": permission,
		"prompt": "Review only. Never modify files, run shell commands, access the network, or delegate work.",
	}
	if implement {
		permission["edit"] = "allow"
		permission["bash"] = "allow"
		reviewerAgent["description"] = "Implementation delegate"
		reviewerAgent["prompt"] = "Implement the brief in the supplied workspace. Keep all changes in that workspace and do not commit or push."
	}
	if model != "" {
		reviewerAgent["model"] = model
	}
	document := map[string]any{
		"share":      "disabled",
		"permission": map[string]string{"*": "deny"},
		"agent":      map[string]any{name: reviewerAgent},
		"mcp":        map[string]any{}, "plugin": []string{}, "instructions": []string{},
	}
	if standalone {
		// v2 normalizes the v1 agent permissions, but standalone mode alone
		// does not replace the v1 --pure plugin restriction.
		var policies []map[string]string
		for _, action := range []string{"plugin.use", "mcp.use", "skill.use", "websearch.use"} {
			policies = append(policies, map[string]string{"action": action, "resource": "*", "effect": "deny"})
		}
		document["policies"] = policies
	}
	content, err := json.Marshal(document)
	if err != nil {
		return nil, nil, err
	}
	permissions, err := json.Marshal(permission)
	return content, permissions, err
}

func parseOpenCode(raw []byte) (*runstore.Review, Metadata, error) {
	answer, metadata, err := openCodeAnswer(raw)
	if err != nil {
		return nil, Metadata{}, err
	}
	text, offset := jsonPayload(answer)
	payload := []byte(text)
	if err := config.Validate("schema/review-result.json", payload); err != nil {
		var syntax *json.SyntaxError
		if errors.As(err, &syntax) {
			return nil, metadata, fmt.Errorf("%w: invalid OpenCode review at final-answer.txt byte %d: %v", ErrInvalidOutput, int64(offset)+syntax.Offset, err)
		}
		return nil, metadata, fmt.Errorf("%w: invalid OpenCode review: %v", ErrInvalidOutput, err)
	}
	var review runstore.Review
	if err := json.Unmarshal(payload, &review); err != nil {
		return nil, metadata, fmt.Errorf("%w: invalid OpenCode review: %v", ErrInvalidOutput, err)
	}
	return &review, metadata, nil
}

func openCodeAnswer(raw []byte) (string, Metadata, error) {
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	scanner.Buffer(make([]byte, 64*1024), outputLimit)
	var answer strings.Builder
	var cost float64
	hasCost := false
	finished := false
	for line := 1; scanner.Scan(); line++ {
		var event struct {
			Type  string `json:"type"`
			Error any    `json:"error"`
			Part  struct {
				Text   string   `json:"text"`
				Reason string   `json:"reason"`
				Cost   *float64 `json:"cost"`
			} `json:"part"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &event); err != nil {
			return "", Metadata{}, fmt.Errorf("%w: invalid OpenCode JSONL event at line %d: %v", ErrInvalidOutput, line, err)
		}
		switch event.Type {
		case "error":
			message, _ := json.Marshal(event.Error)
			return "", Metadata{}, classifyMessage("OpenCode error: "+string(message), ErrAgentFailed)
		case "step_start":
			answer.Reset()
			finished = false
		case "text":
			answer.WriteString(event.Part.Text)
		case "step_finish":
			if event.Part.Reason != "stop" && event.Part.Reason != "tool-calls" {
				return "", Metadata{}, classifyMessage("OpenCode finished with reason "+event.Part.Reason, ErrAgentFailed)
			}
			if event.Part.Reason == "stop" {
				finished = true
			}
			if event.Part.Cost != nil && *event.Part.Cost >= 0 && !math.IsNaN(*event.Part.Cost) && !math.IsInf(*event.Part.Cost, 0) {
				cost += *event.Part.Cost
				hasCost = true
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return "", Metadata{}, fmt.Errorf("%w: OpenCode JSONL: %v", ErrInvalidOutput, err)
	}
	if !finished || answer.Len() == 0 {
		return "", Metadata{}, fmt.Errorf("%w: OpenCode returned no completed result", ErrInvalidOutput)
	}
	metadata := Metadata{FinalAnswer: []byte(answer.String())}
	if hasCost {
		metadata.ProviderCostUSD = &cost
	}
	return answer.String(), metadata, nil
}

func stripJSONFence(value string) string {
	payload, _ := jsonPayload(value)
	return payload
}

func jsonPayload(value string) (string, int) {
	remaining := strings.TrimLeftFunc(value, unicode.IsSpace)
	offset := len(value) - len(remaining)
	remaining = strings.TrimRightFunc(remaining, unicode.IsSpace)
	for _, prefix := range []string{"```json", "```"} {
		if strings.HasPrefix(remaining, prefix) && strings.HasSuffix(remaining, "```") {
			body := strings.TrimSuffix(strings.TrimPrefix(remaining, prefix), "```")
			payload := strings.TrimLeftFunc(body, unicode.IsSpace)
			return strings.TrimRightFunc(payload, unicode.IsSpace), offset + len(prefix) + len(body) - len(payload)
		}
	}
	return remaining, offset
}
