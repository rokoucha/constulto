package reviewer

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/rokoucha/constulto/assets"
	"github.com/rokoucha/constulto/internal/config"
	"github.com/rokoucha/constulto/internal/runstore"
)

// cleanVersion はCLI出力から警告行を除去し、バージョン文字列を抽出します。
func cleanVersion(raw []byte) string {
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line != "" && !strings.HasPrefix(line, "WARNING:") {
			return line
		}
	}
	return strings.TrimSpace(string(raw))
}

// probeCodex はCodex CLIのバージョンと必要な機能フラグを検査します。
func probeCodex(ctx context.Context, command string) Probe {
	version, err := exec.CommandContext(ctx, command, "--version").CombinedOutput()
	if err != nil {
		return Probe{Error: cleanVersion(version) + ": " + err.Error()}
	}
	versionText := cleanVersion(version)

	help, err := exec.CommandContext(ctx, command, "--help").CombinedOutput()
	if err != nil {
		return Probe{Version: versionText, Error: err.Error()}
	}
	for _, flag := range []string{"--no-daemon", "--ask-for-approval", "exec"} {
		if !bytes.Contains(help, []byte(flag)) {
			return Probe{Version: versionText, Error: "required capability missing: " + flag}
		}
	}

	execHelp, err := exec.CommandContext(ctx, command, "exec", "--help").CombinedOutput()
	if err != nil {
		return Probe{Version: versionText, Error: err.Error()}
	}
	for _, flag := range []string{"--json", "--output-schema", "--sandbox", "--config", "--disable", "--ephemeral", "--ignore-rules", "--cd", "--model"} {
		if !bytes.Contains(execHelp, []byte(flag)) {
			return Probe{Version: versionText, Error: "required capability missing: " + flag}
		}
	}

	return Probe{Version: versionText, Supported: true}
}

// runCodex は接続設定を引き継ぎ、構造化レビュー結果を取得します。
// 書き込めるのは、呼び出し元が用意した使い捨てのクローン（workingDir）だけです。
func runCodex(ctx context.Context, agent config.Agent, workingDir string, prompt []byte) (*runstore.Review, Metadata, []byte, []byte, error) {
	tmp, err := os.MkdirTemp("", "constulto-codex-")
	if err != nil {
		return nil, Metadata{}, nil, nil, err
	}
	defer os.RemoveAll(tmp)
	_ = os.Chmod(tmp, 0700)

	schemaPath := filepath.Join(tmp, "schema.json")
	schema, err := assets.FS.ReadFile("schema/review-result.json")
	if err != nil {
		return nil, Metadata{}, nil, nil, err
	}
	schema, err = claudeSchema(schema)
	if err != nil {
		return nil, Metadata{}, nil, nil, err
	}
	if err = os.WriteFile(schemaPath, schema, 0600); err != nil {
		return nil, Metadata{}, nil, nil, err
	}

	cmd := codexCommand(agent, workingDir, schemaPath, prompt)
	stdout, stderr, runErr := runCommand(ctx, cmd)
	if runErr != nil {
		return nil, Metadata{}, stdout, stderr, classifyFailure(stdout, stderr, runErr)
	}

	review, metadata, err := parseCodex(stdout, agent.Model)
	if err != nil {
		return nil, Metadata{}, stdout, stderr, err
	}
	return review, metadata, stdout, stderr, nil
}

func codexCommand(agent config.Agent, workingDir, schemaPath string, prompt []byte) *exec.Cmd {
	args := []string{
		"--no-daemon",
		"--ask-for-approval", "never",
		"exec",
		"--json",
	}
	if schemaPath != "" {
		args = append(args, "--output-schema", schemaPath)
	}
	args = append(args,
		"--sandbox", "workspace-write",
		// ユーザー設定のconfig.tomlでネットワークが許可されていても無効にする。
		"--config", "sandbox_workspace_write.network_access=false",
		"--disable", "multi_agent",
		"--ephemeral",
		"--ignore-rules",
		"--color", "never",
		"--cd", workingDir,
	)
	if agent.Model != "" {
		args = append(args, "--model", agent.Model)
	}
	args = append(args, "-")

	cmd := exec.Command(agent.Command, args...)
	cmd.Dir = workingDir
	cmd.Stdin = bytes.NewReader(prompt)
	cmd.Env = childEnv(cmd.Environ())

	return cmd
}

