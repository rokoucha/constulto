package reviewer

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rokoucha/constulto/internal/config"
)

func TestParseOpenCodeCompletedReview(t *testing.T) {
	raw := []byte(`{"type":"step_start","part":{"type":"step-start"}}
{"type":"text","part":{"text":"{\"summary\":\"ok\",\"findings\":[],\"decisions\":[],\"scope\":{\"reviewed\":[],\"notReviewed\":[],\"testsNotRun\":[]}}"}}
{"type":"step_finish","part":{"reason":"stop","cost":0.25}}
`)
	review, metadata, err := parseOpenCode(raw)
	if err != nil {
		t.Fatal(err)
	}
	if review.Summary != "ok" || metadata.ProviderCostUSD == nil || *metadata.ProviderCostUSD != 0.25 {
		t.Fatalf("unexpected result: %#v %#v", review, metadata)
	}
}

func TestParseOpenCodePreservesMalformedFinalAnswer(t *testing.T) {
	raw := []byte(`{"type":"text","part":{"text":"earlier step"}}
{"type":"step_start"}
{"type":"text","part":{"text":"  {\"findings\": [] length:0}  "}}
{"type":"step_finish","part":{"reason":"stop"}}
`)
	review, metadata, err := parseOpenCode(raw)
	if review != nil || !errors.Is(err, ErrInvalidOutput) || !strings.Contains(err.Error(), "final-answer.txt byte 19") {
		t.Fatalf("expected invalid JSON with a byte offset, got %v, %v", review, err)
	}
	if got := string(metadata.FinalAnswer); got != "  {\"findings\": [] length:0}  " {
		t.Fatalf("expected the unmodified final text, got %q", got)
	}
}

func TestParseOpenCodeRequiresSuccessfulFinish(t *testing.T) {
	raw := []byte(`{"type":"text","part":{"text":"{}"}}
{"type":"step_finish","part":{"reason":"error"}}
`)
	_, _, err := parseOpenCode(raw)
	if !errors.Is(err, ErrAgentFailed) {
		t.Fatalf("expected agent failure, got %v", err)
	}
}

func TestParseOpenCodeClassifiesErrorEvent(t *testing.T) {
	_, _, err := parseOpenCode([]byte(`{"type":"error","error":{"message":"usage limit reached"}}` + "\n"))
	if !errors.Is(err, ErrRateLimit) {
		t.Fatalf("expected rate-limit error, got %v", err)
	}
}

func TestProbeOpenCodeChecksVersionSpecificCapabilities(t *testing.T) {
	for _, tc := range []struct {
		name, version, help, wantError string
	}{
		{"legacy", "1.18.36", "--pure --format --agent --dir --model", ""},
		{"legacy-latest", "1.19.6", "--pure --format --agent --dir --model", ""},
		{"standalone", "warning: update check failed\nopencode v2.4.4", "--standalone --format --agent --model", ""},
		{"missing-standalone", "opencode v2.4.4", "--pure --format --agent --dir --model", "--standalone"},
		{"unchecked-version", "opencode v2.0.0", "--standalone --format --agent --model", "unsupported OpenCode version"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			command := filepath.Join(t.TempDir(), "fake-opencode")
			script := `#!/bin/sh
case "$*" in
  --version) echo '` + tc.version + `' ;;
  'run --help') echo '` + tc.help + `' ;;
  *) exit 2 ;;
esac
`
			if err := os.WriteFile(command, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			probe := probeOpenCode(context.Background(), command)
			if probe.Supported != (tc.wantError == "") || !strings.Contains(probe.Error, tc.wantError) {
				t.Fatalf("unexpected probe: %#v", probe)
			}
		})
	}
}