// codexEvent はCodex CLIの--json出力のJSONLイベントを表します。
type codexEvent struct {
	Type    string     `json:"type"`
	Error   any        `json:"error,omitempty"`
	Message string     `json:"message,omitempty"`
	Item    *codexItem `json:"item,omitempty"`
	Model   string     `json:"model,omitempty"`
}

type codexItem struct {
	ID    string `json:"id"`
	Type  string `json:"type"`
	Text  string `json:"text,omitempty"`
	Model string `json:"model,omitempty"`
}

// parseCodex はCodex CLIのJSONL出力を解析し、構造化レビューとメタデータを抽出します。
func parseCodex(raw []byte, defaultModel string) (*runstore.Review, Metadata, error) {
	finalText, metadata, err := codexAnswer(raw, defaultModel)
	if err != nil {
		return nil, Metadata{}, err
	}
	payload := []byte(stripJSONFence(finalText))
	if err := config.Validate("schema/review-result.json", payload); err != nil {
		return nil, Metadata{}, fmt.Errorf("%w: invalid Codex review: %v", ErrInvalidOutput, err)
	}

	var review runstore.Review
	if err := json.Unmarshal(payload, &review); err != nil {
		return nil, Metadata{}, err
	}

	return &review, metadata, nil
}

func codexAnswer(raw []byte, defaultModel string) (string, Metadata, error) {
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	scanner.Buffer(make([]byte, 64*1024), outputLimit)

	var finalText string
	var observed []string
	seenModels := make(map[string]bool)
	terminalSeen := false

	addModel := func(m string) {
		m = strings.TrimSpace(m)
		if m != "" && !seenModels[m] {
			seenModels[m] = true
			observed = append(observed, m)
		}
	}

	for scanner.Scan() {
		var event codexEvent
		if err := json.Unmarshal(scanner.Bytes(), &event); err != nil {
			return "", Metadata{}, fmt.Errorf("%w: invalid Codex JSONL event: %v", ErrInvalidOutput, err)
		}

		if event.Model != "" {
			addModel(event.Model)
		}

		switch event.Type {
		case "error":
			msg := event.Message
			if msg == "" && event.Error != nil {
				b, _ := json.Marshal(event.Error)
				msg = string(b)
			}
			return "", Metadata{}, classifyMessage("Codex error: "+msg, ErrAgentFailed)
		case "turn.failed":
			msg := event.Message
			if msg == "" && event.Error != nil {
				b, _ := json.Marshal(event.Error)
				msg = string(b)
			}
			return "", Metadata{}, classifyMessage("Codex turn failed: "+msg, ErrAgentFailed)
		case "item.completed":
			if event.Item != nil {
				if event.Item.Model != "" {
					addModel(event.Item.Model)
				}
				if event.Item.Type == "agent_message" && event.Item.Text != "" {
					finalText = event.Item.Text
				}
			}
		case "turn.started":
			terminalSeen = false
			finalText = ""
		case "turn.completed":
			terminalSeen = true
		}
	}

	if err := scanner.Err(); err != nil {
		return "", Metadata{}, fmt.Errorf("%w: Codex JSONL: %v", ErrInvalidOutput, err)
	}

	if !terminalSeen {
		return "", Metadata{}, fmt.Errorf("%w: Codex turn did not complete", ErrInvalidOutput)
	}

	if finalText == "" {
		return "", Metadata{}, fmt.Errorf("%w: Codex returned no agent message", ErrInvalidOutput)
	}

	sort.Strings(observed)
	model := defaultModel
	if len(observed) > 0 {
		model = observed[0]
	}
	if model == "" {
		model = "unknown"
	}

	metadata := Metadata{
		Model:          model,
		ObservedModels: observed,
	}

	return finalText, metadata, nil
}