func TestOpenCodeConfigDeniesActiveCapabilities(t *testing.T) {
	configRaw, raw, err := openCodeConfig("provider/model", true, false, openCodeAgent)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(configRaw, []byte(`"model":"provider/model"`)) {
		t.Fatalf("configured model missing: %s", configRaw)
	}
	for _, action := range []string{"plugin.use", "mcp.use", "skill.use", "websearch.use"} {
		if !bytes.Contains(configRaw, []byte(`{"action":"`+action+`","effect":"deny","resource":"*"}`)) {
			t.Fatalf("denial policy missing for %s: %s", action, configRaw)
		}
	}
	for _, capability := range []string{`"edit":"deny"`, `"bash":"deny"`, `"task":"deny"`, `"webfetch":"deny"`, `"websearch":"deny"`, `"external_directory":"deny"`} {
		if !bytes.Contains(raw, []byte(capability)) {
			t.Fatalf("permission missing %s: %s", capability, raw)
		}
	}
}

func TestOpenCodeWorkspaceExcludesRepositoryConfiguration(t *testing.T) {
	root := t.TempDir()
	configDir := t.TempDir()
	for _, name := range []string{"source.go", "opencode.json", "AGENTS.md"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(name), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(root, ".opencode"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	workspace, err := openCodeWorkspace(configDir, root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(workspace, "source.go")); err != nil {
		t.Fatalf("source not accessible: %v", err)
	}
	for _, name := range []string{"opencode.json", "AGENTS.md", ".opencode", ".git"} {
		if _, err := os.Lstat(filepath.Join(workspace, name)); !os.IsNotExist(err) {
			t.Fatalf("%s was not excluded: %v", name, err)
		}
	}
}

func TestJSONPayloadOffsetWithFence(t *testing.T) {
	prefix := "  ```json\n\t"
	payload, offset := jsonPayload(prefix + "{\"findings\": [] length:0}\n``` ")
	if payload != "{\"findings\": [] length:0}" || offset != len(prefix) {
		t.Fatalf("got payload %q at offset %d", payload, offset)
	}
}

func TestStripJSONFence(t *testing.T) {
	if got := stripJSONFence("```json\n{\"x\":1}\n```"); got != `{"x":1}` {
		t.Fatalf("got %q", got)
	}
}

func TestRunOpenCodeUsesRestrictedEnvironment(t *testing.T) {
	dir := t.TempDir()
	command := filepath.Join(dir, "fake-opencode")
	review := `{\"summary\":\"checked\",\"findings\":[],\"decisions\":[],\"scope\":{\"reviewed\":[],\"notReviewed\":[],\"testsNotRun\":[]}}`
	script := `#!/bin/sh
case "$*" in
  --version) echo 'opencode v2.4.4'; exit 0 ;;
  'run --help') echo '--standalone --format --agent --model'; exit 0 ;;
  'run --format json --agent constulto-reviewer --standalone --model provider/model') ;;
  *) exit 2 ;;
esac
test "$OPENCODE_CONFIG_PROJECT_DISABLE" = true || exit 3
test "$(basename "$PWD")" = workspace || exit 3
test -f source.txt || exit 3
test ! -e opencode.json || exit 3
case "$OPENCODE_PERMISSION" in
  *'"edit":"deny"'*'"task":"deny"'*'"webfetch":"deny"'*) ;;
  *) echo 'unsafe permissions' >&2; exit 3 ;;
esac
printf '%s\n' '{"type":"step_start","part":{}}'
printf '%s\n' '{"type":"text","part":{"text":"` + review + `"}}'
printf '%s\n' '{"type":"step_finish","part":{"reason":"stop","cost":0.1}}'
`
	if err := os.WriteFile(command, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"source.txt", "opencode.json"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result, metadata, _, _, err := Run(ctx, config.Agent{Adapter: "opencode", Command: command, Model: "provider/model"}, dir, []byte("prompt"))
	if err != nil {
		t.Fatal(err)
	}
	if result.Summary != "checked" || metadata.Model != "unknown" || len(metadata.ObservedModels) != 0 || metadata.ProviderCostUSD == nil {
		t.Fatalf("unexpected result: %#v %#v", result, metadata)
	}
}
